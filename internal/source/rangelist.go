package source

import "fmt"

// RangeList is a read-only sequence of PES payload ranges, in stream order.
type RangeList struct {
	slice []PESPayloadRange
	runs  *rangeRuns
}

// NewRangeList returns a RangeList over ranges, which it does not copy.
func NewRangeList(ranges []PESPayloadRange) RangeList {
	return RangeList{slice: ranges}
}

// Len returns the number of ranges.
func (l RangeList) Len() int {
	if l.runs != nil {
		return l.runs.count
	}
	return len(l.slice)
}

// Iter returns an iterator positioned at the first range.
func (l RangeList) Iter() RangeIter {
	return RangeIter{slice: l.slice, runs: l.runs}
}

// RangeIter walks a RangeList.
type RangeIter struct {
	slice []PESPayloadRange
	runs  *rangeRuns
	pos   int // index into slice, or of the current run
	k     int // next range within the current run
}

// Next returns the next range, or false at the end of the list. Ranges added
// to a rangeRuns after that are returned by later calls.
func (it *RangeIter) Next() (PESPayloadRange, bool) {
	if it.runs == nil {
		if it.pos >= len(it.slice) {
			return PESPayloadRange{}, false
		}
		r := it.slice[it.pos]
		it.pos++
		return r, true
	}
	if it.pos >= it.runs.numRuns {
		return PESPayloadRange{}, false
	}
	run := it.runs.run(it.pos)
	if it.k >= run.count() {
		if it.pos+1 >= it.runs.numRuns {
			return PESPayloadRange{}, false
		}
		it.pos++
		it.k = 0
		run = it.runs.run(it.pos)
	}
	r := run.at(it.k)
	it.k++
	return r, true
}

// A transport stream has a payload range per 192-byte packet, a quarter of a
// billion of them in a large clip, so they are stored as runs: consecutive
// ranges of one size, evenly spaced in the file and contiguous in the stream.
const (
	runSizeBits   = 24
	runCountBits  = 16
	runGapBits    = 8
	maxRunSize    = 1<<runSizeBits - 1
	maxRunCount   = 1<<runCountBits - 1
	maxRunGap     = 1<<runGapBits - 1
	maxRunsOffset = 1 << 40 // file and stream offsets must be below this

	runBlockShift = 12
	runBlockLen   = 1 << runBlockShift
)

// rangeRun packs a run into 16 bytes.
type rangeRun struct {
	file uint64 // file offset of the first range (40 bits), range size (24)
	es   uint64 // ES offset of the first range (40), count (16), gap between ranges in the file (8)
}

func newRangeRun(r PESPayloadRange, count, gap int) rangeRun {
	return rangeRun{
		file: uint64(r.FileOffset)<<runSizeBits | uint64(r.Size),
		es:   uint64(r.ESOffset)<<(runCountBits+runGapBits) | uint64(count)<<runGapBits | uint64(gap),
	}
}

func (r rangeRun) fileOffset() int64 { return int64(r.file >> runSizeBits) }
func (r rangeRun) size() int         { return int(r.file & maxRunSize) }
func (r rangeRun) esOffset() int64   { return int64(r.es >> (runCountBits + runGapBits)) }
func (r rangeRun) count() int        { return int(r.es >> runGapBits & maxRunCount) }
func (r rangeRun) gap() int          { return int(r.es & maxRunGap) }

// at returns the k-th range of the run.
func (r rangeRun) at(k int) PESPayloadRange {
	size := r.size()
	return PESPayloadRange{
		FileOffset: r.fileOffset() + int64(k)*int64(size+r.gap()),
		Size:       size,
		ESOffset:   r.esOffset() + int64(k)*int64(size),
	}
}

// reciprocals[n] is 2^reciprocalShift/n, rounded up. The matcher divides by a
// packet's payload size for every byte it reads, and multiplying is faster.
// The result is exact: an offset within a run of ranges this small is below
// 2^24, so the rounding adds less than 2^-16 to the quotient, whose fraction
// is at most 1-2^-8.
var reciprocals = func() (t [256]uint64) {
	for n := 1; n < len(t); n++ {
		t[n] = (1<<reciprocalShift + uint64(n) - 1) / uint64(n)
	}
	return t
}()

const reciprocalShift = 40

// locate returns the file offset of the byte at esOffset, and false if the
// run does not hold it.
func (r rangeRun) locate(esOffset int64) (int64, bool) {
	off := uint64(esOffset - r.esOffset())
	size := r.file & maxRunSize
	if off >= size*(r.es>>runGapBits&maxRunCount) {
		return 0, false
	}
	var k uint64
	if size < uint64(len(reciprocals)) {
		k = off * reciprocals[size] >> reciprocalShift
	} else {
		k = off / size
	}
	return r.fileOffset() + int64(off+k*(r.es&maxRunGap)), true
}

// rangeRuns is an append-only list of payload ranges stored as runs. Runs
// live in fixed-size blocks, so that growing never copies the whole list. A
// nil *rangeRuns is an empty list.
type rangeRuns struct {
	blocks  [][]rangeRun // all full but the last
	numRuns int
	count   int             // ranges
	last    PESPayloadRange // the last range
	lastRun rangeRun        // the last run, also in blocks
}

func (l *rangeRuns) run(i int) rangeRun {
	return l.blocks[i>>runBlockShift][i&(runBlockLen-1)]
}

func (l *rangeRuns) setLastRun(run rangeRun) {
	b := l.blocks[len(l.blocks)-1]
	b[len(b)-1] = run
	l.lastRun = run
}

func (l *rangeRuns) pushRun(r PESPayloadRange) {
	n := len(l.blocks)
	if n == 0 {
		// Most streams of a disc are in small clips: let this one grow.
		l.blocks = append(l.blocks, nil)
		n = 1
	} else if len(l.blocks[n-1]) == runBlockLen {
		l.blocks = append(l.blocks, make([]rangeRun, 0, runBlockLen))
		n++
	}
	run := newRangeRun(r, 1, 0)
	l.blocks[n-1] = append(l.blocks[n-1], run)
	l.lastRun = run
	l.numRuns++
}

// append adds r to the end of the list. Ranges must come in file and ES order.
func (l *rangeRuns) append(r PESPayloadRange) {
	for r.Size > maxRunSize {
		l.append(PESPayloadRange{FileOffset: r.FileOffset, Size: maxRunSize, ESOffset: r.ESOffset})
		r.FileOffset += maxRunSize
		r.ESOffset += maxRunSize
		r.Size -= maxRunSize
	}
	if r.Size <= 0 {
		return
	}
	if l.count > 0 && r.Size == l.last.Size && r.ESOffset == l.last.ESOffset+int64(r.Size) {
		gap := r.FileOffset - l.last.FileOffset - int64(r.Size)
		n := l.lastRun.count()
		if gap >= 0 && gap <= maxRunGap && n < maxRunCount && (n == 1 || gap == int64(l.lastRun.gap())) {
			run := l.lastRun
			run.es += 1 << runGapBits
			if n == 1 {
				run.es |= uint64(gap)
			}
			l.setLastRun(run)
			l.last = r
			l.count++
			return
		}
	}
	l.pushRun(r)
	l.last = r
	l.count++
}

// appendMerged is append, but extends the last range if r continues it in
// both the file and the stream.
func (l *rangeRuns) appendMerged(r PESPayloadRange) {
	if l.count == 0 || r.Size <= 0 || l.last.Size+r.Size > maxRunSize ||
		r.FileOffset != l.last.FileOffset+int64(l.last.Size) ||
		r.ESOffset != l.last.ESOffset+int64(l.last.Size) {
		l.append(r)
		return
	}
	l.last.Size += r.Size
	if n := l.lastRun.count(); n > 1 {
		// Take the last range out of its run: it no longer has its size.
		l.setLastRun(newRangeRun(l.lastRun.at(0), n-1, l.lastRun.gap()))
		if n == 2 {
			// A single range has no gap to match.
			l.setLastRun(newRangeRun(l.lastRun.at(0), 1, 0))
		}
		l.pushRun(l.last)
		return
	}
	l.setLastRun(newRangeRun(l.last, 1, 0))
}

// list returns l as a RangeList.
func (l *rangeRuns) list() RangeList {
	if l == nil {
		return RangeList{}
	}
	return RangeList{runs: l}
}

func (l *rangeRuns) len() int {
	if l == nil {
		return 0
	}
	return l.count
}

// esSize returns the total ES size of the list.
func (l *rangeRuns) esSize() int64 {
	if l == nil || l.count == 0 {
		return 0
	}
	return l.last.ESOffset + int64(l.last.Size)
}

// prefix returns the ranges holding the first n bytes of the stream.
func (l *rangeRuns) prefix(n int64) []PESPayloadRange {
	var ranges []PESPayloadRange
	it := l.list().Iter()
	for {
		r, ok := it.Next()
		if !ok || r.ESOffset >= n {
			return ranges
		}
		ranges = append(ranges, r)
	}
}

// findRun returns the index of the run holding esOffset, or -1.
func (l *rangeRuns) findRun(esOffset int64) int {
	if l == nil {
		return -1
	}
	low, high := 0, l.numRuns-1
	for low <= high {
		mid := (low + high) / 2
		run := l.run(mid)
		if start := run.esOffset(); esOffset < start {
			high = mid - 1
		} else if esOffset >= start+int64(run.size())*int64(run.count()) {
			low = mid + 1
		} else {
			return mid
		}
	}
	return -1
}

// seek returns an iterator positioned at the range holding esOffset.
func (l *rangeRuns) seek(esOffset int64) (RangeIter, bool) {
	i := l.findRun(esOffset)
	if i < 0 {
		return RangeIter{}, false
	}
	run := l.run(i)
	return RangeIter{runs: l, pos: i, k: int((esOffset - run.esOffset()) / int64(run.size()))}, true
}

// readByte is readByteWithHint for a rangeRuns; hints are run indexes.
func (l *rangeRuns) readByte(data []byte, mr *multiRegionData, dataSize, esOffset int64, hint int) (byte, int, bool) {
	if l == nil {
		return 0, -1, false
	}
	if hint >= 0 && hint < l.numRuns {
		if off, ok := l.run(hint).locate(esOffset); ok && off < dataSize {
			return readByteAt(data, mr, off), hint, true
		}
		if hint+1 < l.numRuns {
			if off, ok := l.run(hint + 1).locate(esOffset); ok && off < dataSize {
				return readByteAt(data, mr, off), hint + 1, true
			}
		}
		if hint > 0 {
			if off, ok := l.run(hint - 1).locate(esOffset); ok && off < dataSize {
				return readByteAt(data, mr, off), hint - 1, true
			}
		}
	}
	i := l.findRun(esOffset)
	if i < 0 {
		return 0, -1, false
	}
	if off, ok := l.run(i).locate(esOffset); ok && off < dataSize {
		return readByteAt(data, mr, off), i, true
	}
	return 0, -1, false
}

// read is readFromRanges for a rangeRuns.
func (l *rangeRuns) read(data []byte, mr *multiRegionData, dataSize, esOffset int64, size int) ([]byte, error) {
	it, ok := l.seek(esOffset)
	if !ok {
		return nil, fmt.Errorf("ES offset %d not found in ranges", esOffset)
	}
	var result []byte
	for remaining := size; ; {
		r, ok := it.Next()
		if !ok || esOffset < r.ESOffset {
			return result, nil
		}
		skip := esOffset - r.ESOffset
		n := min(remaining, r.Size-int(skip))
		start := r.FileOffset + skip
		end := start + int64(n)
		if end > dataSize {
			if len(result) > 0 {
				return result, nil
			}
			return nil, fmt.Errorf("failed to read ES data: offset out of range")
		}
		piece := readSliceAt(data, mr, start, end)
		if n == size {
			return piece, nil // within one range: zero-copy
		}
		if result == nil {
			result = make([]byte, 0, size)
		}
		result = append(result, piece...)
		esOffset += int64(n)
		if remaining -= n; remaining == 0 {
			return result, nil
		}
	}
}

// rawRanges is rawRangesFromPESRanges for a rangeRuns.
func (l *rangeRuns) rawRanges(esOffset int64, size int) ([]RawRange, error) {
	it, ok := l.seek(esOffset)
	if !ok {
		return nil, fmt.Errorf("ES offset %d not found in ranges", esOffset)
	}
	var result []RawRange
	for size > 0 {
		r, ok := it.Next()
		if !ok || esOffset < r.ESOffset {
			return nil, fmt.Errorf("could not map entire ES region: %d bytes remaining", size)
		}
		skip := esOffset - r.ESOffset
		n := min(size, r.Size-int(skip))
		result = append(result, RawRange{FileOffset: r.FileOffset + skip, Size: n})
		esOffset += int64(n)
		size -= n
	}
	return result, nil
}
