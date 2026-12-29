package source

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stuckj/mkvdup/internal/source/bdtest"
)

// manyTrackDisc has more audio and subtitle tracks than video, in LPCM
// formats that are and are not indexed.
func manyTrackDisc() *bdtest.Disc {
	return bdtest.Build(bdtest.Options{
		Seed: 3, VideoFrames: 30,
		AC3Tracks: 4, AC3Frames: 60,
		PGSTracks: 8, PGSSegments: 20,
		LPCM:       []bdtest.LPCMFormat{{Channels: 2, Bits: 24}, {Channels: 2, Bits: 16}, {Channels: 1, Bits: 24}},
		LPCMFrames: 40,
	})
}

func TestParseAndChecksum(t *testing.T) {
	// Longer than one 16 MiB scan chunk, which is not a multiple of the
	// packet size, so packets straddle chunk boundaries.
	clip := bytes.Repeat(manyTrackDisc().Clip, 30)
	p := NewMPEGTSParser(clip)
	sum, err := p.ParseAndChecksum(nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum != xxhash.Sum64(clip) {
		t.Errorf("checksum %x, want %x", sum, xxhash.Sum64(clip))
	}
	ref := NewMPEGTSParser(clip)
	if err := ref.Parse(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(collectRanges(p.VideoRangeList()), collectRanges(ref.VideoRangeList())) {
		t.Error("video ranges differ from Parse")
	}
	for _, id := range ref.AudioSubStreams() {
		if !reflect.DeepEqual(collectRanges(p.AudioRangeList(id)), collectRanges(ref.AudioRangeList(id))) {
			t.Errorf("sub-stream %d ranges differ from Parse", id)
		}
	}
}

func TestParse_MenuClipHasNoMediaStreams(t *testing.T) {
	if err := NewMPEGTSParser(bdtest.MenuClip(1)).Parse(); !errors.Is(err, ErrNoMediaStreams) {
		t.Errorf("Parse = %v, want ErrNoMediaStreams", err)
	}
	if _, err := NewMPEGTSParser(bdtest.MenuClip(1)).ParseAndChecksum(nil); !errors.Is(err, ErrNoMediaStreams) {
		t.Errorf("ParseAndChecksum = %v, want ErrNoMediaStreams", err)
	}
}

// Indexing all tracks in one merged walk finds exactly the locations that
// indexing each track on its own does.
func TestIndexTracks_MergedEqualsPerTrack(t *testing.T) {
	clip := manyTrackDisc().Clip
	p := NewMPEGTSParser(clip)
	if err := p.Parse(); err != nil {
		t.Fatal(err)
	}
	newIdx := func() *Indexer {
		return &Indexer{windowSize: DefaultWindowSize, index: NewIndex("", TypeBluray, DefaultWindowSize)}
	}

	merged := newIdx()
	merged.indexTracks(0, p, merged.blurayTracks(p, p), nil)

	perTrack := newIdx()
	tracks := perTrack.blurayTracks(p, p)
	var indexed int
	for _, tr := range tracks {
		if tr != nil {
			perTrack.indexTracks(0, p, []*indexTrack{tr}, nil)
			indexed++
		}
	}
	// Video, 4 AC3, 8 PGS and 2 of the 3 LPCM tracks.
	if indexed != 15 {
		t.Errorf("%d tracks indexed, want 15", indexed)
	}
	if len(merged.index.HashToLocations) == 0 {
		t.Fatal("nothing indexed")
	}
	if !reflect.DeepEqual(sortedLocations(merged.index), sortedLocations(perTrack.index)) {
		t.Error("merged index differs from per-track index")
	}

	monoLPCM := p.AudioSubStreams()[len(p.AudioSubStreams())-1]
	for _, locs := range merged.index.HashToLocations {
		for _, l := range locs {
			if !l.IsVideo && l.AudioSubStreamID == monoLPCM {
				t.Fatal("mono LPCM was indexed")
			}
		}
	}
}

// Progress rises through all of indexing a folder and ends at the total.
func TestBuild_BDMVProgress(t *testing.T) {
	dir := t.TempDir()
	if _, err := bdtest.WriteBDMV(dir, manyTrackDisc().Clip); err != nil {
		t.Fatal(err)
	}
	indexer, err := NewIndexer(dir, DefaultWindowSize)
	if err != nil {
		t.Fatal(err)
	}
	var calls []int64
	var total int64
	if err := indexer.Build(func(done, tot int64) {
		calls = append(calls, done)
		total = tot
	}); err != nil {
		t.Fatal(err)
	}
	defer indexer.Index().Close()
	for i := 1; i < len(calls); i++ {
		if calls[i] < calls[i-1] {
			t.Fatalf("progress went back from %d to %d", calls[i-1], calls[i])
		}
	}
	if len(calls) == 0 || calls[len(calls)-1] != total {
		t.Errorf("progress ended at %v of %d", calls, total)
	}
}

// Blu-ray LPCM reads return the samples as the MKV holds them, byte by byte
// as well as in blocks, at any alignment.
func TestMPEGTSParser_LPCMReads(t *testing.T) {
	disc := manyTrackDisc()
	p := NewMPEGTSParser(disc.Clip)
	if err := p.Parse(); err != nil {
		t.Fatal(err)
	}
	ids := p.AudioSubStreams()
	lpcmIDs := ids[len(ids)-3:]
	for i, want := range []struct{ sample, frame int }{{3, 6}, {2, 4}, {0, 0}} {
		id := lpcmIDs[i]
		if got := p.LPCMSampleSize(id); got != want.sample {
			t.Errorf("sub-stream %d: sample size %d, want %d", id, got, want.sample)
		}
		if got := p.LPCMFrameSize(id); got != want.frame {
			t.Errorf("sub-stream %d: frame size %d, want %d", id, got, want.frame)
		}
	}

	for i, id := range lpcmIDs[:2] {
		mkv := bytes.Join(disc.Tracks[len(disc.Tracks)-3+i].Blocks, nil)
		if size := p.AudioSubStreamESSize(id); size != int64(len(mkv)) {
			t.Fatalf("sub-stream %d: ES size %d, want %d (headers not stripped?)", id, size, len(mkv))
		}
		got, err := p.ReadAudioSubStreamData(id, 0, len(mkv))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, mkv) {
			t.Errorf("sub-stream %d: data differs from the MKV samples", id)
		}
		for _, off := range []int64{1, 2, 5, 1439, 1441} {
			got, err := p.ReadAudioSubStreamData(id, off, 7)
			if err != nil || !bytes.Equal(got, mkv[off:off+7]) {
				t.Errorf("sub-stream %d: 7 bytes at %d = %x, %v; want %x", id, off, got, err, mkv[off:off+7])
			}
		}
		hint := -1
		for off := range int64(3000) {
			var b byte
			var ok bool
			b, hint, ok = p.ReadAudioByteWithHint(id, off, hint)
			if !ok || b != mkv[off] {
				t.Fatalf("sub-stream %d: byte %d = %02x (ok=%v), want %02x", id, off, b, ok, mkv[off])
			}
		}
	}
	// The source mapping is left as it was on disc.
	if !bytes.Equal(disc.Clip, manyTrackDisc().Clip) {
		t.Error("reads modified the clip data")
	}
}

// A menu clip before, between or after the main title is skipped, leaving
// the index as if it were not there.
func TestBuild_BDMVSkipsMenuClips(t *testing.T) {
	main := manyTrackDisc().Clip
	menu := bdtest.MenuClip(5)
	for name, clips := range map[string][][]byte{
		"first":   {menu, main},
		"between": {main, menu, main},
		"last":    {main, menu},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			rel, err := bdtest.WriteBDMV(dir, clips...)
			if err != nil {
				t.Fatal(err)
			}
			indexer, err := NewIndexer(dir, DefaultWindowSize)
			if err != nil {
				t.Fatal(err)
			}
			if err := indexer.Build(nil); err != nil {
				t.Fatal(err)
			}
			idx := indexer.Index()
			defer idx.Close()

			var wantFiles []string
			for i, c := range clips {
				if !bytes.Equal(c, menu) {
					wantFiles = append(wantFiles, rel[i])
				}
			}
			var gotFiles []string
			for _, f := range idx.Files {
				gotFiles = append(gotFiles, f.RelativePath)
			}
			if !reflect.DeepEqual(gotFiles, wantFiles) {
				t.Errorf("files %v, want %v", gotFiles, wantFiles)
			}
			if len(idx.MmapFiles) != len(wantFiles) || len(idx.ESReaders) != len(wantFiles) {
				t.Errorf("%d mappings and %d readers for %d files", len(idx.MmapFiles), len(idx.ESReaders), len(wantFiles))
			}
			for _, locs := range idx.HashToLocations {
				for _, l := range locs {
					if int(l.FileIndex) >= len(wantFiles) {
						t.Fatalf("location in file %d of %d", l.FileIndex, len(wantFiles))
					}
				}
			}
		})
	}
}

// A damaged clip still fails the folder: only clips without media are skipped.
func TestBuild_BDMVDamagedClipFails(t *testing.T) {
	dir := t.TempDir()
	if _, err := bdtest.WriteBDMV(dir, manyTrackDisc().Clip); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BDMV", "STREAM", "00002.m2ts"), bytes.Repeat([]byte{0x47, 1, 2}, 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	indexer, err := NewIndexer(dir, DefaultWindowSize)
	if err != nil {
		t.Fatal(err)
	}
	if err := indexer.Build(nil); err == nil {
		indexer.Index().Close()
		t.Fatal("Build succeeded with a damaged clip")
	}
}

func TestSortLocationsByOffset_TieBreak(t *testing.T) {
	want := []Location{
		{Offset: 5, IsVideo: true},
		{Offset: 5, AudioSubStreamID: 1},
		{Offset: 5, AudioSubStreamID: 4},
		{Offset: 6, AudioSubStreamID: 0},
		{FileIndex: 1, Offset: 0, AudioSubStreamID: 2},
	}
	for _, perm := range [][]int{{4, 3, 2, 1, 0}, {2, 0, 4, 1, 3}, {1, 2, 0, 3, 4}} {
		idx := NewIndex("", TypeBluray, DefaultWindowSize)
		for _, i := range perm {
			idx.HashToLocations[1] = append(idx.HashToLocations[1], want[i])
		}
		idx.SortLocationsByOffset()
		if !reflect.DeepEqual(idx.HashToLocations[1], want) {
			t.Errorf("order %v sorted to %v", perm, idx.HashToLocations[1])
		}
	}
}
