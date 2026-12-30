package source

import (
	"fmt"
	"runtime"

	"github.com/cespare/xxhash/v2"
)

// esDataProvider is the interface the ES-aware indexer reads through.
// MPEGPSParser, MPEGTSParser, isoM2TSAdapter and vobPartView implement it.
type esDataProvider interface {
	Data() []byte
	DataSlice(off int64, size int) []byte
	DataSize() int64
	VideoRangeList() RangeList
	AudioRangeList(subStreamID byte) RangeList
	ReadESData(esOffset int64, size int, isVideo bool) ([]byte, error)
	ReadAudioSubStreamData(subStreamID byte, esOffset int64, size int) ([]byte, error)
	IsLPCMSubStream(subStreamID byte) bool
}

// syncPointFinder is a function that returns sync point offsets within data.
type syncPointFinder func(data []byte) []int

// indexTrack is one elementary stream to index: its PES payload ranges, in
// file order, and how to find sync points in them.
type indexTrack struct {
	ranges      RangeList
	isVideo     bool
	subStreamID byte
	esSize      int64 // windows must end within this ES size
	find        syncPointFinder
	// grid, when non-zero, replaces find: sync points fall at ES offsets
	// that are multiples of grid.
	grid int64
	// swapped is true when reads return the stream byte-swapped (LPCM), so
	// a window can never be hashed in place.
	swapped bool

	esBase              int64
	iter                RangeIter
	next                PESPayloadRange // the range to index next, unless done
	done                bool
	fast, slow, skipped int
}

// advance moves t to its next range.
func (t *indexTrack) advance() {
	var ok bool
	t.next, ok = t.iter.Next()
	t.done = !ok
}

// videoTrack returns the video track of p, or nil if it has none.
func videoTrack(p esDataProvider, esSize int64) *indexTrack {
	if esSize <= 0 {
		return nil
	}
	return &indexTrack{ranges: p.VideoRangeList(), isVideo: true, esSize: esSize, find: FindVideoNALStarts}
}

// audioTrack returns an audio or subtitle sub-stream track of p using find,
// or nil if the sub-stream is empty.
func audioTrack(p esDataProvider, subStreamID byte, esSize int64, find syncPointFinder) *indexTrack {
	if esSize <= 0 {
		return nil
	}
	return &indexTrack{
		ranges:      p.AudioRangeList(subStreamID),
		subStreamID: subStreamID,
		esSize:      esSize,
		find:        find,
		swapped:     p.IsLPCMSubStream(subStreamID),
	}
}

// indexBatchRanges is how many payload ranges are handed to a worker at once:
// about 1.5 MB of a transport stream.
const indexBatchRanges = 8192

// rangeRef is one payload range to index.
type rangeRef struct {
	t *indexTrack
	r PESPayloadRange
}

// indexedLocation is one sync point found.
type indexedLocation struct {
	hash uint64
	loc  Location
}

// indexBatch is a stretch of the merged walk, indexed as a unit.
type indexBatch struct {
	ranges []rangeRef
	end    int64 // file offset of the last range
	found  []indexedLocation
	counts map[*indexTrack]*syncCounts
	done   chan struct{}
}

// syncCounts counts the sync points of one track by how they were read.
type syncCounts struct {
	fast, slow, skipped int
}

// indexTracks indexes the sync points of every track in a single walk
// through the file: the tracks' ranges are merged by file offset, so the
// data is read once, front to back, however many tracks there are.
//
// Finding and hashing sync points takes far longer than the walk itself, so
// batches of ranges are spread over the CPUs. They are few enough at a time
// to stay close together in the file, and their results are added in order,
// so the index does not depend on how the work was divided.
//
// progress, if non-nil, is called with the file offset reached.
func (idx *Indexer) indexTracks(fileIndex uint16, p esDataProvider, tracks []*indexTrack, progress func(int64)) {
	h := make(trackHeap, 0, len(tracks))
	for _, t := range tracks {
		if t != nil && t.ranges.Len() > 0 {
			t.esBase = esBaseOf(p, t.isVideo, t.subStreamID)
			t.iter = t.ranges.Iter()
			t.advance()
			h = append(h, t)
		}
	}
	h.init()

	add := func(b *indexBatch) {
		for _, f := range b.found {
			idx.index.HashToLocations[f.hash] = append(idx.index.HashToLocations[f.hash], f.loc)
		}
		for t, c := range b.counts {
			t.fast += c.fast
			t.slow += c.slow
			t.skipped += c.skipped
		}
		if progress != nil {
			progress(b.end)
		}
	}

	workers := runtime.GOMAXPROCS(0)
	var work chan *indexBatch // nil until there is a second batch
	var pending []*indexBatch // handed out, oldest first
	addOldest := func() {
		<-pending[0].done
		add(pending[0])
		pending = pending[1:]
	}
	b := &indexBatch{}
	for len(h) > 0 {
		t := h[0]
		// Take ranges from t until another track's next range comes first.
		limit := h.secondOffset()
		for !t.done && t.next.FileOffset <= limit {
			if len(b.ranges) == indexBatchRanges {
				if work == nil {
					work = make(chan *indexBatch, workers)
					for range workers {
						go func() {
							for b := range work {
								idx.indexRanges(fileIndex, p, b)
								close(b.done)
							}
						}()
					}
				}
				if len(pending) == 2*workers {
					addOldest()
				}
				b.done = make(chan struct{})
				pending = append(pending, b)
				work <- b
				b = &indexBatch{ranges: make([]rangeRef, 0, indexBatchRanges)}
			}
			b.ranges = append(b.ranges, rangeRef{t, t.next})
			b.end = t.next.FileOffset
			t.advance()
		}
		if t.done {
			h.pop()
		} else {
			h.down(0)
		}
	}
	if work != nil {
		close(work)
	}
	for len(pending) > 0 {
		addOldest()
	}
	if len(b.ranges) > 0 {
		idx.indexRanges(fileIndex, p, b)
		add(b)
	}

	if idx.verboseWriter != nil {
		for _, t := range tracks {
			if t == nil || t.ranges.Len() == 0 {
				continue
			}
			kind := "video"
			if !t.isVideo {
				kind = fmt.Sprintf("sub-stream %d", t.subStreamID)
			}
			fmt.Fprintf(idx.verboseWriter, "  [indexTracks] %s: %d sync points indexed (fast=%d, slow/cross-range=%d, skipped=%d)\n",
				kind, t.fast+t.slow, t.fast, t.slow, t.skipped)
		}
	}
}

// indexRanges finds the sync points in b's ranges. It runs concurrently with
// other batches, so it must not modify the index or the tracks.
func (idx *Indexer) indexRanges(fileIndex uint16, p esDataProvider, b *indexBatch) {
	dataSize := p.DataSize()
	b.counts = make(map[*indexTrack]*syncCounts)
	for _, ref := range b.ranges {
		if ref.r.FileOffset+int64(ref.r.Size) <= dataSize {
			idx.indexRange(fileIndex, p, ref.t, ref.r, b)
		}
	}
	b.ranges = nil
}

// indexRange adds the sync points within one PES payload range of t to b.
func (idx *Indexer) indexRange(fileIndex uint16, p esDataProvider, t *indexTrack, r PESPayloadRange, b *indexBatch) {
	rangeData := p.DataSlice(r.FileOffset, r.Size)

	var syncPoints []int
	if t.grid > 0 {
		for es := (r.ESOffset + t.grid - 1) / t.grid * t.grid; es < r.ESOffset+int64(r.Size); es += t.grid {
			syncPoints = append(syncPoints, int(es-r.ESOffset))
		}
	} else {
		syncPoints = t.find(rangeData)
	}

	if len(syncPoints) == 0 {
		return
	}
	counts := b.counts[t]
	if counts == nil {
		counts = &syncCounts{}
		b.counts[t] = counts
	}

	ws := idx.windowSize
	for _, offsetInRange := range syncPoints {
		syncESOffset := r.ESOffset + int64(offsetInRange)
		if syncESOffset+int64(ws) > t.esSize {
			continue
		}

		var window []byte
		if !t.swapped && offsetInRange+ws <= len(rangeData) {
			window = rangeData[offsetInRange : offsetInRange+ws]
			counts.fast++
		} else {
			// The window crosses into the next range, or must be swapped.
			var err error
			if t.isVideo {
				window, err = p.ReadESData(syncESOffset, ws, true)
			} else {
				window, err = p.ReadAudioSubStreamData(t.subStreamID, syncESOffset, ws)
			}
			if err != nil || len(window) < ws {
				counts.skipped++
				continue
			}
			counts.slow++
		}

		b.found = append(b.found, indexedLocation{xxhash.Sum64(window), Location{
			FileIndex:        fileIndex,
			Offset:           t.esBase + syncESOffset,
			IsVideo:          t.isVideo,
			AudioSubStreamID: t.subStreamID,
		}})
	}
}

// trackHeap is a min-heap of tracks ordered by the file offset of each
// track's next range.
type trackHeap []*indexTrack

func (h trackHeap) offset(i int) int64 {
	return h[i].next.FileOffset
}

func (h trackHeap) init() {
	for i := len(h)/2 - 1; i >= 0; i-- {
		h.down(i)
	}
}

// secondOffset returns the smallest next-range offset among the tracks other
// than the root, or the largest offset if there are none.
func (h trackHeap) secondOffset() int64 {
	limit := int64(1<<63 - 1)
	if len(h) > 1 {
		limit = h.offset(1)
	}
	if len(h) > 2 {
		limit = min(limit, h.offset(2))
	}
	return limit
}

func (h trackHeap) down(i int) {
	for {
		least := i
		if c := 2*i + 1; c < len(h) && h.offset(c) < h.offset(least) {
			least = c
		}
		if c := 2*i + 2; c < len(h) && h.offset(c) < h.offset(least) {
			least = c
		}
		if least == i {
			return
		}
		h[i], h[least] = h[least], h[i]
		i = least
	}
}

func (h *trackHeap) pop() {
	old := *h
	n := len(old) - 1
	old[0] = old[n]
	*h = old[:n]
	h.down(0)
}
