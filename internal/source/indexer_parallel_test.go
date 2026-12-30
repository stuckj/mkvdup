package source

import (
	"reflect"
	"slices"
	"testing"
)

// TestIndexTracks_MatchesSerial checks that spreading the walk over several
// workers yields the index a single pass over all the ranges does, with
// every hash's locations in the same order, and steady progress.
func TestIndexTracks_MatchesSerial(t *testing.T) {
	clip := longSplitClip()
	p := NewMPEGTSParser(clip.data)
	if err := p.Parse(); err != nil {
		t.Fatal(err)
	}
	newIndexer := func() *Indexer {
		return &Indexer{windowSize: 64, index: &Index{HashToLocations: make(map[uint64][]Location)}}
	}

	parallel := newIndexer()
	tracks := parallel.blurayTracks(p, p)
	var progress []int64
	parallel.indexTracks(0, p, tracks, func(off int64) { progress = append(progress, off) })

	serial := newIndexer()
	var all indexBatch
	serialTracks := serial.blurayTracks(p, p)
	var h trackHeap
	for _, tr := range serialTracks {
		if tr != nil {
			tr.esBase = esBaseOf(p, tr.isVideo, tr.subStreamID)
			tr.iter = tr.ranges.Iter()
			tr.advance()
			h = append(h, tr)
		}
	}
	h.init()
	for len(h) > 0 {
		tr := h[0]
		all.ranges = append(all.ranges, rangeRef{tr, tr.next})
		if tr.advance(); tr.done {
			h.pop()
		} else {
			h.down(0)
		}
	}
	if len(all.ranges) < 10*indexBatchRanges {
		t.Fatalf("only %d ranges: too few to need several workers", len(all.ranges))
	}
	serial.indexRanges(0, p, &all)
	for _, f := range all.found {
		serial.index.HashToLocations[f.hash] = append(serial.index.HashToLocations[f.hash], f.loc)
	}

	if len(serial.index.HashToLocations) == 0 {
		t.Fatal("nothing indexed")
	}
	if !reflect.DeepEqual(parallel.index.HashToLocations, serial.index.HashToLocations) {
		t.Errorf("parallel index has %d hashes and differs from the serial one with %d",
			len(parallel.index.HashToLocations), len(serial.index.HashToLocations))
	}
	for i, tr := range tracks {
		if tr == nil {
			continue
		}
		got := syncCounts{tr.fast, tr.slow, tr.skipped}
		var want syncCounts
		if c := all.counts[serialTracks[i]]; c != nil {
			want = *c
		}
		if got != want {
			t.Errorf("track %d: counts %+v, want %+v", i, got, want)
		}
	}
	if !slices.IsSorted(progress) || len(progress) < 10 || progress[len(progress)-1] > int64(len(clip.data)) {
		t.Errorf("progress = %v", progress)
	}
}
