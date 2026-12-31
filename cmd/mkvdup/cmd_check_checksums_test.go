package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stuckj/mkvdup/internal/dedup"
	"github.com/stuckj/mkvdup/internal/matcher"
	"github.com/stuckj/mkvdup/internal/source"
)

// writeSourceListDedup writes a dedup file with the given source file entries
// and no matches.
func writeSourceListDedup(t *testing.T, files []source.File) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mkvdup")
	w, err := dedup.NewWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetHeader(100, 0x1234, source.TypeBluray)
	w.SetSourceFiles(files)
	if err := w.SetMatchResult(&matcher.Result{DeltaData: []byte("delta")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkChecksums runs check --source-checksums --json, and returns the report
// and the number of times each source file (relative path) was read.
func checkChecksums(t *testing.T, dedupPath, sourceDir string) (checkJSON, map[string]int) {
	t.Helper()
	reads := map[string]int{}
	orig := hashSourceFile
	t.Cleanup(func() { hashSourceFile = orig })
	hashSourceFile = func(path string, size int64, name string) (uint64, error) {
		rel, err := filepath.Rel(sourceDir, path)
		if err != nil {
			t.Errorf("source path %q: %v", path, err)
		}
		reads[rel]++
		return orig(path, size, name)
	}

	var checkErr error
	stdout, _ := withJSON(t, func() { checkErr = checkDedup(dedupPath, sourceDir, true) })
	var got checkJSON
	decodeJSON(t, stdout, &got)
	if (checkErr != nil) != (got.Errors > 0) || (got.Status == "failed") != (got.Errors > 0) {
		t.Errorf("error = %v, status = %q, errors = %d", checkErr, got.Status, got.Errors)
	}
	return got, reads
}

func writeSourceFile(t *testing.T, dir, name, content string) source.File {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return source.File{RelativePath: name, Size: int64(len(content)), Checksum: xxhash.Sum64String(content)}
}

// A Blu-ray ISO has one source entry per M2TS region, all with the ISO's path.
func TestCheckSourceChecksums_SharedPath(t *testing.T) {
	const name = "SHOWNAME_DISC_1.iso"
	const content = "iso contents"

	tests := []struct {
		name string
		// setup may change the source file on disk or the recorded entries.
		setup        func(t *testing.T, path string, entries []source.File)
		wantStatus   []string
		wantChecksum []string
		wantErrors   int
	}{
		{
			name:         "all match",
			setup:        func(*testing.T, string, []source.File) {},
			wantStatus:   []string{"ok", "ok", "ok"},
			wantChecksum: []string{"ok", "ok", "ok"},
		},
		{
			name:         "one recorded checksum differs",
			setup:        func(_ *testing.T, _ string, entries []source.File) { entries[1].Checksum++ },
			wantStatus:   []string{"ok", "checksum_mismatch", "ok"},
			wantChecksum: []string{"ok", "mismatch", "ok"},
			wantErrors:   1,
		},
		{
			name: "source file changed",
			setup: func(t *testing.T, path string, _ []source.File) {
				if err := os.WriteFile(path, []byte("ISO CONTENTS"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus:   []string{"checksum_mismatch", "checksum_mismatch", "checksum_mismatch"},
			wantChecksum: []string{"mismatch", "mismatch", "mismatch"},
			wantErrors:   3,
		},
		{
			// A directory passes the size check but cannot be read, for root too.
			name: "source file unreadable",
			setup: func(t *testing.T, path string, entries []source.File) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				for i := range entries {
					entries[i].Size = info.Size()
				}
			},
			wantStatus:   []string{"error", "error", "error"},
			wantChecksum: []string{"error", "error", "error"},
			wantErrors:   3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceDir := t.TempDir()
			f := writeSourceFile(t, sourceDir, name, content)
			entries := []source.File{f, f, f}
			tt.setup(t, filepath.Join(sourceDir, name), entries)

			got, reads := checkChecksums(t, writeSourceListDedup(t, entries), sourceDir)
			if want := map[string]int{name: 1}; !reflect.DeepEqual(reads, want) {
				t.Errorf("reads = %v, want %v", reads, want)
			}
			if got.Errors != tt.wantErrors {
				t.Errorf("errors = %d, want %d", got.Errors, tt.wantErrors)
			}
			if len(got.Files) != len(entries) {
				t.Fatalf("got %d results, want %d", len(got.Files), len(entries))
			}
			for i, r := range got.Files {
				if r.Path != name || r.Status != tt.wantStatus[i] || r.Checksum != tt.wantChecksum[i] ||
					(r.Error != "") != (tt.wantStatus[i] == "error") {
					t.Errorf("result %d = %+v, want status %q, checksum %q", i, r, tt.wantStatus[i], tt.wantChecksum[i])
				}
			}
		})
	}
}

// The files of a BDMV folder have different paths, so each one is hashed.
func TestCheckSourceChecksums_DistinctPaths(t *testing.T) {
	sourceDir := t.TempDir()
	names := []string{"BDMV/STREAM/00001.m2ts", "BDMV/STREAM/00002.m2ts", "BDMV/STREAM/00003.m2ts"}
	var entries []source.File
	wantReads := map[string]int{}
	for i, name := range names {
		entries = append(entries, writeSourceFile(t, sourceDir, name, "stream "+string(rune('1'+i))))
		wantReads[name] = 1
	}
	// Same size, different contents: only this file fails.
	writeSourceFile(t, sourceDir, names[1], "STREAM 2")

	got, reads := checkChecksums(t, writeSourceListDedup(t, entries), sourceDir)
	if !reflect.DeepEqual(reads, wantReads) {
		t.Errorf("reads = %v, want %v", reads, wantReads)
	}
	if got.Errors != 1 || len(got.Files) != len(names) {
		t.Fatalf("report = %+v", got)
	}
	for i, want := range []string{"ok", "checksum_mismatch", "ok"} {
		if r := got.Files[i]; r.Path != names[i] || r.Status != want {
			t.Errorf("result %d = %+v, want %s %s", i, r, names[i], want)
		}
	}
}
