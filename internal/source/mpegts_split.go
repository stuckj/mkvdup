package source

import "bytes"

// scanChunkSize is how much of a clip is scanned before its streams are
// split and its bytes checksummed: small enough to still be in memory.
const scanChunkSize = 16 * 1024 * 1024

// splitDetectSize is how much of an audio stream is needed to tell whether it
// is a combined one, and to measure its DTS core frames.
const splitDetectSize = 32 * 1024

// scanSplitter does the work that needs the contents of the streams, not just
// their packet headers: it separates AC3 from TrueHD, extracts DTS cores and
// drops MPEG-2 user_data. It is fed after each chunk of the packet scan, so
// that the clip is still read only once.
type scanSplitter struct {
	p      *MPEGTSParser
	next   map[byte]int  // per combined stream: ranges already split
	decide map[byte]bool // streams that may be combined, not yet known

	truehd map[byte]*truehdSplitter
	dts    map[byte]*dtsCoreSplitter

	filterVideo bool // MPEG-2: videoRanges replaces the parser's
	nextVideo   int
	videoRanges []PESPayloadRange
	videoES     int64
}

func newScanSplitter(p *MPEGTSParser) *scanSplitter {
	s := &scanSplitter{
		p:      p,
		next:   make(map[byte]int),
		decide: make(map[byte]bool),
		truehd: make(map[byte]*truehdSplitter),
		dts:    make(map[byte]*dtsCoreSplitter),
		// Only MPEG-2 needs user_data filtering
		filterVideo: p.videoCodec == CodecMPEG2Video,
	}
	if s.filterVideo {
		s.videoRanges = make([]PESPayloadRange, 0, cap(p.videoRanges))
	}
	for _, id := range p.audioSubStreams {
		if c := p.subStreamCodec[id]; c == CodecTrueHDAudio || c == CodecDTSHDAudio {
			s.decide[id] = true
		}
	}
	return s
}

// feed processes the ranges scanned since the last call. final is set on the
// last call, when no more ranges will come.
func (s *scanSplitter) feed(final bool) {
	if s.filterVideo {
		s.filterUserData(s.p.videoRanges[s.nextVideo:])
		s.nextVideo = len(s.p.videoRanges)
	}
	for id := range s.decide {
		ranges := s.p.audioBySubStream[id]
		if !final && totalESSizeFromRanges(ranges) < splitDetectSize {
			continue
		}
		delete(s.decide, id)
		if s.p.subStreamCodec[id] == CodecTrueHDAudio {
			if s.p.detectCombinedTrueHDAC3(ranges) {
				s.truehd[id] = &truehdSplitter{p: s.p}
			}
		} else if s.p.detectCombinedDTSHDCore(ranges) {
			if d := s.p.newDTSCoreSplitter(ranges); d != nil {
				s.dts[id] = d
			}
		}
	}
	for id, t := range s.truehd {
		ranges := s.p.audioBySubStream[id]
		t.feed(ranges[s.next[id]:])
		s.next[id] = len(ranges)
	}
	for id, d := range s.dts {
		ranges := s.p.audioBySubStream[id]
		d.feed(ranges[s.next[id]:])
		s.next[id] = len(ranges)
	}
}

// filterUserData adds the next video ranges, without their user_data
// (00 00 01 B2) sections, to videoRanges. Same algorithm as
// MPEGPSParser.buildFilteredVideoRanges.
func (s *scanSplitter) filterUserData(ranges []PESPayloadRange) {
	for _, rawRange := range ranges {
		endOffset := rawRange.FileOffset + int64(rawRange.Size)
		if endOffset > s.p.size {
			continue
		}
		data := s.p.dataSlice(rawRange.FileOffset, endOffset)

		i := 2
		rangeStart := 0
		for i < len(data)-1 {
			idx := bytes.IndexByte(data[i:], 0x01)
			if idx < 0 {
				break
			}
			pos := i + idx

			if pos >= 2 && pos < len(data)-1 &&
				data[pos-1] == 0x00 && data[pos-2] == 0x00 && data[pos+1] == UserDataStartCode {
				startCodePos := pos - 2
				if startCodePos > rangeStart {
					s.videoRanges = append(s.videoRanges, PESPayloadRange{
						FileOffset: rawRange.FileOffset + int64(rangeStart),
						Size:       startCodePos - rangeStart,
						ESOffset:   s.videoES,
					})
					s.videoES += int64(startCodePos - rangeStart)
				}

				i = pos + 2
				for i < len(data)-1 {
					idx := bytes.IndexByte(data[i:], 0x01)
					if idx < 0 {
						i = len(data)
						break
					}
					nextPos := i + idx
					if nextPos >= 2 && data[nextPos-1] == 0x00 && data[nextPos-2] == 0x00 {
						i = nextPos - 2
						break
					}
					i = nextPos + 1
				}
				rangeStart = i
			} else {
				i = pos + 1
			}
		}

		if rangeStart < len(data) {
			s.videoRanges = append(s.videoRanges, PESPayloadRange{
				FileOffset: rawRange.FileOffset + int64(rangeStart),
				Size:       len(data) - rangeStart,
				ESOffset:   s.videoES,
			})
			s.videoES += int64(len(data) - rangeStart)
		}
	}
}
