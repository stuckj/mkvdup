package source

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"testing"
)

// collectRanges returns the ranges of l as a slice.
func collectRanges(l RangeList) []PESPayloadRange {
	var ranges []PESPayloadRange
	it := l.Iter()
	for {
		r, ok := it.Next()
		if !ok {
			return ranges
		}
		ranges = append(ranges, r)
	}
}

// randomRanges returns n ranges like those of a transport stream: mostly
// evenly spaced full packets, with breaks of every kind in between.
func randomRanges(rng *rand.Rand, n int) []PESPayloadRange {
	ranges := make([]PESPayloadRange, 0, n)
	var file, es int64
	for range n {
		size, gap := 184, 8
		switch rng.IntN(12) {
		case 0:
			size = 1 + rng.IntN(184)
		case 1:
			gap = 0
		case 2:
			gap = rng.IntN(600)
		}
		file += int64(gap)
		ranges = append(ranges, PESPayloadRange{FileOffset: file, Size: size, ESOffset: es})
		file += int64(size)
		es += int64(size)
	}
	return ranges
}

func TestRangeRuns_MatchesSlice(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	// Enough for several blocks of runs.
	ranges := randomRanges(rng, 60000)
	last := ranges[len(ranges)-1]
	data := make([]byte, last.FileOffset+int64(last.Size))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	size, total := int64(len(data)), totalESSizeFromRanges(ranges)

	l := &rangeRuns{}
	for _, r := range ranges {
		l.append(r)
	}
	if len(l.blocks) < 3 {
		t.Fatalf("only %d blocks", len(l.blocks))
	}
	if !slices.Equal(collectRanges(l.list()), ranges) || l.len() != len(ranges) || l.esSize() != total {
		t.Fatal("list differs from the ranges appended")
	}
	if got := l.prefix(1000); !slices.Equal(got, ranges[:len(got)]) || totalESSizeFromRanges(got) < 1000 {
		t.Errorf("prefix(1000) = %v", got)
	}

	// Sequential, backward and random byte reads.
	hint, wantHint := -1, -1
	for i := range int64(300000) {
		es := i
		switch i / 100000 {
		case 1:
			es = total - 1 - i%100000
		case 2:
			es = rng.Int64N(total)
		}
		var got, want byte
		var ok bool
		got, hint, ok = l.readByte(data, nil, size, es, hint)
		want, wantHint, _ = readByteWithHint(data, nil, size, ranges, es, wantHint)
		if !ok || got != want {
			t.Fatalf("readByte(%d) = %d, %v, want %d", es, got, ok, want)
		}
	}

	// Multi-range reads, up to and past the end.
	for range 20000 {
		es, n := rng.Int64N(total), 1+rng.IntN(2000)
		if rng.IntN(10) == 0 {
			es = total - 1 - rng.Int64N(1000)
		}
		got, err := l.read(data, nil, size, es, n)
		want, wantErr := readFromRanges(data, nil, size, ranges, es, n)
		if !bytes.Equal(got, want) || (err == nil) != (wantErr == nil) {
			t.Fatalf("read(%d, %d): %d bytes, %v, want %d, %v", es, n, len(got), err, len(want), wantErr)
		}
		raw, err := l.rawRanges(es, n)
		wantRaw, wantErr := rawRangesFromPESRanges(ranges, es, n)
		if !slices.Equal(raw, wantRaw) || (err == nil) != (wantErr == nil) {
			t.Fatalf("rawRanges(%d, %d) = %v, %v, want %v, %v", es, n, raw, err, wantRaw, wantErr)
		}
	}

	for _, es := range []int64{-1, total, total + 5} {
		if _, _, ok := l.readByte(data, nil, size, es, 0); ok {
			t.Errorf("readByte(%d) succeeded", es)
		}
		if _, err := l.read(data, nil, size, es, 1); err == nil {
			t.Errorf("read(%d) succeeded", es)
		}
	}
	// Data cut short: reads stop at its end.
	if _, _, ok := l.readByte(data, nil, last.FileOffset, total-1, -1); ok {
		t.Error("readByte past the data succeeded")
	}
}

func TestRangeRuns_AppendMerged(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	ranges := randomRanges(rng, 20000)
	l := &rangeRuns{}
	for _, r := range ranges {
		l.appendMerged(r)
	}
	if !slices.Equal(collectRanges(l.list()), mergeAdjacentRanges(ranges)) {
		t.Error("merged list differs from mergeAdjacentRanges")
	}
}

// TestRangeRuns_Limits covers values at and beyond what a run's fields hold.
func TestRangeRuns_Limits(t *testing.T) {
	l := &rangeRuns{}
	var want []PESPayloadRange
	add := func(gap int64, size int) {
		var file, es int64
		if n := len(want); n > 0 {
			file = want[n-1].FileOffset + int64(want[n-1].Size)
			es = want[n-1].ESOffset + int64(want[n-1].Size)
		}
		r := PESPayloadRange{FileOffset: file + gap, Size: size, ESOffset: es}
		want = append(want, r)
		l.append(r)
	}
	for range 2*maxRunCount + 10 {
		add(8, 184)
	}
	if l.numRuns != 3 {
		t.Errorf("%d runs, want 3", l.numRuns)
	}
	add(maxRunGap, 184)
	add(maxRunGap, 184)
	add(maxRunGap+1, 184)
	add(0, maxRunSize)
	add(0, maxRunSize)
	add(1<<39, 100) // offsets near the limit
	add(8, 100)
	if !slices.Equal(collectRanges(l.list()), want) {
		t.Error("ranges differ")
	}

	// A larger range is split; empty ones are dropped.
	big := &rangeRuns{}
	big.append(PESPayloadRange{Size: 2*maxRunSize + 5})
	big.append(PESPayloadRange{FileOffset: 2*maxRunSize + 5, ESOffset: 2*maxRunSize + 5})
	if big.len() != 3 || big.esSize() != 2*maxRunSize+5 {
		t.Errorf("got %d ranges, %d bytes", big.len(), big.esSize())
	}

	var empty *rangeRuns
	if _, _, ok := empty.readByte(nil, nil, 0, 0, 0); ok || empty.len() != 0 || empty.esSize() != 0 || empty.list().Len() != 0 {
		t.Error("nil list is not empty")
	}
	if _, err := empty.read(nil, nil, 0, 0, 1); err == nil {
		t.Error("read from nil list succeeded")
	}
}

// TestRangeRun_Locate checks every size a table lookup replaces division
// for, around each range boundary of the longest run, and a larger size.
func TestRangeRun_Locate(t *testing.T) {
	for _, size := range append([]int{256, 2028, maxRunSize}, seq(1, 255)...) {
		run := newRangeRun(PESPayloadRange{FileOffset: 1000, Size: size, ESOffset: 500}, maxRunCount, 8)
		for _, k := range append([]int{maxRunCount - 1, maxRunCount / 2}, seq(0, 300)...) {
			r := run.at(k)
			for _, d := range []int{0, size - 1} {
				got, ok := run.locate(r.ESOffset + int64(d))
				if want := r.FileOffset + int64(d); !ok || got != want {
					t.Fatalf("size %d, range %d, byte %d: %d, %v, want %d", size, k, d, got, ok, want)
				}
			}
		}
		if _, ok := run.locate(499); ok {
			t.Error("located a byte before the run")
		}
		if _, ok := run.locate(500 + int64(size)*maxRunCount); ok {
			t.Error("located a byte after the run")
		}
	}
}

func seq(from, to int) []int {
	var s []int
	for i := from; i <= to; i++ {
		s = append(s, i)
	}
	return s
}

// TestRangeIter_SeesAppended checks that an iterator that reached the end
// goes on with ranges appended later, as the splitters rely on.
func TestRangeIter_SeesAppended(t *testing.T) {
	ranges := randomRanges(rand.New(rand.NewPCG(5, 6)), 5000)
	l := &rangeRuns{}
	it := l.list().Iter()
	var got []PESPayloadRange
	for i, r := range ranges {
		l.append(r)
		if i%7 == 0 {
			for {
				r, ok := it.Next()
				if !ok {
					break
				}
				got = append(got, r)
			}
		}
	}
	if len(got) < len(ranges)-7 || !slices.Equal(got, ranges[:len(got)]) {
		t.Errorf("got %d ranges that differ from those appended", len(got))
	}
}

// BenchmarkRangeByteRead compares the matcher's per-byte read path on the
// two ways of storing ranges, reading a transport stream sequentially.
func BenchmarkRangeByteRead(b *testing.B) {
	var ranges []PESPayloadRange
	l := &rangeRuns{}
	for i := range int64(200000) {
		if i%12 == 11 {
			continue // another stream's packet
		}
		r := PESPayloadRange{FileOffset: i*192 + 8, Size: 184, ESOffset: int64(len(ranges)) * 184}
		ranges = append(ranges, r)
		l.append(r)
	}
	data := make([]byte, 200000*192)
	size, total := int64(len(data)), l.esSize()
	b.Run("slice", func(b *testing.B) {
		hint := -1
		for i := 0; i < b.N; i++ {
			_, hint, _ = readByteWithHint(data, nil, size, ranges, int64(i)%total, hint)
		}
	})
	b.Run("runs", func(b *testing.B) {
		hint := -1
		for i := 0; i < b.N; i++ {
			_, hint, _ = l.readByte(data, nil, size, int64(i)%total, hint)
		}
	})
}

// mergeAdjacentRanges merges consecutive PESPayloadRange entries that are
// contiguous in both file offset and ES offset. It is the reference for
// appendMerged.
func mergeAdjacentRanges(ranges []PESPayloadRange) []PESPayloadRange {
	if len(ranges) <= 1 {
		return ranges
	}
	merged := make([]PESPayloadRange, 0, len(ranges)/2)
	merged = append(merged, ranges[0])
	for i := 1; i < len(ranges); i++ {
		last := &merged[len(merged)-1]
		r := ranges[i]
		if r.FileOffset == last.FileOffset+int64(last.Size) &&
			r.ESOffset == last.ESOffset+int64(last.Size) {
			last.Size += r.Size
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}
