package source

import (
	"fmt"
	"sort"
)

// vobSet presents the VOB files of a VIDEO_TS folder as one continuous
// elementary stream per track, so matching sees the same streams an ISO of the
// disc yields and is not cut at VOB file boundaries.
//
// Each VOB is parsed on its own: VOB files split on 2048-byte pack boundaries,
// and both user_data filtering and audio header stripping work per PES
// payload, so the concatenated per-file streams equal the whole-disc stream.
//
// Matching uses the set's offsets (FileIndex 0 in the index's ESReaders).
// Segments maps a matched region back onto the individual files, whose own
// parsers then handle raw-offset conversion and range maps.
type vobSet struct {
	parts      []*MPEGPSParser
	video      []int64          // video[i] = set ES offset where parts[i] begins; last = total
	audio      map[byte][]int64 // same, per audio sub-stream
	audioOrder []byte
	lpcm       map[byte]bool
}

// FileSegment is the part of a set-level ES region that lies in one file.
type FileSegment struct {
	Part     int   // Index of the file within the set
	ESOffset int64 // Offset within that file's own ES
	Size     int64
}

// ESSegmenter is implemented by matching streams that span several source
// files. Segments splits an ES region of the stream at file boundaries.
type ESSegmenter interface {
	Segments(isVideo bool, subStreamID byte, esOffset, size int64) []FileSegment
}

func newVOBSet(parts []*MPEGPSParser) *vobSet {
	s := &vobSet{
		parts: parts,
		audio: make(map[byte][]int64),
		lpcm:  make(map[byte]bool),
	}
	for _, p := range parts {
		for _, id := range p.AudioSubStreams() {
			if _, ok := s.audio[id]; !ok {
				s.audio[id] = nil
				s.audioOrder = append(s.audioOrder, id)
			}
			if p.IsLPCMSubStream(id) {
				s.lpcm[id] = true
			}
		}
	}
	s.video = cumulativeStarts(parts, func(p *MPEGPSParser) int64 { return p.TotalESSize(true) })
	for _, id := range s.audioOrder {
		s.audio[id] = cumulativeStarts(parts, func(p *MPEGPSParser) int64 { return p.AudioSubStreamESSize(id) })
	}
	return s
}

func cumulativeStarts(parts []*MPEGPSParser, size func(*MPEGPSParser) int64) []int64 {
	starts := make([]int64, len(parts)+1)
	for i, p := range parts {
		starts[i+1] = starts[i] + size(p)
	}
	return starts
}

func (s *vobSet) starts(isVideo bool, subStreamID byte) []int64 {
	if isVideo {
		return s.video
	}
	return s.audio[subStreamID]
}

func (s *vobSet) ranges(part int, isVideo bool, subStreamID byte) []PESPayloadRange {
	if isVideo {
		return s.parts[part].FilteredVideoRanges()
	}
	return s.parts[part].FilteredAudioRanges(subStreamID)
}

// locate returns the part holding set ES offset off, or -1.
func locate(starts []int64, off int64) int {
	if len(starts) < 2 || off < 0 || off >= starts[len(starts)-1] {
		return -1
	}
	// First part whose end is beyond off; skips parts with an empty stream.
	return sort.Search(len(starts)-1, func(i int) bool { return starts[i+1] > off })
}

// Segments splits the set ES region [esOffset, esOffset+size) at file boundaries.
func (s *vobSet) Segments(isVideo bool, subStreamID byte, esOffset, size int64) []FileSegment {
	starts := s.starts(isVideo, subStreamID)
	var segs []FileSegment
	for size > 0 {
		part := locate(starts, esOffset)
		if part < 0 {
			break
		}
		n := min(size, starts[part+1]-esOffset)
		segs = append(segs, FileSegment{Part: part, ESOffset: esOffset - starts[part], Size: n})
		esOffset += n
		size -= n
	}
	return segs
}

// readRaw reads ES bytes as stored on disc, without the LPCM byte swap.
func (s *vobSet) readRaw(isVideo bool, subStreamID byte, esOffset int64, size int) ([]byte, error) {
	segs := s.Segments(isVideo, subStreamID, esOffset, int64(size))
	var total int64
	for _, seg := range segs {
		total += seg.Size
	}
	if total < int64(size) {
		return nil, fmt.Errorf("ES region [%d, %d) beyond end of VOB set", esOffset, esOffset+int64(size))
	}
	read := func(seg FileSegment) ([]byte, error) {
		p := s.parts[seg.Part]
		return readFromRanges(p.data, nil, p.size, s.ranges(seg.Part, isVideo, subStreamID), seg.ESOffset, int(seg.Size))
	}
	if len(segs) == 1 {
		return read(segs[0])
	}
	out := make([]byte, 0, size)
	for _, seg := range segs {
		b, err := read(seg)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// ReadESData reads video ES data at a set offset.
func (s *vobSet) ReadESData(esOffset int64, size int, isVideo bool) ([]byte, error) {
	if !isVideo {
		return nil, fmt.Errorf("audio uses per-sub-stream methods, use ReadAudioSubStreamData")
	}
	return s.readRaw(true, 0, esOffset, size)
}

// ReadAudioSubStreamData reads audio ES data at a set offset. 16-bit LPCM is
// byte-swapped in pairs aligned to the start of the set's stream, as
// MPEGPSParser does for a single file.
func (s *vobSet) ReadAudioSubStreamData(subStreamID byte, esOffset int64, size int) ([]byte, error) {
	if _, ok := s.audio[subStreamID]; !ok {
		return nil, fmt.Errorf("audio sub-stream 0x%02X not found", subStreamID)
	}
	if !s.lpcm[subStreamID] {
		return s.readRaw(false, subStreamID, esOffset, size)
	}
	alignedOffset := esOffset &^ 1
	trimFront := int(esOffset - alignedOffset)
	alignedSize := size + trimFront
	if alignedSize%2 == 1 && alignedOffset+int64(alignedSize) < s.AudioSubStreamESSize(subStreamID) {
		alignedSize++
	}
	data, err := s.readRaw(false, subStreamID, alignedOffset, alignedSize)
	if err != nil {
		return nil, err
	}
	result := make([]byte, len(data))
	copy(result, data)
	TransformLPCM16BE(result)
	return result[trimFront : trimFront+size], nil
}

// Hints returned by the hinted readers pack the part index above the part's
// own range hint.
const vobHintShift = 32

func (s *vobSet) readByteWithHint(isVideo bool, subStreamID byte, esOffset int64, hint int) (byte, int, bool) {
	starts := s.starts(isVideo, subStreamID)
	part, inner := -1, -1
	if hint >= 0 {
		if p := hint >> vobHintShift; p < len(s.parts) && esOffset >= starts[p] && esOffset < starts[p+1] {
			part, inner = p, hint&(1<<vobHintShift-1)
		}
	}
	if part < 0 {
		if part = locate(starts, esOffset); part < 0 {
			return 0, -1, false
		}
	}
	p := s.parts[part]
	b, r, ok := readByteWithHint(p.data, nil, p.size, s.ranges(part, isVideo, subStreamID), esOffset-starts[part], inner)
	if !ok {
		return 0, -1, false
	}
	return b, part<<vobHintShift | r, true
}

// ReadESByteWithHint reads one video ES byte; see Index.ReadESByteWithHint.
func (s *vobSet) ReadESByteWithHint(esOffset int64, isVideo bool, rangeHint int) (byte, int, bool) {
	if !isVideo {
		return 0, -1, false
	}
	return s.readByteWithHint(true, 0, esOffset, rangeHint)
}

// ReadAudioByteWithHint reads one audio ES byte, byte-swapping 16-bit LPCM.
func (s *vobSet) ReadAudioByteWithHint(subStreamID byte, esOffset int64, rangeHint int) (byte, int, bool) {
	if s.lpcm[subStreamID] {
		esOffset ^= 1
	}
	return s.readByteWithHint(false, subStreamID, esOffset, rangeHint)
}

// ESOffsetToFileOffset converts a set video or audio ES offset to an offset
// in the file that holds it.
func (s *vobSet) ESOffsetToFileOffset(esOffset int64, isVideo bool) (int64, int) {
	part := locate(s.video, esOffset)
	if !isVideo || part < 0 {
		return -1, 0
	}
	return s.parts[part].ESOffsetToFileOffset(esOffset-s.video[part], true)
}

// TotalESSize returns the set's video ES size (0 for audio).
func (s *vobSet) TotalESSize(isVideo bool) int64 {
	if !isVideo {
		return 0
	}
	return s.video[len(s.video)-1]
}

// AudioSubStreams returns the audio sub-stream IDs in order of first appearance.
func (s *vobSet) AudioSubStreams() []byte { return s.audioOrder }

// AudioSubStreamESSize returns a sub-stream's ES size across the set.
func (s *vobSet) AudioSubStreamESSize(subStreamID byte) int64 {
	starts, ok := s.audio[subStreamID]
	if !ok {
		return 0
	}
	return starts[len(starts)-1]
}

// IsLPCMSubStream reports whether a sub-stream is 16-bit LPCM.
func (s *vobSet) IsLPCMSubStream(subStreamID byte) bool { return s.lpcm[subStreamID] }

// vobPartView indexes one file of a vobSet: ranges and raw data come from the
// file's own parser, while reads go through the set so that hash windows can
// run past the end of the file and LPCM is swapped with the set's alignment.
type vobPartView struct {
	*MPEGPSParser
	set  *vobSet
	part int
}

func (v vobPartView) esBase(isVideo bool, subStreamID byte) int64 {
	return v.set.starts(isVideo, subStreamID)[v.part]
}

func (v vobPartView) ReadESData(esOffset int64, size int, isVideo bool) ([]byte, error) {
	return v.set.ReadESData(v.esBase(true, 0)+esOffset, size, isVideo)
}

func (v vobPartView) ReadAudioSubStreamData(subStreamID byte, esOffset int64, size int) ([]byte, error) {
	return v.set.ReadAudioSubStreamData(subStreamID, v.esBase(false, subStreamID)+esOffset, size)
}

// esBaser is implemented by index providers whose ES offsets are relative to
// a position in a larger stream.
type esBaser interface {
	esBase(isVideo bool, subStreamID byte) int64
}

func esBaseOf(p esDataProvider, isVideo bool, subStreamID byte) int64 {
	if b, ok := p.(esBaser); ok {
		return b.esBase(isVideo, subStreamID)
	}
	return 0
}
