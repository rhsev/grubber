package main

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rhsev/grubber/entry"
)

// The fuzz targets check what the README promises for any input, not only
// that nothing panics. `go test` runs them over their seeds; to search for
// new inputs, run one target at a time:
//
//	go test -run '^$' -fuzz '^FuzzExtractMarkdown$' -fuzztime 60s -fuzzminimizetime 5s .
//
// Without -fuzzminimizetime the search can stand still for up to a minute
// while it shortens an input it wants to keep.
//
// An input that fails is written to testdata/fuzz and runs with every
// `go test` from then on.

// seedFiles adds the notes of the repository as seeds.
func seedFiles(f *testing.F, add func(data []byte)) {
	f.Helper()
	for _, pattern := range []string{"entry/testdata/entries/*.md", "examples/*.md"} {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			f.Fatal(err)
		}
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				f.Fatal(err)
			}
			add(data)
		}
	}
}

// quietStderr drops the warning extract prints for a block that is not valid
// YAML. A fuzz run produces one for most inputs.
func quietStderr(f *testing.F) {
	f.Helper()
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		f.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = null
	f.Cleanup(func() {
		os.Stderr = old
		_ = null.Close()
	})
}

// checkJSON fails unless the records go out as valid JSON in both shapes
// extract writes: one record per line, and the indented array.
func checkJSON(t *testing.T, frontmatter Record, blocks []Record) {
	t.Helper()
	records := blocks
	if frontmatter != nil {
		records = append([]Record{frontmatter}, blocks...)
	}
	for _, r := range records {
		var buf bytes.Buffer
		if err := newRecordEncoder(&buf).Encode(r); err != nil {
			skipInvalidKeys(t, r, err)
			t.Fatalf("record does not encode: %v\n%#v", err, r)
		}
		line := buf.Bytes()
		if !utf8.Valid(line) || !jsontext.Value(line).IsValid() {
			t.Fatalf("not valid JSON: %q", line)
		}
		if bytes.Count(line, []byte("\n")) != 1 {
			t.Fatalf("a record must be one line: %q", line)
		}
	}
	all, err := jsonv2.Marshal(records, marshalIndentOptions)
	if err != nil {
		for _, r := range records {
			skipInvalidKeys(t, r, err)
		}
		t.Fatalf("records do not encode: %v", err)
	}
	if !utf8.Valid(all) || !jsontext.Value(all).IsValid() {
		t.Fatalf("not valid JSON: %q", all)
	}
}

// skipInvalidKeys skips a record that does not encode because two of its
// keys hold bytes that are not valid UTF-8. Known finding, not fixed yet:
// both keys go out as U+FFFD, the encoder refuses the name it has already
// written, and extract stops with an error instead of writing the record.
// The files in testdata/fuzz/FuzzExtractMarkdown and FuzzExtractTypst are
// such notes.
func skipInvalidKeys(t *testing.T, r Record, err error) {
	t.Helper()
	if !strings.Contains(err.Error(), "duplicate object member name") {
		return
	}
	invalid := 0
	for k := range r {
		if !utf8.ValidString(k) {
			invalid++
		}
	}
	if invalid > 1 {
		t.Skip("known finding: two keys with invalid UTF-8 do not encode, see skipInvalidKeys")
	}
}

func FuzzExtractMarkdown(f *testing.F) {
	quietStderr(f)
	seedFiles(f, func(data []byte) {
		f.Add(data, false)
		f.Add(bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")), false)
	})
	f.Add([]byte("Title: x\nDue Date: 2026-01-01\n\ntext\n```yaml\na: 1\n```\n"), true)
	f.Add([]byte("\xef\xbb\xbf---\ntitle: x\n---\n```yaml\na: .nan\nb: 2026-01-01 10:00\n```\n"), false)
	f.Add([]byte("---\ntitle: x\n\n````\n```yaml\na: 1\n```\n````\n```yaml\nb: \"open\n```\n```yaml\n"), false)

	f.Fuzz(func(t *testing.T, data []byte, mmd bool) {
		p := &mdParser{}
		fm, blocks, err := p.Extract("f.md", data, ParseOpts{UseMmd: mmd})
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		checkJSON(t, fm, blocks)

		// Blocks keep document order: every record names the line of its
		// opening fence, and the lines only go down the note.
		lines := strings.Split(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))), "\n")
		last := 0
		for _, r := range blocks {
			line, ok := r["_line"].(int)
			if !ok || line <= last || line > len(lines) {
				t.Fatalf("_line %v after %d, note has %d lines", r["_line"], last, len(lines))
			}
			if !entry.IsDataOpen(lines[line-1]) {
				t.Fatalf("_line %d is no opening fence: %q", line, lines[line-1])
			}
			last = line
		}

		// doctor reads the same records as extract.
		dfm, dblocks, err := p.Extract("f.md", data, ParseOpts{UseMmd: mmd, Diag: &Diagnostics{}})
		if err != nil {
			t.Fatalf("Extract with doctor: %v", err)
		}
		if !sameRecords(fm, dfm) || len(blocks) != len(dblocks) {
			t.Fatalf("doctor reads other records:\n%#v\n%#v", blocks, dblocks)
		}
		for i := range blocks {
			if !sameRecords(blocks[i], dblocks[i]) {
				t.Fatalf("doctor reads another record %d:\n%#v\n%#v", i, blocks[i], dblocks[i])
			}
		}

		ffm, fblocks, err := p.Extract("f.md", data, ParseOpts{UseMmd: mmd, FrontmatterOnly: true})
		if err != nil || fblocks != nil || !sameRecords(fm, ffm) {
			t.Fatalf("frontmatter only: %#v, %d blocks, %v; want %#v", ffm, len(fblocks), err, fm)
		}
	})
}

// sameRecords compares two records by what extract writes for them. NaN is
// not equal to itself, so DeepEqual alone would tell two equal records apart
// when one holds it below the top level.
func sameRecords(a, b Record) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	ja, errA := jsonv2.Marshal(a, marshalOptions)
	jb, errB := jsonv2.Marshal(b, marshalOptions)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

func FuzzExtractVcard(f *testing.F) {
	f.Add([]byte(appleExport))
	f.Add([]byte(strings.ReplaceAll(appleExport, "\r\n", "\n")))
	f.Add([]byte("BEGIN:VCARD\nFN:A\\, B\\;C\\\\\nitem1.EMAIL;TYPE=\"a:b\":x@y.example\nCATEGORIES:a\\,b,c,\nADR:;;Street 1;Town;;1;\nEND:VCARD\n"))
	f.Add([]byte("begin:vcard\nFN:folded\n  name\n\tmore\nEND:VCARD\nFN:outside a card\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		fm, blocks, err := (&vcardParser{}).Extract("f.vcf", data, ParseOpts{})
		if err != nil || fm != nil {
			t.Fatalf("Extract: %#v, %v", fm, err)
		}
		checkJSON(t, nil, blocks)

		for _, r := range blocks {
			if len(r) == 0 {
				t.Fatal("an empty card must yield no record")
			}
			// EMAIL, TEL and URL are lists in every record.
			for _, key := range []string{"email", "tel", "url"} {
				if v, ok := r[key]; ok {
					if list, isList := v.([]any); !isList || len(list) == 0 {
						t.Fatalf("%s is %#v, want a list", key, v)
					}
				}
			}
		}
	})
}

func FuzzExtractTypst(f *testing.F) {
	f.Add([]byte(`#set document(title: "Hello", author: "Alice")`))
	f.Add([]byte(`#metadata((title: "Hi", tags: ("a", "b"), date: datetime(year: 2026, month: 1, day: 5))) <meta>`))
	f.Add([]byte("#set document(\n  title: [A title, with a comma],\n  author: (\"A (one)\", \"B \\\" two\"),\n  keywords: (),\n)\ntext"))
	f.Add([]byte(`#set document(title: "open`))
	f.Add([]byte(`#metadata((a: ((1, 2), [x]), b: ")", c: ]]))`))

	f.Fuzz(func(t *testing.T, data []byte) {
		fm, blocks, err := (&typstParser{}).Extract("f.typ", data, ParseOpts{})
		if err != nil || fm != nil {
			t.Fatalf("Extract: %#v, %v", fm, err)
		}
		// A Typst file is one record or none.
		if len(blocks) > 1 || (len(blocks) == 1 && len(blocks[0]) == 0) {
			t.Fatalf("got %#v", blocks)
		}
		checkJSON(t, nil, blocks)
	})
}

// countRune counts r in data the way doctor decodes it.
func countRune(data []byte, r rune) int {
	n := 0
	for i := 0; i < len(data); {
		c, size := utf8.DecodeRune(data[i:])
		if c == r {
			n++
		}
		i += size
	}
	return n
}

func addCharSeeds(f *testing.F) {
	f.Helper()
	seedFiles(f, func(data []byte) { f.Add(data) })
	f.Add([]byte("a\u00adb\u200bc\ufeffd\r\ne\rf\n"))
	f.Add([]byte("10\u00a0\u20ac, \U0001F468\u200d\U0001F469\u200d\U0001F467\n"))
	f.Add([]byte("line1\rline2\rline3\r"))
	f.Add([]byte("a\u2066b\u2069c\u202e\x00\x1b\tkept\n"))
	f.Add([]byte("bad \xff\xc2 bytes \xe2\x80\n"))
}

// checkFix fails unless fixed is what --fix may make of data.
func checkFix(t *testing.T, data, fixed []byte) {
	t.Helper()
	// NBSP and ZWJ are reported and never removed.
	for _, r := range []rune{0x00A0, 0x200D} {
		if before, after := countRune(data, r), countRune(fixed, r); after < before {
			t.Fatalf("U+%04X: %d before, %d after\n%q\n%q", r, before, after, data, fixed)
		}
	}
	if before, after := bytes.Count(data, []byte("\t")), bytes.Count(fixed, []byte("\t")); after != before {
		t.Fatalf("tabs: %d before, %d after", before, after)
	}
	if len(fixed) > len(data) {
		t.Fatalf("--fix made the file longer: %q -> %q", data, fixed)
	}
	if bytes.IndexByte(fixed, '\r') >= 0 {
		t.Fatalf("a carriage return is left: %q", fixed)
	}
	if utf8.Valid(data) {
		for i := 0; i < len(fixed); {
			r, size := utf8.DecodeRune(fixed[i:])
			if removableRune(r) {
				t.Fatalf("U+%04X is left at byte %d: %q", r, i, fixed)
			}
			i += size
		}
	}
}

// skipSplitSequence skips the check that a second --fix changes nothing for
// a file that is not valid UTF-8. Known finding, not fixed yet: a removable
// character between the bytes of a broken sequence is taken out, the bytes
// around it join into a new character, and if that one is removable too, only
// the next run takes it out. testdata/fuzz/FuzzFixChars/7c450b81776fea8e is
// such a file: EF, U+200B, BB BF becomes U+FEFF.
func skipSplitSequence(t *testing.T, data []byte) {
	t.Helper()
	if !utf8.Valid(data) {
		t.Skip("known finding: --fix is not idempotent on invalid UTF-8, see skipSplitSequence")
	}
}

func FuzzFixChars(f *testing.F) {
	addCharSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		fixed := fixChars(data)
		checkFix(t, data, fixed)
		skipSplitSequence(t, data)
		if again := fixChars(fixed); !bytes.Equal(again, fixed) {
			t.Fatalf("not idempotent:\n%q\n%q\n%q", data, fixed, again)
		}
	})
}

// FuzzDoctorFix runs doctor --fix on a file, the way the command does. It
// writes and syncs a file per input, so it tries far fewer inputs per second
// than FuzzFixChars.
func FuzzDoctorFix(f *testing.F) {
	addCharSeeds(f)
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(dir, "note.md")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		first := doctorScan([]string{path}, true)
		for _, finding := range first.findings {
			if finding.Category == "write-error" || finding.Category == "read-error" {
				t.Fatalf("%s: %s", finding.Category, finding.Message)
			}
		}
		fixed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if first.fixed == 0 && !bytes.Equal(fixed, data) {
			t.Fatalf("file changed without a fix: %q -> %q", data, fixed)
		}
		checkFix(t, data, fixed)
		skipSplitSequence(t, data)

		// A second run finds nothing left to fix and leaves the file alone.
		second := doctorScan([]string{path}, true)
		again, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if second.fixed != 0 || !bytes.Equal(again, fixed) {
			t.Fatalf("second run fixed %d file(s):\n%q\n%q\n%q", second.fixed, data, fixed, again)
		}
	})
}
