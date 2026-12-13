package main

import (
	"bufio"
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// expandJSONLSources resolves each path: files are used as-is, directories
// are expanded to their *.jsonl children (non-recursive, sorted by filename).
func expandJSONLSources(srcs []string) ([]string, error) {
	var out []string
	for _, src := range srcs {
		info, err := os.Stat(src)
		if err != nil {
			return nil, fmt.Errorf("--from-jsonl: %w", err)
		}
		if !info.IsDir() {
			out = append(out, src)
			continue
		}
		matches, err := filepath.Glob(filepath.Join(src, "*.jsonl"))
		if err != nil {
			return nil, err
		}
		sort.Strings(matches)
		out = append(out, matches...)
	}
	return out, nil
}

// readJSONLSource reads records from a single JSONL file.
// Blank lines are skipped; malformed or non-object lines are warned and skipped.
// Preserve-else-inject: if a record lacks _note_file, it is set to srcPath
// (and _mtime to srcPath's mtime).
func readJSONLSource(srcPath string) ([]Record, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // opened for reading only

	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, err
	}
	mtime := info.ModTime().UTC().Format(time.RFC3339)

	var records []Record
	scanner := bufio.NewScanner(f)
	// Default token limit is 64KB; records with large fields exceed that
	// and would abort the whole file.
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineno := 0
	for scanner.Scan() {
		lineno++
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		var raw any
		if err := jsonv2.Unmarshal([]byte(line), &raw, unmarshalOptions); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: %s:%d: invalid JSON, skipping\n", srcPath, lineno)
			continue
		}
		obj, ok := raw.(map[string]any)
		if !ok {
			fmt.Fprintf(os.Stderr, "Warning: %s:%d: expected JSON object, skipping\n", srcPath, lineno)
			continue
		}
		r := Record(obj)
		// A JSON null decodes to a present key with a nil value — treat it
		// as absent, or the record would escape without a real _note_file.
		if v, hasFile := r["_note_file"]; !hasFile || v == nil {
			r["_note_file"] = srcPath
			r["_mtime"] = mtime
		}
		records = append(records, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}
