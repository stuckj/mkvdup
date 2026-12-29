package source

import (
	"fmt"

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

// indexTracks indexes the sync points of every track in a single walk
// through the file: the tracks' ranges are merged by file offset, so the
// data is read once, front to back, however many tracks there are.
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

	dataSize := p.DataSize()
	processed := 0
	for len(h) > 0 {
		t := h[0]
		// Take ranges from t until another track's next range comes first.
		limit := h.secondOffset()
		for !t.done && t.next.FileOffset <= limit {
			r := t.next
			t.advance()
			if r.FileOffset+int64(r.Size) <= dataSize {
				idx.indexRange(fileIndex, p, t, r)
			}
			processed++
			if processed%10000 == 0 && progress != nil {
				progress(r.FileOffset)
			}
		}
		if t.done {
			h.pop()
		} else {
			h.down(0)
		}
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

// indexRange adds the sync points within one PES payload range of t.
func (idx *Indexer) indexRange(fileIndex uint16, p esDataProvider, t *indexTrack, r PESPayloadRange) {
	rangeData := p.DataSlice(r.FileOffset, r.Size)

	var syncPoints []int
	if t.grid > 0 {
		for es := (r.ESOffset + t.grid - 1) / t.grid * t.grid; es < r.ESOffset+int64(r.Size); es += t.grid {
			syncPoints = append(syncPoints, int(es-r.ESOffset))
		}
	} else {
		syncPoints = t.find(rangeData)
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
			t.fast++
		} else {
			// The window crosses into the next range, or must be swapped.
			var err error
			if t.isVideo {
				window, err = p.ReadESData(syncESOffset, ws, true)
			} else {
				window, err = p.ReadAudioSubStreamData(t.subStreamID, syncESOffset, ws)
			}
			if err != nil || len(window) < ws {
				t.skipped++
				continue
			}
			t.slow++
		}

		hash := xxhash.Sum64(window)
		idx.index.HashToLocations[hash] = append(idx.index.HashToLocations[hash], Location{
			FileIndex:        fileIndex,
			Offset:           t.esBase + syncESOffset,
			IsVideo:          t.isVideo,
			AudioSubStreamID: t.subStreamID,
		})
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
