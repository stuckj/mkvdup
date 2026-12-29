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
	iters  map[byte]*RangeIter // per combined stream: up to where it is split
	decide map[byte]bool       // streams that may be combined, not yet known

	truehd map[byte]*truehdSplitter
	dts    map[byte]*dtsCoreSplitter

	filterVideo bool // MPEG-2: videoRanges replaces the parser's
	videoIter   RangeIter
	videoRanges rangeRuns
	videoES     int64
}

func newScanSplitter(p *MPEGTSParser) *scanSplitter {
	s := &scanSplitter{
		p:      p,
		iters:  make(map[byte]*RangeIter),
		decide: make(map[byte]bool),
		truehd: make(map[byte]*truehdSplitter),
		dts:    make(map[byte]*dtsCoreSplitter),
		// Only MPEG-2 needs user_data filtering
		filterVideo: p.videoCodec == CodecMPEG2Video,
	}
	if s.filterVideo {
		s.videoIter = p.videoRanges.list().Iter()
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
		feedRanges(&s.videoIter, s.filterUserData)
	}
	for id := range s.decide {
		all := s.p.audioBySubStream[id]
		if !final && all.esSize() < splitDetectSize {
			continue
		}
		delete(s.decide, id)
		ranges := all.prefix(splitDetectSize)
		if s.p.subStreamCodec[id] == CodecTrueHDAudio {
			if s.p.detectCombinedTrueHDAC3(ranges) {
				s.truehd[id] = &truehdSplitter{p: s.p}
			}
		} else if s.p.detectCombinedDTSHDCore(ranges) {
			if d := s.p.newDTSCoreSplitter(ranges); d != nil {
				s.dts[id] = d
			}
		}
		it := all.list().Iter()
		s.iters[id] = &it
	}
	for id, t := range s.truehd {
		feedRanges(s.iters[id], t.feed)
	}
	for id, d := range s.dts {
		feedRanges(s.iters[id], d.feed)
	}
}

// feedRanges passes the rest of it's ranges to feed, a batch at a time.
func feedRanges(it *RangeIter, feed func([]PESPayloadRange)) {
	var batch [512]PESPayloadRange
	for {
		n := 0
		for n < len(batch) {
			r, ok := it.Next()
			if !ok {
				break
			}
			batch[n] = r
			n++
		}
		if n == 0 {
			return
		}
		feed(batch[:n])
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
					s.videoRanges.append(PESPayloadRange{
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
			s.videoRanges.append(PESPayloadRange{
				FileOffset: rawRange.FileOffset + int64(rangeStart),
				Size:       len(data) - rangeStart,
				ESOffset:   s.videoES,
			})
			s.videoES += int64(len(data) - rangeStart)
		}
	}
}
