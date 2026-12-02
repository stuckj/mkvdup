package matcher

import (
	"slices"
	"testing"

	"github.com/stuckj/mkvdup/internal/source"
)

// segmentingESReader is a matching stream over files whose ES sizes are
// sizes, with the same layout for every track.
type segmentingESReader struct {
	mockESReader
	sizes []int64
}

func (r *segmentingESReader) Segments(_ bool, _ byte, esOffset, size int64) []source.FileSegment {
	var segs []source.FileSegment
	var start int64
	for part, n := range r.sizes {
		end := start + n
		if esOffset < end && size > 0 {
			take := min(size, end-esOffset)
			segs = append(segs, source.FileSegment{Part: part, ESOffset: esOffset - start, Size: take})
			esOffset += take
			size -= take
		}
		start = end
	}
	return segs
}

func TestSplitRegionsByFile(t *testing.T) {
	stream := &segmentingESReader{sizes: []int64{100, 1, 100}}
	idx := &source.Index{
		ESReaders:     []source.ESReader{stream},
		FileESReaders: make([]source.ESReader, 3),
	}
	tests := []struct {
		name   string
		region matchedRegion
		want   []matchedRegion
	}{
		{
			name:   "within one file",
			region: matchedRegion{mkvStart: 10, mkvEnd: 20, srcOffset: 150, isVideo: true},
			want:   []matchedRegion{{mkvStart: 10, mkvEnd: 20, fileIndex: 2, srcOffset: 49, isVideo: true}},
		},
		{
			name:   "across every file",
			region: matchedRegion{mkvStart: 1000, mkvEnd: 1150, srcOffset: 50, audioSubStreamID: 0x80},
			want: []matchedRegion{
				{mkvStart: 1000, mkvEnd: 1050, fileIndex: 0, srcOffset: 50, audioSubStreamID: 0x80},
				{mkvStart: 1050, mkvEnd: 1051, fileIndex: 1, srcOffset: 0, audioSubStreamID: 0x80},
				{mkvStart: 1051, mkvEnd: 1150, fileIndex: 2, srcOffset: 0, audioSubStreamID: 0x80},
			},
		},
		{
			// Boundaries at 49 bytes (odd: the straddling pair goes to delta,
			// emptying file 1's piece) and 50 bytes (even: split as is).
			name:   "LPCM keeps pairs whole",
			region: matchedRegion{mkvStart: 0, mkvEnd: 100, srcOffset: 51, audioSubStreamID: 0xA0, isLPCM: true},
			want: []matchedRegion{
				{mkvStart: 0, mkvEnd: 48, fileIndex: 0, srcOffset: 51, audioSubStreamID: 0xA0, isLPCM: true},
				{mkvStart: 50, mkvEnd: 100, fileIndex: 2, srcOffset: 0, audioSubStreamID: 0xA0, isLPCM: true},
			},
		},
		{
			// The first boundary is at an even distance and needs no trim; the
			// pair at the second straddles files 1 and 2.
			name:   "LPCM pair straddling a one-byte file",
			region: matchedRegion{mkvStart: 0, mkvEnd: 20, srcOffset: 90, isLPCM: true},
			want: []matchedRegion{
				{mkvStart: 0, mkvEnd: 10, fileIndex: 0, srcOffset: 90, isLPCM: true},
				{mkvStart: 12, mkvEnd: 20, fileIndex: 2, srcOffset: 1, isLPCM: true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestMatcherWithRegions(2000, nil, []matchedRegion{tt.region})
			m.sourceIndex = idx
			m.splitRegionsByFile()
			if !slices.Equal(m.matchedRegions, tt.want) {
				t.Errorf("got  %+v\nwant %+v", m.matchedRegions, tt.want)
			}
		})
	}
}

// Regions in an index whose streams line up with files are left alone.
func TestSplitRegionsByFile_PlainIndex(t *testing.T) {
	regions := []matchedRegion{{mkvStart: 0, mkvEnd: 500, fileIndex: 0, srcOffset: 50, isVideo: true}}
	m := newTestMatcherWithRegions(500, nil, slices.Clone(regions))
	m.sourceIndex = &source.Index{ESReaders: []source.ESReader{&segmentingESReader{sizes: []int64{100, 100}}}}
	m.splitRegionsByFile()
	if !slices.Equal(m.matchedRegions, regions) {
		t.Errorf("got %+v, want %+v", m.matchedRegions, regions)
	}
}

// Split regions must still produce entries that cover the MKV exactly.
func TestSplitRegionsByFile_BuildEntriesCoverage(t *testing.T) {
	data := make([]byte, 120)
	m := newTestMatcherWithRegions(int64(len(data)), data, []matchedRegion{
		{mkvStart: 10, mkvEnd: 110, srcOffset: 51, audioSubStreamID: 0xA0, isLPCM: true},
	})
	m.sourceIndex = &source.Index{
		ESReaders:     []source.ESReader{&segmentingESReader{sizes: []int64{100, 1, 100}}},
		FileESReaders: make([]source.ESReader, 3),
	}
	m.splitRegionsByFile()
	entries, delta, err := m.buildEntries()
	if err != nil {
		t.Fatal(err)
	}
	defer delta.Close()
	pos := int64(0)
	for _, e := range entries {
		if e.MkvOffset != pos || e.Length <= 0 {
			t.Fatalf("entry %+v does not continue at %d", e, pos)
		}
		pos += e.Length
	}
	if pos != int64(len(data)) {
		t.Errorf("entries cover %d bytes, want %d", pos, len(data))
	}
	if delta.Size() != 10+2+10 {
		t.Errorf("delta = %d bytes, want 22", delta.Size())
	}
}
