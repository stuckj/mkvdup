package dedup

import (
	"testing"

	"github.com/stuckj/mkvdup/internal/source"
)

func TestZigzagRoundTrip(t *testing.T) {
	values := []int64{0, 1, -1, 2, -2, 127, -128, 1000, -1000, 1<<31 - 1, -(1 << 31)}
	for _, v := range values {
		encoded := zigzagEncode(v)
		decoded := zigzagDecode(encoded)
		if decoded != v {
			t.Errorf("zigzag roundtrip failed for %d: encoded=%d, decoded=%d", v, encoded, decoded)
		}
	}
}

func TestZigzagEncode_KnownValues(t *testing.T) {
	tests := []struct {
		input    int64
		expected uint64
	}{
		{0, 0},
		{-1, 1},
		{1, 2},
		{-2, 3},
		{2, 4},
	}
	for _, tt := range tests {
		got := zigzagEncode(tt.input)
		if got != tt.expected {
			t.Errorf("zigzagEncode(%d) = %d, want %d", tt.input, got, tt.expected)
		}
	}
}

func TestFindDefaults(t *testing.T) {
	tests := []struct {
		name     string
		ranges   []source.PESPayloadRange
		wantGap  int64
		wantSize int
	}{
		{
			name:     "empty",
			ranges:   nil,
			wantGap:  0,
			wantSize: 0,
		},
		{
			name:     "single entry",
			ranges:   []source.PESPayloadRange{{FileOffset: 0, Size: 184}},
			wantGap:  0,
			wantSize: 184,
		},
		{
			name: "uniform M2TS pattern",
			ranges: []source.PESPayloadRange{
				{FileOffset: 4, Size: 184},
				{FileOffset: 196, Size: 184},
				{FileOffset: 388, Size: 184},
				{FileOffset: 580, Size: 184},
			},
			wantGap:  8,
			wantSize: 184,
		},
		{
			name: "mixed sizes",
			ranges: []source.PESPayloadRange{
				{FileOffset: 0, Size: 100},
				{FileOffset: 110, Size: 200},
				{FileOffset: 320, Size: 100},
				{FileOffset: 430, Size: 100},
			},
			wantGap:  10,
			wantSize: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotGap, gotSize := findDefaults(source.NewRangeList(tt.ranges))
			if gotGap != tt.wantGap {
				t.Errorf("defaultGap = %d, want %d", gotGap, tt.wantGap)
			}
			if gotSize != tt.wantSize {
				t.Errorf("defaultSize = %d, want %d", gotSize, tt.wantSize)
			}
		})
	}
}

func TestEncodeDecodeRoundTrip_UniformEntries(t *testing.T) {
	// Simulate typical M2TS video: stride=192, size=184, gap=8
	const count = 5000
	ranges := make([]source.PESPayloadRange, count)
	for i := range count {
		ranges[i] = source.PESPayloadRange{
			FileOffset: int64(4 + i*192),
			Size:       184,
			ESOffset:   int64(i * 184),
		}
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	if defGap != 8 || defSize != 184 {
		t.Fatalf("findDefaults = (%d, %d), want (8, 184)", defGap, defSize)
	}

	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)
	t.Logf("Compressed %d uniform entries: %d bytes (%.1f bytes/entry)",
		count, len(compressed), float64(len(compressed))/float64(count))

	// Should be very compact due to RLE
	// First entry: ~2 uvarints (~4 bytes), then one RLE token (~3 bytes)
	if len(compressed) > 20 {
		t.Errorf("compressed size %d too large for %d uniform entries", len(compressed), count)
	}

	// Decode and verify
	sm, err := buildStreamRangeMap(compressed, count, defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	if sm.TotalESSize() != int64(count*184) {
		t.Errorf("TotalESSize = %d, want %d", sm.TotalESSize(), count*184)
	}

	// Read data from various positions using synthetic source data
	sourceData := make([]byte, 4+count*192)
	for i := range sourceData {
		sourceData[i] = byte(i % 256)
	}

	// Read first few bytes of ES
	data, err := sm.ReadData(sourceData, int64(len(sourceData)), 0, 10)
	if err != nil {
		t.Fatalf("ReadData(0, 10): %v", err)
	}
	// ES offset 0 maps to file offset 4
	for i := 0; i < 10; i++ {
		if data[i] != sourceData[4+i] {
			t.Errorf("byte %d: got %d, want %d", i, data[i], sourceData[4+i])
		}
	}

	// Read spanning two entries (at boundary 184)
	data, err = sm.ReadData(sourceData, int64(len(sourceData)), 180, 10)
	if err != nil {
		t.Fatalf("ReadData(180, 10): %v", err)
	}
	// ES 180-183 is in entry 0 (file offset 4+180=184)
	// ES 184-189 is in entry 1 (file offset 196+0=196)
	for i := 0; i < 4; i++ {
		if data[i] != sourceData[184+i] {
			t.Errorf("span byte %d: got %d, want %d (from entry 0)", i, data[i], sourceData[184+i])
		}
	}
	for i := 4; i < 10; i++ {
		if data[i] != sourceData[196+i-4] {
			t.Errorf("span byte %d: got %d, want %d (from entry 1)", i, data[i], sourceData[196+i-4])
		}
	}

	// Read from middle of stream
	esOff := int64(2500 * 184)
	data, err = sm.ReadData(sourceData, int64(len(sourceData)), esOff, 5)
	if err != nil {
		t.Fatalf("ReadData(%d, 5): %v", esOff, err)
	}
	expectedFileOff := 4 + 2500*192
	for i := 0; i < 5; i++ {
		if data[i] != sourceData[expectedFileOff+i] {
			t.Errorf("mid byte %d: got %d, want %d", i, data[i], sourceData[expectedFileOff+i])
		}
	}
}

func TestEncodeDecodeRoundTrip_MixedEntries(t *testing.T) {
	// Mix of default and non-default entries
	ranges := []source.PESPayloadRange{
		{FileOffset: 100, Size: 184, ESOffset: 0},
		{FileOffset: 292, Size: 184, ESOffset: 184},   // default (gap=8)
		{FileOffset: 484, Size: 184, ESOffset: 368},   // default
		{FileOffset: 676, Size: 184, ESOffset: 552},   // default
		{FileOffset: 900, Size: 200, ESOffset: 736},   // non-default (gap=32, size=200)
		{FileOffset: 1108, Size: 184, ESOffset: 936},  // default (gap=8)
		{FileOffset: 1300, Size: 184, ESOffset: 1120}, // default
		{FileOffset: 1500, Size: 150, ESOffset: 1304}, // non-default (gap=8, size=150)
		{FileOffset: 1658, Size: 184, ESOffset: 1454}, // default (gap=8)
		{FileOffset: 1850, Size: 184, ESOffset: 1638}, // default
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	if defGap != 8 || defSize != 184 {
		t.Fatalf("findDefaults = (%d, %d), want (8, 184)", defGap, defSize)
	}

	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)
	t.Logf("Compressed %d mixed entries: %d bytes", len(ranges), len(compressed))

	sm, err := buildStreamRangeMap(compressed, len(ranges), defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	expectedTotal := int64(0)
	for _, r := range ranges {
		expectedTotal += int64(r.Size)
	}
	if sm.TotalESSize() != expectedTotal {
		t.Errorf("TotalESSize = %d, want %d", sm.TotalESSize(), expectedTotal)
	}

	// Verify we can read from each entry
	sourceData := make([]byte, 2100)
	for i := range sourceData {
		sourceData[i] = byte(i % 256)
	}

	esOff := int64(0)
	for i, r := range ranges {
		data, err := sm.ReadData(sourceData, int64(len(sourceData)), esOff, 1)
		if err != nil {
			t.Fatalf("ReadData(esOff=%d) for entry %d: %v", esOff, i, err)
		}
		if data[0] != sourceData[r.FileOffset] {
			t.Errorf("entry %d: got byte %d, want %d (fileOffset=%d)", i, data[0], sourceData[r.FileOffset], r.FileOffset)
		}
		esOff += int64(r.Size)
	}
}

func TestEncodeDecodeRoundTrip_SingleEntry(t *testing.T) {
	ranges := []source.PESPayloadRange{
		{FileOffset: 42, Size: 100, ESOffset: 0},
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)

	sm, err := buildStreamRangeMap(compressed, 1, defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	if sm.TotalESSize() != 100 {
		t.Errorf("TotalESSize = %d, want 100", sm.TotalESSize())
	}

	sourceData := make([]byte, 200)
	for i := range sourceData {
		sourceData[i] = byte(i)
	}

	data, err := sm.ReadData(sourceData, int64(len(sourceData)), 0, 10)
	if err != nil {
		t.Fatalf("ReadData: %v", err)
	}
	for i := 0; i < 10; i++ {
		if data[i] != sourceData[42+i] {
			t.Errorf("byte %d: got %d, want %d", i, data[i], sourceData[42+i])
		}
	}
}

func TestEncodeDecodeRoundTrip_AllExplicit(t *testing.T) {
	// Every entry has different gap and size — no RLE possible
	ranges := []source.PESPayloadRange{
		{FileOffset: 0, Size: 100, ESOffset: 0},
		{FileOffset: 200, Size: 150, ESOffset: 100},
		{FileOffset: 500, Size: 80, ESOffset: 250},
		{FileOffset: 700, Size: 120, ESOffset: 330},
		{FileOffset: 1000, Size: 90, ESOffset: 450},
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)
	t.Logf("Compressed %d all-explicit entries: %d bytes (defGap=%d, defSize=%d)",
		len(ranges), len(compressed), defGap, defSize)

	sm, err := buildStreamRangeMap(compressed, len(ranges), defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	sourceData := make([]byte, 1200)
	for i := range sourceData {
		sourceData[i] = byte(i % 256)
	}

	// Verify each entry
	esOff := int64(0)
	for i, r := range ranges {
		data, err := sm.ReadData(sourceData, int64(len(sourceData)), esOff, 1)
		if err != nil {
			t.Fatalf("ReadData(esOff=%d) for entry %d: %v", esOff, i, err)
		}
		if data[0] != sourceData[r.FileOffset] {
			t.Errorf("entry %d: got %d, want %d", i, data[0], sourceData[r.FileOffset])
		}
		esOff += int64(r.Size)
	}
}

func TestEncodeRangeMapSection_RoundTrip(t *testing.T) {
	// Create range map data with video and audio streams
	rmData := []RangeMapData{
		{
			FileIndex: 0,
			VideoRanges: source.NewRangeList(func() []source.PESPayloadRange {
				ranges := make([]source.PESPayloadRange, 100)
				for i := range 100 {
					ranges[i] = source.PESPayloadRange{
						FileOffset: int64(4 + i*192),
						Size:       184,
						ESOffset:   int64(i * 184),
					}
				}
				return ranges
			}()),
			AudioStreams: []AudioRangeData{
				{
					SubStreamID: 0x80,
					Ranges: source.NewRangeList(func() []source.PESPayloadRange {
						ranges := make([]source.PESPayloadRange, 50)
						for i := range 50 {
							ranges[i] = source.PESPayloadRange{
								FileOffset: int64(10000 + i*192),
								Size:       184,
								ESOffset:   int64(i * 184),
							}
						}
						return ranges
					}()),
				},
			},
		},
	}

	// Encode
	buf, err := encodeRangeMapSection(rmData)
	if err != nil {
		t.Fatalf("encodeRangeMapSection: %v", err)
	}
	t.Logf("Encoded range map section: %d bytes (100 video + 50 audio entries)", len(buf))

	// Decode
	sources, err := readRangeMapSection(buf)
	if err != nil {
		t.Fatalf("readRangeMapSection: %v", err)
	}

	if len(sources) != 1 {
		t.Fatalf("source count = %d, want 1", len(sources))
	}

	src := sources[0]
	if src.FileIndex != 0 {
		t.Errorf("FileIndex = %d, want 0", src.FileIndex)
	}
	if src.VideoMap == nil {
		t.Fatal("VideoMap is nil")
	}
	if src.VideoMap.TotalESSize() != 100*184 {
		t.Errorf("video TotalESSize = %d, want %d", src.VideoMap.TotalESSize(), 100*184)
	}

	audioMap, ok := src.AudioMaps[0x80]
	if !ok {
		t.Fatal("audio sub-stream 0x80 not found")
	}
	if audioMap.TotalESSize() != 50*184 {
		t.Errorf("audio TotalESSize = %d, want %d", audioMap.TotalESSize(), 50*184)
	}
}

func TestCoarseIndex_LargeRLERun(t *testing.T) {
	// Create entries that span multiple coarse blocks within a single RLE run
	const count = 5000 // > 4 * rangeMapCoarseStep
	ranges := make([]source.PESPayloadRange, count)
	for i := range count {
		ranges[i] = source.PESPayloadRange{
			FileOffset: int64(4 + i*192),
			Size:       184,
			ESOffset:   int64(i * 184),
		}
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)

	sm, err := buildStreamRangeMap(compressed, count, defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	// Verify coarse index has expected number of entries
	expectedCoarse := (count + rangeMapCoarseStep - 1) / rangeMapCoarseStep
	if len(sm.coarse) != expectedCoarse {
		t.Errorf("coarse index size = %d, want %d", len(sm.coarse), expectedCoarse)
	}

	// Verify coarse entries have correct ES offsets
	for i, ce := range sm.coarse {
		expectedES := int64(ce.entryIndex * 184)
		if ce.esOffset != expectedES {
			t.Errorf("coarse[%d] esOffset = %d, want %d (entryIndex=%d)", i, ce.esOffset, expectedES, ce.entryIndex)
		}
		expectedFileOff := int64(4 + ce.entryIndex*192)
		if ce.fileOffset != expectedFileOff {
			t.Errorf("coarse[%d] fileOffset = %d, want %d", i, ce.fileOffset, expectedFileOff)
		}
	}

	// Read from deep within the stream using RLE fast path
	sourceData := make([]byte, 4+count*192)
	for i := range sourceData {
		sourceData[i] = byte(i % 256)
	}

	// Read from entry 4500 (well past coarse boundaries)
	esOff := int64(4500 * 184)
	data, err := sm.ReadData(sourceData, int64(len(sourceData)), esOff, 5)
	if err != nil {
		t.Fatalf("ReadData(%d, 5): %v", esOff, err)
	}
	expectedFile := 4 + 4500*192
	for i := 0; i < 5; i++ {
		if data[i] != sourceData[expectedFile+i] {
			t.Errorf("byte %d: got %d, want %d", i, data[i], sourceData[expectedFile+i])
		}
	}
}

// TestCoarseIndex_MatchesDecoding compares the coarse index, which is built by
// skipping through RLE runs, with decoding the same stream entry by entry.
func TestCoarseIndex_MatchesDecoding(t *testing.T) {
	const gap, size = 8, 184
	step := rangeMapCoarseStep
	// Run lengths of entries with the default gap and size, each run followed
	// by one explicit entry, so runs start, end and cross at slot boundaries.
	for _, runs := range [][]int{
		{1},
		{0, 0, 0},
		{step - 3, step, 5},
		{step - 2, step, 5},
		{step - 1, step - 1, step - 1},
		{step, step + 1, 3 * step, 1, 0, 2, 5*step + 7},
		{3, 10 * step},
	} {
		var ranges []source.PESPayloadRange
		fileOff, esOff := int64(4), int64(0)
		add := func(gap int64, size int) {
			fileOff += gap
			ranges = append(ranges, source.PESPayloadRange{FileOffset: fileOff, Size: size, ESOffset: esOff})
			fileOff += int64(size)
			esOff += int64(size)
		}
		add(0, 100)
		for _, n := range runs {
			for range n {
				add(gap, size)
			}
			add(gap+200, 50)
		}
		compressed := encodeCompressedRanges(source.NewRangeList(ranges), gap, size, nil)
		sm, err := buildStreamRangeMap(compressed, len(ranges), gap, size)
		if err != nil {
			t.Fatalf("runs %v: %v", runs, err)
		}
		if sm.totalSize != esOff {
			t.Errorf("runs %v: total size %d, want %d", runs, sm.totalSize, esOff)
		}
		if want := (len(ranges) + step - 1) / step; len(sm.coarse) != want {
			t.Fatalf("runs %v: %d coarse entries, want %d", runs, len(sm.coarse), want)
		}

		first := sm.coarse[0]
		c := rangeMapCursor{esOff: first.esOffset, fileOff: first.fileOffset, size: first.entrySize, pos: first.byteOff}
		for i := range ranges {
			if i > 0 {
				if err := sm.advanceCursor(&c); err != nil {
					t.Fatalf("runs %v: entry %d: %v", runs, i, err)
				}
			}
			if i%step != 0 {
				continue
			}
			want := rangeMapCoarseEntry{
				esOffset: c.esOff, fileOffset: c.fileOff, entryIndex: i,
				entrySize: c.size, byteOff: c.pos, rleRemaining: c.rleRem,
			}
			if got := sm.coarse[i/step]; got != want {
				t.Errorf("runs %v: coarse entry %d = %+v, want %+v", runs, i/step, got, want)
			}
		}
	}
}

func TestReadData_SpanningManyEntries(t *testing.T) {
	// Read a large region spanning many entries
	const count = 100
	ranges := make([]source.PESPayloadRange, count)
	for i := range count {
		ranges[i] = source.PESPayloadRange{
			FileOffset: int64(4 + i*192),
			Size:       184,
			ESOffset:   int64(i * 184),
		}
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)

	sm, err := buildStreamRangeMap(compressed, count, defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	sourceData := make([]byte, 4+count*192)
	for i := range sourceData {
		sourceData[i] = byte(i % 256)
	}

	// Read 10 entries worth of data starting from entry 5
	esOff := int64(5 * 184)
	readSize := 10 * 184
	data, err := sm.ReadData(sourceData, int64(len(sourceData)), esOff, readSize)
	if err != nil {
		t.Fatalf("ReadData(%d, %d): %v", esOff, readSize, err)
	}

	if len(data) != readSize {
		t.Fatalf("read %d bytes, want %d", len(data), readSize)
	}

	// Verify each entry's data
	for entry := 0; entry < 10; entry++ {
		fileOff := 4 + (5+entry)*192
		for b := 0; b < 184; b++ {
			idx := entry*184 + b
			if data[idx] != sourceData[fileOff+b] {
				t.Errorf("entry %d byte %d: got %d, want %d (fileOff=%d)", entry, b, data[idx], sourceData[fileOff+b], fileOff)
				break
			}
		}
	}
}

func TestReadData_EmptyRangeMap(t *testing.T) {
	sm := &StreamRangeMap{entryCount: 0}
	_, err := sm.ReadData(nil, 0, 0, 10)
	if err == nil {
		t.Error("expected error for empty range map, got nil")
	}
}

func TestCompressedEncoding_ZeroDeltas(t *testing.T) {
	// Verify that the +1 shift works: explicit entry with zero delta
	// (default gap but non-default size) should not produce 0x00 byte
	ranges := []source.PESPayloadRange{
		{FileOffset: 0, Size: 100, ESOffset: 0},
		{FileOffset: 108, Size: 200, ESOffset: 100}, // gap=8 (default), size=200 (not default)
		{FileOffset: 316, Size: 100, ESOffset: 300}, // gap=8, size=100 (not default)
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, nil)

	// Verify no 0x00 bytes appear as token starters (after the first entry)
	// The first entry is two uvarints, then subsequent tokens should not start with 0x00
	// (since there are no default entries in this test)
	sm, err := buildStreamRangeMap(compressed, len(ranges), defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	if sm.TotalESSize() != 400 {
		t.Errorf("TotalESSize = %d, want 400", sm.TotalESSize())
	}
}

func TestEncodeCompressedRanges_OffsetFunc(t *testing.T) {
	// Simulate ISO-style offset conversion: parser-relative offsets need
	// a base offset added to get ISO-relative offsets.
	const baseOffset int64 = 50000
	offsetFunc := func(off int64) int64 { return off + baseOffset }

	ranges := []source.PESPayloadRange{
		{FileOffset: 4, Size: 184, ESOffset: 0},
		{FileOffset: 196, Size: 184, ESOffset: 184},
		{FileOffset: 388, Size: 184, ESOffset: 368},
		{FileOffset: 580, Size: 184, ESOffset: 552},
	}

	defGap, defSize := findDefaults(source.NewRangeList(ranges))

	// Encode with offset function
	compressed := encodeCompressedRanges(source.NewRangeList(ranges), defGap, defSize, offsetFunc)

	// Encode the same ranges but with manually-adjusted offsets and no offsetFunc
	adjustedRanges := make([]source.PESPayloadRange, len(ranges))
	for i, r := range ranges {
		adjustedRanges[i] = source.PESPayloadRange{
			FileOffset: r.FileOffset + baseOffset,
			Size:       r.Size,
			ESOffset:   r.ESOffset,
		}
	}
	compressedManual := encodeCompressedRanges(source.NewRangeList(adjustedRanges), defGap, defSize, nil)

	// Both should produce identical compressed output
	if len(compressed) != len(compressedManual) {
		t.Fatalf("compressed lengths differ: offsetFunc=%d, manual=%d", len(compressed), len(compressedManual))
	}
	for i := range compressed {
		if compressed[i] != compressedManual[i] {
			t.Errorf("byte %d differs: offsetFunc=0x%02X, manual=0x%02X", i, compressed[i], compressedManual[i])
			break
		}
	}

	// Verify round-trip: decode and check that stored offsets are ISO-relative
	sm, err := buildStreamRangeMap(compressed, len(ranges), defGap, defSize)
	if err != nil {
		t.Fatalf("buildStreamRangeMap: %v", err)
	}

	// TotalESSize should be unchanged (offset conversion doesn't affect ES sizes)
	expectedES := int64(4 * 184)
	if sm.TotalESSize() != expectedES {
		t.Errorf("TotalESSize = %d, want %d", sm.TotalESSize(), expectedES)
	}

	// Read from the decoded range map using ISO-relative source data
	isoData := make([]byte, int(baseOffset)+4+4*192)
	for i := range isoData {
		isoData[i] = byte(i % 256)
	}

	// ES offset 0 should map to ISO file offset baseOffset+4
	data, err := sm.ReadData(isoData, int64(len(isoData)), 0, 10)
	if err != nil {
		t.Fatalf("ReadData(0, 10): %v", err)
	}
	for i := 0; i < 10; i++ {
		want := isoData[baseOffset+4+int64(i)]
		if data[i] != want {
			t.Errorf("byte %d: got %d, want %d", i, data[i], want)
		}
	}
}

func TestEncodeRangeMapSection_OffsetFunc(t *testing.T) {
	// Test the full encodeRangeMapSection → readRangeMapSection round-trip
	// with a non-nil OffsetFunc to verify it's applied during encoding.
	const baseOffset int64 = 100000
	offsetFunc := func(off int64) int64 { return off + baseOffset }

	rmData := []RangeMapData{
		{
			FileIndex: 0,
			VideoRanges: source.NewRangeList([]source.PESPayloadRange{
				{FileOffset: 4, Size: 184, ESOffset: 0},
				{FileOffset: 196, Size: 184, ESOffset: 184},
				{FileOffset: 388, Size: 184, ESOffset: 368},
			}),
			AudioStreams: []AudioRangeData{
				{
					SubStreamID: 0x80,
					Ranges: source.NewRangeList([]source.PESPayloadRange{
						{FileOffset: 1000, Size: 184, ESOffset: 0},
						{FileOffset: 1192, Size: 184, ESOffset: 184},
					}),
				},
			},
			OffsetFunc: offsetFunc,
		},
	}

	buf, err := encodeRangeMapSection(rmData)
	if err != nil {
		t.Fatalf("encodeRangeMapSection: %v", err)
	}

	sources, err := readRangeMapSection(buf)
	if err != nil {
		t.Fatalf("readRangeMapSection: %v", err)
	}

	if len(sources) != 1 {
		t.Fatalf("source count = %d, want 1", len(sources))
	}

	// Verify video stream reads from ISO-relative offsets
	src := sources[0]
	isoData := make([]byte, int(baseOffset)+2000)
	for i := range isoData {
		isoData[i] = byte(i % 256)
	}

	data, err := src.VideoMap.ReadData(isoData, int64(len(isoData)), 0, 5)
	if err != nil {
		t.Fatalf("video ReadData: %v", err)
	}
	for i := 0; i < 5; i++ {
		want := isoData[baseOffset+4+int64(i)]
		if data[i] != want {
			t.Errorf("video byte %d: got %d, want %d", i, data[i], want)
		}
	}

	// Verify audio stream reads from ISO-relative offsets
	audioMap, ok := src.AudioMaps[0x80]
	if !ok {
		t.Fatal("audio sub-stream 0x80 not found")
	}
	data, err = audioMap.ReadData(isoData, int64(len(isoData)), 0, 5)
	if err != nil {
		t.Fatalf("audio ReadData: %v", err)
	}
	for i := 0; i < 5; i++ {
		want := isoData[baseOffset+1000+int64(i)]
		if data[i] != want {
			t.Errorf("audio byte %d: got %d, want %d", i, data[i], want)
		}
	}
}
