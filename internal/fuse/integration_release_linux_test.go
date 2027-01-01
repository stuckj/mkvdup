//go:build integration

package fuse_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	fuselib "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stuckj/mkvdup/internal/dedup"
	fusepkg "github.com/stuckj/mkvdup/internal/fuse"
	"github.com/stuckj/mkvdup/internal/matcher"
	"github.com/stuckj/mkvdup/internal/source"
)

// TestFUSE_ReleaseUnmapsSource checks on a real mount that a source image is
// mapped once however many source entries name it, and only while the virtual
// file is open.
func TestFUSE_ReleaseUnmapsSource(t *testing.T) {
	skipIfFUSEUnavailable(t)

	const (
		isoSize = 1 << 30 // sparse
		entries = 48
		chunk   = 64 << 10
	)
	dir := t.TempDir()
	srcDir, mountPoint := filepath.Join(dir, "src"), filepath.Join(dir, "mount")
	for _, d := range []string{srcDir, mountPoint} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	isoPath := filepath.Join(srcDir, "disc.iso")
	iso, err := os.Create(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.Close()
	if err := iso.Truncate(isoSize); err != nil {
		t.Fatal(err)
	}

	var want []byte
	var files []source.File
	var matched []matcher.Entry
	for i := range entries {
		data := bytes.Repeat([]byte(fmt.Sprintf("entry%03d", i)), chunk/8)
		off := int64(i) * (isoSize / entries)
		if _, err := iso.WriteAt(data, off); err != nil {
			t.Fatal(err)
		}
		files = append(files, source.File{RelativePath: "disc.iso", Size: isoSize})
		matched = append(matched, matcher.Entry{
			MkvOffset: int64(len(want)), Length: chunk, Source: uint16(i + 1), SourceOffset: off, IsVideo: true,
		})
		want = append(want, data...)
	}
	dedupPath := filepath.Join(dir, "rip.mkvdup")
	w, err := dedup.NewWriter(dedupPath)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetHeader(int64(len(want)), 0, source.TypeBluray)
	w.SetCreatorVersion("test")
	w.SetSourceFiles(files)
	if err := w.SetMatchResult(&matcher.Result{Entries: matched, MatchedBytes: int64(len(want))}, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(); err != nil {
		t.Fatal(err)
	}

	root, err := fusepkg.NewMKVFSFromConfigs(
		[]dedup.Config{{Name: "rip.mkv", DedupFile: dedupPath, SourceDir: srcDir}},
		false, &fusepkg.DefaultReaderFactory{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := fuselib.Mount(mountPoint, root, &fuselib.Options{MountOptions: fuse.MountOptions{}})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	defer server.Unmount()

	check := func(when string, wantMappings int) {
		t.Helper()
		// The kernel does not make close(2) wait for the release.
		var iso, dedup int
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			iso, dedup = countMappings(t, isoPath), countMappings(t, dedupPath)
			if iso == wantMappings && dedup == wantMappings || time.Now().After(deadline) {
				break
			}
		}
		t.Logf("%s: %d mappings of the source, %d of the dedup file, VmSize %d MiB", when, iso, dedup, vmSizeMiB(t))
		if iso != wantMappings || dedup != wantMappings {
			t.Errorf("%s: %d mappings of the source and %d of the dedup file, want %d each", when, iso, dedup, wantMappings)
		}
	}
	open := func() *os.File {
		t.Helper()
		f, err := os.Open(filepath.Join(mountPoint, "rip.mkv"))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	check("before opening", 0)
	f1, f2 := open(), open()
	defer f1.Close()
	defer f2.Close()
	got, err := io.ReadAll(f1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("data read through the mount differs from the original")
	}
	check("two handles open", 1)
	f1.Close()
	time.Sleep(100 * time.Millisecond) // for a release that should not unmap
	check("one handle open", 1)
	f2.Close()
	check("all closed", 0)

	f3 := open()
	defer f3.Close()
	if _, err := f3.ReadAt(make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	check("reopened", 1)
	f3.Close()
	check("closed again", 0)
}

func countMappings(t *testing.T, path string) int {
	t.Helper()
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(maps), path+"\n")
}

func vmSizeMiB(t *testing.T) int {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`VmSize:\s+(\d+) kB`).FindSubmatch(status)
	if m == nil {
		t.Fatal("no VmSize in /proc/self/status")
	}
	kb, _ := strconv.Atoi(string(m[1]))
	return kb >> 10
}
