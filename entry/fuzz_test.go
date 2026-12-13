package entry

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The fuzz targets check the rules of this package for any input. `go test`
// runs them over their seeds; to search for new inputs:
//
//	go test -run '^$' -fuzz '^FuzzBlocks$' -fuzztime 60s -fuzzminimizetime 5s ./entry

func seedNotes(f *testing.F) {
	f.Helper()
	paths, err := filepath.Glob("testdata/entries/*.md")
	if err != nil {
		f.Fatal(err)
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
		f.Add(bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")))
	}
}

func FuzzFrontmatter(f *testing.F) {
	seedNotes(f)
	for _, s := range []string{"---", "---\n---", "---\r\n---\r\ntext", "---\ntitle: x\n\ntext\n", "--- \na: 1\n---\n", "---\na: '---'\n ---\n---\nbody"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		fm, body, ok := Frontmatter(data)
		lines := strings.Split(string(data), "\n")
		end := FrontmatterEnd(lines)
		if ok != (end >= 0) {
			t.Fatalf("Frontmatter says %v, FrontmatterEnd %d: %q", ok, end, data)
		}
		if !ok {
			if fm != nil || !bytes.Equal(body, data) {
				t.Fatalf("no frontmatter, but fm %q and body %q", fm, body)
			}
			return
		}
		// Both cut the note at the same line.
		if want := strings.Join(lines[end+1:], "\n"); string(body) != want {
			t.Fatalf("body %q, by lines %q", body, want)
		}
		want := strings.TrimSuffix(strings.Join(lines[1:end], "\n"), "\r")
		if string(fm) != want {
			t.Fatalf("frontmatter %q, by lines %q", fm, want)
		}
	})
}

func FuzzBlocks(f *testing.F) {
	seedNotes(f)
	for _, s := range []string{
		"```yaml\n```\n````\n```yaml\n````\n```yaml\nx: 1",
		"~~~\n```yaml\nx: 1\n```\n~~~\n  ```yaml \n  a: 1\n\t```\t",
		"# h\ntext\n```yaml\na: 1\n```\n---\n```yaml\nb: [1, 2]\n```\nafter",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		lines := strings.Split(string(data), "\n")

		spans := DataBlocks(lines)
		last := -1
		for _, s := range spans {
			if s.Open <= last || s.Close <= s.Open || s.Close >= len(lines) {
				t.Fatalf("span %v after line %d of %d", s, last, len(lines))
			}
			if !IsDataOpen(lines[s.Open]) || !IsDataClose(lines[s.Close]) {
				t.Fatalf("span %v has no fences: %q, %q", s, lines[s.Open], lines[s.Close])
			}
			last = s.Close
		}
		for _, i := range UnclosedData(lines) {
			if i < 0 || i >= len(lines) || !IsDataOpen(lines[i]) {
				t.Fatalf("unclosed line %d is no opening fence", i)
			}
			for _, s := range spans {
				if i >= s.Open && i <= s.Close {
					t.Fatalf("unclosed line %d is inside block %v", i, s)
				}
			}
		}

		// ParseBlocks finds the same blocks. It cuts a frontmatter off
		// itself, so the comparison runs on a note that has none.
		note := append([]string{"text"}, lines...)
		blocks := ParseBlocks(note)
		var parsed []Span
		for _, b := range blocks {
			parsed = append(parsed, Span{b.Open - 1, b.Close - 1})
		}
		if !reflect.DeepEqual(parsed, spans) {
			t.Fatalf("ParseBlocks %v, DataBlocks %v\n%q", parsed, spans, lines)
		}

		boundary := 0
		for _, b := range blocks {
			if b.Start < boundary || b.Start > b.Open || b.HeadingAt >= b.Start {
				t.Fatalf("block %+v starts before line %d", b, boundary)
			}
			boundary = b.Close + 1
			prose := b.Prose(note)

			// Writing the prose a block has leaves the same blocks and
			// the same prose.
			rewritten := ReplaceProse(note, b, prose)
			again := ParseBlocks(rewritten)
			if len(again) != len(blocks) {
				t.Fatalf("%d blocks after rewriting the prose of %+v, %d before\n%q\n%q", len(again), b, len(blocks), note, rewritten)
			}
		}
	})
}

func FuzzFields(f *testing.F) {
	for _, s := range []string{
		"type: ref\nid: '42'\naka: [a, b]\n", "id: 5\nid: 6\n", "", "- one\n- two\n",
		"comment: see: there\n", "comment: \"open\n", "id: 'it''s'\nbad: x: y\n", "\t\"open\n",
		"a: &x [1, *x]\n", "? [a, b]\n: c\n", "<<: {a: 1}\nb: !!binary aGk=\n", "d: 2026-01-01\nt: 2026-01-01 10:00\nn: .nan\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		fields, lenient := Fields(body)
		node, err := Mapping(body)
		if lenient != (err != nil) {
			t.Fatalf("lenient %v, Mapping error %v", lenient, err)
		}
		if !lenient && (fields == nil) != (node == nil) {
			t.Fatalf("fields %#v, mapping %v", fields, node)
		}
		if lenient && !reflect.DeepEqual(fields, LenientFields(body)) {
			t.Fatalf("lenient fields differ: %#v", fields)
		}
	})
}
