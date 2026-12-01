package source

import (
	"bytes"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stuckj/mkvdup/internal/source/dvdtest"
)

func parsePS(t *testing.T, data []byte) *MPEGPSParser {
	t.Helper()
	p := NewMPEGPSParser(data)
	if err := p.Parse(); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

// testVOBSet returns a single-stream parser over the whole disc and a vobSet
// over the same disc split into files at the given pack counts.
func testVOBSet(t *testing.T, disc *dvdtest.Disc, packsPerFile ...int) (*MPEGPSParser, *vobSet) {
	t.Helper()
	whole := parsePS(t, disc.Stream())
	var parts []*MPEGPSParser
	for _, f := range disc.Split(packsPerFile...) {
		parts = append(parts, parsePS(t, f))
	}
	return whole, newVOBSet(parts)
}

func testDisc(odd bool) *dvdtest.Disc {
	return dvdtest.Build(dvdtest.Options{Seed: 7, VideoFrames: 60, AC3Frames: 200, LPCMBytes: 300_000, OddLPCMPayloads: odd})
}

func TestVOBSet_StreamsEqualSingleParse(t *testing.T) {
	for _, odd := range []bool{false, true} {
		disc := testDisc(odd)
		whole, set := testVOBSet(t, disc, 97, 1, 150)

		if got, want := set.TotalESSize(true), whole.TotalESSize(true); got != want {
			t.Fatalf("odd=%v: video ES size = %d, want %d", odd, got, want)
		}
		if !slices.Equal(set.AudioSubStreams(), whole.AudioSubStreams()) {
			t.Fatalf("odd=%v: audio sub-streams = %x, want %x", odd, set.AudioSubStreams(), whole.AudioSubStreams())
		}
		if !set.IsLPCMSubStream(dvdtest.LPCMSubStream) || set.IsLPCMSubStream(dvdtest.AC3SubStream) {
			t.Fatalf("odd=%v: LPCM flags wrong", odd)
		}

		wantVideo, _ := whole.ReadESData(0, int(whole.TotalESSize(true)), true)
		gotVideo, err := set.ReadESData(0, int(set.TotalESSize(true)), true)
		if err != nil || !bytes.Equal(gotVideo, wantVideo) {
			t.Fatalf("odd=%v: video ES differs (err %v)", odd, err)
		}
		for _, id := range whole.AudioSubStreams() {
			size := whole.AudioSubStreamESSize(id)
			if set.AudioSubStreamESSize(id) != size {
				t.Fatalf("odd=%v: sub-stream %x size = %d, want %d", odd, id, set.AudioSubStreamESSize(id), size)
			}
			want, _ := whole.ReadAudioSubStreamData(id, 0, int(size))
			got, err := set.ReadAudioSubStreamData(id, 0, int(size))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("odd=%v: sub-stream %x ES differs (err %v)", odd, id, err)
			}
		}
	}
}

func TestVOBSet_ReadsAcrossFileBoundaries(t *testing.T) {
	disc := testDisc(true)
	whole, set := testVOBSet(t, disc, 40, 40, 40, 40)
	rng := rand.New(rand.NewPCG(1, 2))

	check := func(name string, total int64, read func(r interface {
		ReadAudioSubStreamData(byte, int64, int) ([]byte, error)
	}, off int64, n int) ([]byte, error)) {
		for i := 0; i < 500; i++ {
			off := rng.Int64N(total - 1)
			n := 1 + rng.IntN(int(min(total-off, 20_000)))
			want, err1 := read(whole, off, n)
			got, err2 := read(set, off, n)
			if err1 != nil || err2 != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s [%d,+%d): differs (errs %v, %v)", name, off, n, err1, err2)
			}
		}
	}
	for _, id := range []byte{dvdtest.AC3SubStream, dvdtest.LPCMSubStream} {
		check("audio", whole.AudioSubStreamESSize(id), func(r interface {
			ReadAudioSubStreamData(byte, int64, int) ([]byte, error)
		}, off int64, n int) ([]byte, error) {
			return r.ReadAudioSubStreamData(id, off, n)
		})
	}

	total := whole.TotalESSize(true)
	for i := 0; i < 500; i++ {
		off := rng.Int64N(total - 1)
		n := 1 + rng.IntN(int(min(total-off, 20_000)))
		want, _ := whole.ReadESData(off, n, true)
		got, err := set.ReadESData(off, n, true)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("video [%d,+%d): differs (err %v)", off, n, err)
		}
	}
	if _, err := set.ReadESData(total-1, 2, true); err == nil {
		t.Error("read past the end of the set succeeded")
	}
}

func TestVOBSet_HintedByteReads(t *testing.T) {
	disc := testDisc(true)
	whole, set := testVOBSet(t, disc, 33, 70)

	wholeHint, setHint := -1, -1
	for off := int64(0); off < whole.TotalESSize(true); off++ {
		var want, got byte
		var ok1, ok2 bool
		want, wholeHint, ok1 = whole.ReadESByteWithHint(off, true, wholeHint)
		got, setHint, ok2 = set.ReadESByteWithHint(off, true, setHint)
		if !ok1 || !ok2 || got != want {
			t.Fatalf("video byte %d: got %x (ok %v), want %x (ok %v)", off, got, ok2, want, ok1)
		}
	}
	for _, id := range []byte{dvdtest.AC3SubStream, dvdtest.LPCMSubStream} {
		wholeHint, setHint = -1, -1
		// Backwards, as expandMatch reads before a sync point.
		for off := whole.AudioSubStreamESSize(id) - 1; off >= 0; off-- {
			var want, got byte
			var ok1, ok2 bool
			want, wholeHint, ok1 = whole.ReadAudioByteWithHint(id, off, wholeHint)
			got, setHint, ok2 = set.ReadAudioByteWithHint(id, off, setHint)
			// The final byte of an odd-length LPCM stream has no swap partner.
			if ok1 != ok2 || got != want || (!ok1 && off != whole.AudioSubStreamESSize(id)-1) {
				t.Fatalf("sub-stream %x byte %d: got %x (ok %v), want %x (ok %v)", id, off, got, ok2, want, ok1)
			}
		}
	}
	if _, _, ok := set.ReadESByteWithHint(set.TotalESSize(true), true, -1); ok {
		t.Error("byte read past the end of the set succeeded")
	}
}

func TestVOBSet_Segments(t *testing.T) {
	disc := testDisc(false)
	_, set := testVOBSet(t, disc, 50, 50)
	b1, b2 := set.video.starts[1], set.video.starts[2]

	segs := set.Segments(true, 0, b1-10, b2-b1+30)
	want := []FileSegment{
		{Part: 0, ESOffset: b1 - 10, Size: 10},
		{Part: 1, ESOffset: 0, Size: b2 - b1},
		{Part: 2, ESOffset: 0, Size: 20},
	}
	if !slices.Equal(segs, want) {
		t.Errorf("Segments = %+v, want %+v", segs, want)
	}
	if segs := set.Segments(true, 0, 5, 10); len(segs) != 1 || segs[0] != (FileSegment{0, 5, 10}) {
		t.Errorf("single-file Segments = %+v", segs)
	}
}

// A part with no data for a stream must not swallow offsets of that stream.
func TestVOBSet_PartWithoutAudio(t *testing.T) {
	disc := testDisc(false)
	var videoOnly, rest [][]byte
	for _, p := range disc.Packs {
		if p[17] == 0xE0 && len(videoOnly) < 30 {
			videoOnly = append(videoOnly, p)
		} else {
			rest = append(rest, p)
		}
	}
	first := parsePS(t, bytes.Join(rest[:40], nil))
	middle := parsePS(t, bytes.Join(videoOnly, nil))
	last := parsePS(t, bytes.Join(rest[40:], nil))
	set := newVOBSet([]*MPEGPSParser{first, middle, last})

	id := byte(dvdtest.AC3SubStream)
	b := first.AudioSubStreamESSize(id)
	segs := set.Segments(false, id, b-4, 8)
	want := []FileSegment{{Part: 0, ESOffset: b - 4, Size: 4}, {Part: 2, ESOffset: 0, Size: 4}}
	if !slices.Equal(segs, want) {
		t.Errorf("Segments = %+v, want %+v", segs, want)
	}
}

func sortedLocations(idx *Index) map[uint64][]Location {
	idx.SortLocationsByOffset()
	return idx.HashToLocations
}

func TestIndexer_VideoTSFolderMatchesISO(t *testing.T) {
	disc := testDisc(true)
	isoDir := t.TempDir()
	if err := disc.WriteISO(isoDir, "disc.iso"); err != nil {
		t.Fatal(err)
	}
	folderDir := t.TempDir()
	vobs, err := disc.WriteVideoTS(folderDir, 60, 60)
	if err != nil {
		t.Fatal(err)
	}

	build := func(dir string) *Index {
		t.Helper()
		ix, err := NewIndexer(dir, DefaultWindowSize)
		if err != nil {
			t.Fatal(err)
		}
		if ix.SourceType() != TypeDVD {
			t.Fatalf("%s: type %v, want DVD", dir, ix.SourceType())
		}
		var last int64
		if err := ix.Build(func(processed, total int64) {
			if processed < last || processed > total {
				t.Fatalf("progress %d/%d after %d", processed, total, last)
			}
			last = processed
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ix.Index().Close() })
		return ix.Index()
	}
	isoIdx := build(isoDir)
	folderIdx := build(folderDir)

	var gotFiles []string
	for _, f := range folderIdx.Files {
		gotFiles = append(gotFiles, f.RelativePath)
	}
	if !slices.Equal(gotFiles, vobs) {
		t.Errorf("files = %v, want %v", gotFiles, vobs)
	}
	if len(folderIdx.ESReaders) != 1 || len(folderIdx.FileESReaders) != len(vobs) {
		t.Fatalf("ESReaders = %d, FileESReaders = %d", len(folderIdx.ESReaders), len(folderIdx.FileESReaders))
	}
	if !folderIdx.UsesESOffsets {
		t.Error("folder index does not use ES offsets")
	}

	want, got := sortedLocations(isoIdx), sortedLocations(folderIdx)
	if len(want) < 200 {
		t.Fatalf("ISO index has only %d hashes", len(want))
	}
	if len(got) != len(want) {
		t.Fatalf("folder index has %d hashes, ISO index %d", len(got), len(want))
	}
	for h, locs := range want {
		if !slices.Equal(got[h], locs) {
			t.Fatalf("hash %x: folder locations %+v, ISO %+v", h, got[h], locs)
		}
	}

	codecs, err := DetectSourceCodecs(folderIdx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(codecs.AudioCodecs, CodecLPCMAudio) || !slices.Contains(codecs.AudioCodecs, CodecAC3Audio) {
		t.Errorf("codecs from folder index = %+v", codecs)
	}
}

func TestIndexer_VideoTSRawIndexing(t *testing.T) {
	disc := testDisc(false)
	dir := t.TempDir()
	if _, err := disc.WriteVideoTS(dir, 50); err != nil {
		t.Fatal(err)
	}
	ix, err := NewIndexerWithOptions(dir, DefaultWindowSize, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := ix.Build(nil); err != nil {
		t.Fatal(err)
	}
	defer ix.Index().Close()
	idx := ix.Index()
	if idx.UsesESOffsets || idx.FileESReaders != nil || len(idx.Files) != 2 {
		t.Errorf("raw folder index: UsesESOffsets=%v FileESReaders=%v files=%d", idx.UsesESOffsets, idx.FileESReaders, len(idx.Files))
	}
	if filepath.Base(idx.Files[1].RelativePath) != "VTS_01_2.VOB" {
		t.Errorf("second file = %s", idx.Files[1].RelativePath)
	}
}
