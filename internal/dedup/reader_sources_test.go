package dedup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stuckj/mkvdup/internal/matcher"
	"github.com/stuckj/mkvdup/internal/mmap"
	"github.com/stuckj/mkvdup/internal/source"
)

// createSharedSourceDedup writes a dedup file with four source entries, three
// of them for one path as a Blu-ray ISO has, each backing 100 bytes of the
// MKV. It returns the dedup path, the source directory and the MKV's content.
func createSharedSourceDedup(t *testing.T) (dedupPath, srcDir string, want []byte) {
	t.Helper()
	dir := t.TempDir()
	srcDir = filepath.Join(dir, "src")
	if err := os.Mkdir(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	disc, extra := make([]byte, 1000), make([]byte, 1000)
	for i := range disc {
		disc[i], extra[i] = byte(i*7), byte(i*13+5)
	}
	for name, data := range map[string][]byte{"disc.iso": disc, "extra.bin": extra} {
		if err := os.WriteFile(filepath.Join(srcDir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	paths := []string{"disc.iso", "extra.bin", "disc.iso", "disc.iso"}
	var files []source.File
	var entries []matcher.Entry
	for i, p := range paths {
		files = append(files, source.File{RelativePath: p, Size: 1000})
		off := int64(i*200 + 10)
		entries = append(entries, matcher.Entry{
			MkvOffset: int64(i * 100), Length: 100, Source: uint16(i + 1), SourceOffset: off, IsVideo: true,
		})
		data := disc
		if p == "extra.bin" {
			data = extra
		}
		want = append(want, data[off:off+100]...)
	}
	dedupPath = writeTestDedupFile(t, dir, writeTestOptions{
		originalSize:   int64(len(want)),
		sourceType:     source.TypeBluray,
		creatorVersion: "test",
		sourceFiles:    files,
		result:         &matcher.Result{Entries: entries, MatchedBytes: int64(len(want)), TotalPackets: 1},
	})
	return dedupPath, srcDir, want
}

func TestLoadSourceFiles_SharedPath(t *testing.T) {
	dedupPath, srcDir, want := createSharedSourceDedup(t)
	for name, load := range map[string]func(*Reader) error{
		"mmap":  (*Reader).LoadSourceFiles,
		"pread": func(r *Reader) error { return r.LoadSourceFilesPread(0) },
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewReader(dedupPath, srcDir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := load(r); err != nil {
				t.Fatal(err)
			}
			if r.sourceFiles[0] != r.sourceFiles[2] || r.sourceFiles[0] != r.sourceFiles[3] {
				t.Error("entries with the same path do not share an opened file")
			}
			if r.sourceFiles[0] == r.sourceFiles[1] {
				t.Error("entries with different paths share an opened file")
			}
			got := make([]byte, len(want))
			if _, err := r.ReadAt(got, 0); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Error("data read through the entries differs from the original")
			}
		})
	}
}

// countingSource counts how often it is closed.
type countingSource struct {
	mmap.SourceFile
	closes int
}

func (c *countingSource) Close() error {
	c.closes++
	return nil
}

func TestLoadSourceFiles_ClosesEachOnce(t *testing.T) {
	dedupPath, srcDir, _ := createSharedSourceDedup(t)
	newReader := func() *Reader {
		r, err := NewReader(dedupPath, srcDir)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(opened map[string]*countingSource, want int) {
		t.Helper()
		if len(opened) != want {
			t.Errorf("opened %d files, want %d", len(opened), want)
		}
		for path, c := range opened {
			if c.closes != 1 {
				t.Errorf("%s closed %d times, want 1", filepath.Base(path), c.closes)
			}
		}
	}

	opened := make(map[string]*countingSource)
	open := func(path string) (mmap.SourceFile, error) {
		if opened[path] != nil {
			t.Errorf("%s opened twice", filepath.Base(path))
		}
		opened[path] = &countingSource{}
		return opened[path], nil
	}
	r := newReader()
	if err := r.loadSourceFiles(open); err != nil {
		t.Fatal(err)
	}
	r.Close()
	check(opened, 2)

	// A load that fails part-way closes what it opened, and Close nothing more.
	opened = make(map[string]*countingSource)
	r = newReader()
	errOpen := errors.New("no address space")
	err := r.loadSourceFiles(func(path string) (mmap.SourceFile, error) {
		if filepath.Base(path) == "extra.bin" {
			return nil, errOpen
		}
		return open(path)
	})
	if !errors.Is(err, errOpen) {
		t.Errorf("error = %v, want %v", err, errOpen)
	}
	r.Close()
	check(opened, 1)
}
