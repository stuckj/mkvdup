package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuckj/mkvdup/internal/dedup"
	"github.com/stuckj/mkvdup/internal/source/bdtest"
)

// A BDMV folder with menu-only clips around the main title dedups all of
// that title, LPCM included, in PES payloads both shorter and longer than the
// part of a packet the matcher searches. The exception is LPCM whose disc
// layout an MKV cannot share: an odd channel count is padded on disc.
func TestCreate_BDMVFolderWithLPCMAndMenuClips(t *testing.T) {
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()

	disc := bdtest.Build(bdtest.Options{
		Seed: 7, VideoFrames: 40,
		AC3Tracks: 3, AC3Frames: 120,
		PGSTracks: 4, PGSSegments: 30,
		LPCM: []bdtest.LPCMFormat{
			{Channels: 2, Bits: 24}, {Channels: 2, Bits: 16}, {Channels: 6, Bits: 24}, {Channels: 2, Bits: 20},
			{Channels: 1, Bits: 24},
		},
		LPCMFrames: 80,
	})
	root := t.TempDir()
	mkvPath := filepath.Join(root, "title.mkv")
	if err := os.WriteFile(mkvPath, disc.MKV(), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(root, "disc")
	if _, err := bdtest.WriteBDMV(srcDir, bdtest.MenuClip(1), disc.Clip, bdtest.MenuClip(2), bdtest.MenuClip(3)); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(root, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	r := createFromSynthetic(t, mkvPath, srcDir, outDir)

	var payload, unshareable int64
	for _, tr := range disc.Tracks {
		for _, b := range tr.Blocks {
			payload += int64(len(b))
			if tr.Channels%2 == 1 {
				unshareable += int64(len(b))
			}
		}
	}
	want := payload - unshareable
	t.Logf("MKV %d bytes, payload %d, matched %d", r.MkvSize, payload, r.MatchedBytes)
	if r.MatchedBytes < want {
		t.Errorf("matched %d bytes, want all %d shareable payload bytes", r.MatchedBytes, want)
	}
	if r.MatchedBytes > want+r.MkvSize-payload {
		t.Errorf("matched %d bytes, more than the %d shareable bytes: mono LPCM matched", r.MatchedBytes, want)
	}

	rd, err := dedup.NewReader(r.OutputPath, srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if v := rd.Info()["version"]; v != dedup.VersionLPCM24 {
		t.Errorf("format version %v, want %d", v, dedup.VersionLPCM24)
	}
	if got := rd.SourceFiles(); len(got) != 1 || got[0].RelativePath != filepath.Join("BDMV", "STREAM", "00002.m2ts") {
		t.Errorf("source files %v, want only the main title", got)
	}
	var lpcm16, lpcm24 int
	for i := 0; i < rd.EntryCount(); i++ {
		e, _ := rd.GetEntry(i)
		switch {
		case e.IsLPCM24:
			lpcm24++
		case e.IsLPCM:
			lpcm16++
		}
	}
	if lpcm16 == 0 || lpcm24 == 0 {
		t.Errorf("LPCM entries: %d 16-bit, %d 3-byte; want both", lpcm16, lpcm24)
	}
	if err := rd.LoadSourceFiles(); err != nil {
		t.Fatal(err)
	}
	want2, _ := os.ReadFile(mkvPath)
	buf := make([]byte, len(want2))
	if _, err := rd.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, want2) {
		t.Error("reconstruction differs from the MKV")
	}
	// Reads starting and ending mid-sample in LPCM entries must swap the
	// same samples as a whole-file read.
	var checked int
	for i := 0; i < rd.EntryCount(); i++ {
		e, _ := rd.GetEntry(i)
		if !e.IsLPCM || e.Length < 16 {
			continue
		}
		for start := e.MkvOffset + 1; start < e.MkvOffset+7; start++ {
			for _, n := range []int64{1, 2, 4, 5} {
				small := make([]byte, n)
				if _, err := rd.ReadAt(small, start); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(small, want2[start:start+n]) {
					t.Fatalf("read of %d bytes at %d (entry at %d, 3-byte %v) differs from the MKV", n, start, e.MkvOffset, e.IsLPCM24)
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Error("no LPCM entries to read mid-sample")
	}
}

// A folder whose clips are all menu-only has nothing to index.
func TestBuildSourceIndex_BDMVMenuClipsOnly(t *testing.T) {
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()

	dir := t.TempDir()
	if _, err := bdtest.WriteBDMV(dir, bdtest.MenuClip(1), bdtest.MenuClip(2)); err != nil {
		t.Fatal(err)
	}
	_, index, err := buildSourceIndex(dir, "index")
	if err == nil {
		index.Close()
		t.Fatal("indexing a folder of menu clips succeeded")
	}
	if !strings.Contains(err.Error(), "no media files with video or audio") {
		t.Errorf("error %q", err)
	}
}
