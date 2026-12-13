package main

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Record map[string]any

type noteResult struct {
	metadata Record
	records  []Record
	// blocks is true when records came from the note's data blocks. False
	// means records is the placeholder for a note without blocks (or a -m
	// run), whose one record *is* the frontmatter, so --inherit leaves it
	// whole.
	blocks bool
}

type Grubber struct {
	notesDir        string
	blocksOnly      bool
	frontmatterOnly bool
	useMmd          bool
	noFill          bool
	depth           *int
	workers         int
	arrayFields     []string
	extensions      []string
	filter          *Filter
	singleFile      bool
	fromJSONL       []string
	mergeOn         []string
	// explode names a field whose array value is expanded into one record per
	// element before merge (see explodeRecords). Empty = disabled.
	explode string
	// inherit limits which frontmatter fields reach a note's blocks (see
	// SetInherit). nil = every field, the default; an empty map = none.
	inherit map[string]bool
	// postFilter holds the filters while --merge-on or --explode is active: they
	// must run against the *merged/exploded* records, otherwise a filter on an
	// annotation field would drop the index record before it can back-fill its
	// fields, or a filter on the exploded field would keep the wrong elements.
	postFilter *Filter
}

// SetExplode enables array explosion on the given field. Like --merge-on it
// defers filtering to after the explode step (filters then see the per-element
// rows). Safe to call when --merge-on already moved the filters to postFilter.
func (g *Grubber) SetExplode(field string) {
	g.explode = field
	if field != "" && g.filter != nil {
		g.postFilter, g.filter = g.filter, nil
	}
}

// SetInherit limits frontmatter inheritance to the given fields; an empty,
// non-nil list inherits none. Without a call every field is inherited. Some
// readers treat blocks as records in their own right, and a url: or sort:
// in the note's header must not then turn up in every one of them.
// _note_file always passes: it is grubber's provenance, not frontmatter.
func (g *Grubber) SetInherit(keys []string) {
	g.inherit = make(map[string]bool, len(keys))
	for _, k := range keys {
		g.inherit[k] = true
	}
}

// inherits reports whether frontmatter field k goes into the records of note.
func (g *Grubber) inherits(note *noteResult, k string) bool {
	return g.inherit == nil || !note.blocks || k == "_note_file" || g.inherit[k]
}

func NewGrubber(notesDir string, blocksOnly, frontmatterOnly, useMmd, noFill bool, depth *int, workers int, arrayFields, filters, extensions, fromJSONL, mergeOn []string) (*Grubber, error) {
	var expanded string
	var singleFile bool
	if notesDir != "" {
		var err error
		expanded, err = expandPath(notesDir)
		if err != nil {
			return nil, fmt.Errorf("could not resolve path: %w", err)
		}
		info, err := os.Stat(expanded)
		if err != nil {
			return nil, fmt.Errorf("not found: %s", expanded)
		}
		singleFile = !info.IsDir()
	} else if len(fromJSONL) == 0 {
		return nil, fmt.Errorf("no notes directory or --from-jsonl source given")
	}
	var f *Filter
	if len(filters) > 0 {
		var err error
		f, err = NewFilter(filters)
		if err != nil {
			return nil, err
		}
	}
	if len(extensions) == 0 {
		extensions = registeredExtensions()
	}
	extensions = dotted(extensions)
	var postFilter *Filter
	if len(mergeOn) > 0 {
		postFilter, f = f, nil
	}
	return &Grubber{
		notesDir:        expanded,
		blocksOnly:      blocksOnly,
		frontmatterOnly: frontmatterOnly,
		useMmd:          useMmd,
		noFill:          noFill,
		depth:           depth,
		workers:         workers,
		arrayFields:     arrayFields,
		extensions:      extensions,
		filter:          f,
		singleFile:      singleFile,
		fromJSONL:       fromJSONL,
		mergeOn:         mergeOn,
		postFilter:      postFilter,
	}, nil
}

func (g *Grubber) workerCount() int {
	if g.workers > 0 {
		return g.workers
	}
	return runtime.NumCPU()
}

// indexedResult carries the file's position in the scan list along with its
// records. Workers finish in whatever order the scheduler and the disk decide,
// so without the index the output order would vary between runs — see
// collectRecords and StreamJSONL, which both put it back.
type indexedResult struct {
	index   int
	records []Record
}

func (g *Grubber) processFiles(files []string) <-chan indexedResult {
	wc := g.workerCount()
	type job struct {
		index int
		path  string
	}
	fileCh := make(chan job, wc)
	resultCh := make(chan indexedResult)

	var wg sync.WaitGroup
	for range wc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range fileCh {
				records, err := g.processFile(j.path)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error processing %s: %v\n", j.path, err)
					resultCh <- indexedResult{index: j.index}
					continue
				}
				resultCh <- indexedResult{index: j.index, records: records}
			}
		}()
	}
	go func() {
		for i, f := range files {
			fileCh <- job{index: i, path: f}
		}
		close(fileCh)
	}()
	go func() {
		wg.Wait()
		close(resultCh)
	}()
	return resultCh
}

// collectRecords gathers the scan-path and JSONL-source records separately,
// applying array normalization and the per-record filter (nil while
// --merge-on or --explode is active; see postFilter). Explode and merge run
// afterwards, in mergedRecords.
func (g *Grubber) collectRecords(files []string) (scanned, jsonl []Record, err error) {
	if g.notesDir != "" {
		if files == nil {
			files, err = g.textFiles()
			if err != nil {
				return
			}
		}
		ordered := make([][]Record, len(files))
		for res := range g.processFiles(files) {
			ordered[res.index] = res.records
		}
		for _, fileRecords := range ordered {
			scanned = append(scanned, fileRecords...)
		}
	}

	if len(g.fromJSONL) > 0 {
		var srcPaths []string
		srcPaths, err = expandJSONLSources(g.fromJSONL)
		if err != nil {
			return
		}
		for _, srcPath := range srcPaths {
			srcRecords, rerr := readJSONLSource(srcPath)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "Error reading %s: %v\n", srcPath, rerr)
				continue
			}
			for _, r := range srcRecords {
				if len(g.arrayFields) > 0 {
					g.normalizeArrays(r)
				}
				if g.filter != nil && !g.filter.Match(r) {
					continue
				}
				jsonl = append(jsonl, r)
			}
		}
	}
	return
}

// mergedRecords runs collect → explode → merge → post-filter, the shared
// front half of Extract and the buffered StreamJSONL path.
func (g *Grubber) mergedRecords(files []string) ([]Record, error) {
	scanned, jsonl, err := g.collectRecords(files)
	if err != nil {
		return nil, err
	}
	if g.explode != "" {
		scanned = explodeRecords(scanned, g.explode)
		jsonl = explodeRecords(jsonl, g.explode)
	}
	var records []Record
	if len(g.mergeOn) > 0 {
		records = mergeRecords(scanned, jsonl, g.mergeOn)
	} else {
		records = append(scanned, jsonl...)
	}
	if g.postFilter != nil {
		kept := records[:0]
		for _, r := range records {
			if g.postFilter.Match(r) {
				kept = append(kept, r)
			}
		}
		records = kept
	}
	return records, nil
}

func (g *Grubber) Extract(files []string) (records []Record, keys []string, err error) {
	records, err = g.mergedRecords(files)
	if err != nil {
		return nil, nil, err
	}

	if len(records) == 0 {
		return nil, nil, nil
	}

	if !g.noFill {
		keys = recordKeys(records)

		for i, r := range records {
			if len(r) < len(keys) {
				normalized := make(Record, len(keys))
				for _, k := range keys {
					normalized[k] = r[k]
				}
				records[i] = normalized
			}
		}
	}

	sort.SliceStable(records, func(i, j int) bool {
		bi, bj := "", ""
		if v, ok := records[i]["_note_file"].(string); ok {
			bi = filepath.Base(v)
		}
		if v, ok := records[j]["_note_file"].(string); ok {
			bj = filepath.Base(v)
		}
		return bi < bj
	})
	return
}

// StreamJSONL writes records as newline-delimited JSON as they are processed,
// without buffering all records in memory first. With --merge-on or
// --explode, records go through mergedRecords (merging and the post-filter
// need the full record set), so that path buffers like Extract does.
// recordKeys returns every field name that occurs in records, sorted.
func recordKeys(records []Record) []string {
	allKeys := make(map[string]struct{})
	for _, r := range records {
		for k := range r {
			allKeys[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// valueString is the text form of a field value, used wherever values are
// compared or printed as text: filters, --merge-on keys and TSV. fmt prints a
// float64 of a million and above with an exponent (2.10322647e+08), and every
// number from a JSONL source is a float64; written out plainly it reads the
// way the JSON output shows it and equals the same number from YAML.
func valueString(v any) string {
	if f, ok := v.(float64); ok {
		if a := math.Abs(f); a == 0 || (a >= 1e-6 && a < 1e21) {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
	}
	return fmt.Sprint(v)
}

func (g *Grubber) StreamJSONL(w io.Writer) error {
	enc := newRecordEncoder(w)

	if len(g.mergeOn) > 0 || g.explode != "" {
		records, err := g.mergedRecords(nil)
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	}

	if g.notesDir != "" {
		files, err := g.textFiles()
		if err != nil {
			return err
		}
		// On encode error keep draining the channel so the worker
		// goroutines can finish instead of blocking on send forever.
		var encErr error
		// Results arrive out of order; hold them back until the next expected
		// index shows up, so the stream stays in scan order without buffering
		// the whole run. The window is only as wide as the workers drift apart.
		pending := make(map[int][]Record)
		next := 0
		for res := range g.processFiles(files) {
			pending[res.index] = res.records
			for {
				fileRecords, ok := pending[next]
				if !ok {
					break
				}
				delete(pending, next)
				next++
				if encErr != nil {
					continue
				}
				for _, r := range fileRecords {
					if err := enc.Encode(r); err != nil {
						encErr = err
						break
					}
				}
			}
		}
		if encErr != nil {
			return encErr
		}
	}

	if len(g.fromJSONL) > 0 {
		srcPaths, err := expandJSONLSources(g.fromJSONL)
		if err != nil {
			return err
		}
		for _, srcPath := range srcPaths {
			srcRecords, err := readJSONLSource(srcPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error reading %s: %v\n", srcPath, err)
				continue
			}
			for _, r := range srcRecords {
				if len(g.arrayFields) > 0 {
					g.normalizeArrays(r)
				}
				if g.filter != nil && !g.filter.Match(r) {
					continue
				}
				if err := enc.Encode(r); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (g *Grubber) processFile(path string) ([]Record, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	mtime := info.ModTime().UTC().Format(time.RFC3339)

	note, err := g.parseNote(path)
	if err != nil {
		return nil, err
	}
	var result []Record
	for _, rec := range note.records {
		flat := make(Record, len(note.metadata)+len(rec)+1)
		for k, v := range note.metadata {
			if g.inherits(note, k) {
				flat[k] = v
			}
		}
		for k, v := range rec {
			flat[k] = v
		}
		flat["_mtime"] = mtime
		if len(g.arrayFields) > 0 {
			g.normalizeArrays(flat)
		}
		if g.filter != nil && !g.filter.Match(flat) {
			continue
		}
		result = append(result, flat)
	}
	return result, nil
}

func (g *Grubber) parseNote(path string) (*noteResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	ext := filepath.Ext(path)
	parser, ok := parsers[ext]
	if !ok {
		return g.buildResult(path, nil, nil), nil
	}

	opts := ParseOpts{UseMmd: g.useMmd, FrontmatterOnly: g.frontmatterOnly}
	frontmatter, blocks, err := parser.Extract(path, data, opts)
	if err != nil {
		return nil, err
	}
	return g.buildResult(path, frontmatter, blocks), nil
}

func (g *Grubber) buildResult(path string, frontmatter Record, yamlRecords []Record) *noteResult {
	metadata := make(Record, len(frontmatter)+1)
	for k, v := range frontmatter {
		metadata[k] = v
	}
	metadata["_note_file"] = path

	hasFrontmatter := len(frontmatter) > 0
	records := yamlRecords
	blocks := len(records) > 0
	if len(records) == 0 && !g.blocksOnly && !g.frontmatterOnly && hasFrontmatter {
		records = []Record{{}}
	}
	if len(records) == 0 && g.frontmatterOnly && hasFrontmatter {
		records = []Record{{}}
	}
	return &noteResult{metadata: metadata, records: records, blocks: blocks}
}

// dotted gives every extension its leading dot: "md" names the same files
// as ".md". Without it "md" would match no file at all.
func dotted(extensions []string) []string {
	out := make([]string, 0, len(extensions))
	for _, e := range extensions {
		if e != "" && !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		out = append(out, e)
	}
	return out
}

func (g *Grubber) textFiles() ([]string, error) {
	if g.singleFile {
		return []string{g.notesDir}, nil
	}

	extSet := make(map[string]bool, len(g.extensions))
	for _, e := range g.extensions {
		extSet[e] = true
	}

	// WalkDir does not follow a symlink given as its root, so a notes
	// directory that is a link would yield no files. Walk what it points to
	// and report the files under the path as given.
	root := g.notesDir
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	// --depth is a limit on the same walk, not a glob pattern: a directory
	// name with [, * or ? in it would otherwise be read as one.
	sep := string(filepath.Separator)
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				if g.depth != nil && *g.depth < 0 {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if g.depth != nil {
				rel, rerr := filepath.Rel(root, path)
				if rerr != nil || strings.Count(rel, sep)+1 > *g.depth {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !extSet[filepath.Ext(path)] {
			return nil
		}
		if root != g.notesDir {
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			path = filepath.Join(g.notesDir, rel)
		}
		files = append(files, path)
		return nil
	})
	return files, err
}

func (g *Grubber) normalizeArrays(r Record) {
	for k, v := range r {
		if !containsStr(g.arrayFields, k) {
			continue
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		if strings.Contains(s, ",") {
			parts := strings.Split(s, ",")
			arr := make([]any, 0, len(parts))
			for _, p := range parts {
				if p = strings.TrimSpace(p); p != "" {
					arr = append(arr, p)
				}
			}
			r[k] = arr
		} else {
			r[k] = []any{v}
		}
	}
}

func (g *Grubber) OutputJSON(records []Record, w io.Writer) error {
	if err := jsonv2.MarshalWrite(w, records, marshalIndentOptions); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func (g *Grubber) OutputTSV(records []Record, keys []string, w io.Writer) error {
	if len(records) == 0 {
		return nil
	}
	if keys == nil {
		// --no-fill leaves the records as they are and Extract returns no
		// key list; the columns are needed here all the same.
		keys = recordKeys(records)
	}
	if _, err := fmt.Fprintln(w, strings.Join(keys, "\t")); err != nil {
		return err
	}
	replacer := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")
	for _, r := range records {
		row := make([]string, len(keys))
		for i, k := range keys {
			switch val := r[k].(type) {
			case nil:
				row[i] = ""
			case []any:
				parts := make([]string, len(val))
				for j, a := range val {
					parts[j] = replacer.Replace(valueString(a))
				}
				row[i] = strings.Join(parts, ", ")
			default:
				row[i] = replacer.Replace(valueString(val))
			}
		}
		if _, err := fmt.Fprintln(w, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return nil
}

// normalizeValue makes a decoded YAML value safe for JSON output: dates
// become YYYY-MM-DD strings (a timestamp with a time of day never gets here
// as a time, see keepTimeOfDay), non-string map keys are stringified, NaN and
// ±Inf become nil. Without this, one odd value in one file (an unquoted
// {{...}} placeholder, a `.nan`) fails the marshal and kills the whole scan.
func normalizeValue(v any) any {
	switch val := v.(type) {
	case time.Time:
		return val.Format("2006-01-02")
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil
		}
	case map[string]any:
		result := make(map[string]any, len(val))
		for k, vv := range val {
			result[k] = normalizeValue(vv)
		}
		return result
	case map[any]any:
		result := make(map[string]any, len(val))
		for k, vv := range val {
			result[fmt.Sprint(k)] = normalizeValue(vv)
		}
		return result
	case []any:
		result := make([]any, len(val))
		for i, vv := range val {
			result[i] = normalizeValue(vv)
		}
		return result
	}
	return v
}

func expandPath(path string) (string, error) {
	if path == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, path[2:]), nil
	}
	return filepath.Abs(path)
}

func containsStr(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}
