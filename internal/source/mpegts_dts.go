package source

import "log"

// splitDTSHDCoreStreams detects DTS-HD audio streams that contain an embedded
// DTS core and extracts the core into a separate sub-stream. On Blu-ray,
// DTS-HD streams (PMT types 0x85/0x86) embed DTS core frames followed by
// extension data (ExSS: XBR, XLL, XXCh) in the same PID. Video extraction tools may
// extract either the full DTS-HD stream (A_DTS/LOSSLESS) or just the DTS core
// (A_DTS).
//
// Unlike TrueHD+AC3 where the original is replaced, here we keep the original
// combined sub-stream (for A_DTS/LOSSLESS matching) and add a new core-only
// sub-stream (for A_DTS matching). The cores were extracted during the scan
// (see scanSplitter).
func (p *MPEGTSParser) splitDTSHDCoreStreams(sp *scanSplitter) {
	for _, subID := range p.audioSubStreams {
		d := sp.dts[subID]
		if d == nil {
			continue
		}
		d.finish()
		if len(d.coreRanges) == 0 {
			continue
		}

		// Keep original combined sub-stream for A_DTS/LOSSLESS matching.
		// Add DTS core as a new sub-stream for A_DTS matching.
		newSubID := byte(len(p.audioSubStreams))
		p.audioBySubStream[newSubID] = mergeAdjacentRanges(d.coreRanges)
		p.subStreamCodec[newSubID] = CodecDTSAudio
		p.audioSubStreams = append(p.audioSubStreams, newSubID)
	}
}

// detectCombinedDTSHDCore checks if a DTS-HD audio stream contains both
// DTS core frames and DTS-HD extension (ExSS) frames by scanning the first
// few KB of ES data for both sync patterns.
func (p *MPEGTSParser) detectCombinedDTSHDCore(ranges []PESPayloadRange) bool {
	hasDTSCore := false
	hasDTSHDExSS := false
	bytesChecked := 0
	const maxCheck = 16 * 1024

	for _, r := range ranges {
		if bytesChecked >= maxCheck {
			break
		}
		endOffset := r.FileOffset + int64(r.Size)
		if endOffset > p.size {
			continue
		}
		data := p.dataSlice(r.FileOffset, endOffset)
		remaining := maxCheck - bytesChecked
		if remaining < len(data) {
			data = data[:remaining]
		}
		for i := 0; i < len(data)-3; i++ {
			// DTS core sync: 7F FE 80 01
			if data[i] == 0x7F && data[i+1] == 0xFE &&
				data[i+2] == 0x80 && data[i+3] == 0x01 {
				hasDTSCore = true
			}
			// DTS-HD ExSS sync: 64 58 20 25
			if data[i] == 0x64 && data[i+1] == 0x58 &&
				data[i+2] == 0x20 && data[i+3] == 0x25 {
				hasDTSHDExSS = true
			}
			if hasDTSCore && hasDTSHDExSS {
				return true
			}
		}
		bytesChecked += len(data)
	}
	return false
}

// detectActualDTSCoreSize reads the beginning of a DTS-HD stream's ES data
// to determine the actual core frame size. In DTS-HD MA/HRA streams, the FSIZE
// field in the DTS core header reports the full access unit size (core + extension),
// not just the core portion. This function finds the real core boundary by
// scanning for the ExSS sync word (64 58 20 25) or the next DTS core sync word.
//
// Returns the actual core frame size in bytes, or 0 if it cannot be determined.
func (p *MPEGTSParser) detectActualDTSCoreSize(ranges []PESPayloadRange) int {
	// Read up to 32KB of ES data — enough for several frames at any bitrate.
	const maxRead = splitDetectSize
	buf := make([]byte, 0, maxRead)
	for _, r := range ranges {
		if len(buf) >= maxRead {
			break
		}
		endOffset := r.FileOffset + int64(r.Size)
		if endOffset > p.size {
			continue
		}
		data := p.dataSlice(r.FileOffset, endOffset)
		remaining := maxRead - len(buf)
		if len(data) > remaining {
			data = data[:remaining]
		}
		buf = append(buf, data...)
	}

	// Find all DTS core sync positions to measure frame boundaries.
	var syncPositions []int
	for i := 0; i+6 < len(buf); i++ {
		if buf[i] == 0x7F && buf[i+1] == 0xFE &&
			buf[i+2] == 0x80 && buf[i+3] == 0x01 {
			if DTSCoreFrameSize(buf[i:i+7]) > 0 {
				syncPositions = append(syncPositions, i)
			}
		}
	}
	if len(syncPositions) == 0 {
		return 0
	}

	dtsSyncPos := syncPositions[0]

	// Find actual core boundary from the first frame by scanning for ExSS
	// sync or next DTS sync.
	coreSize := 0
	for i := dtsSyncPos + 7; i+3 < len(buf); i++ {
		// ExSS sync: 64 58 20 25
		if buf[i] == 0x64 && buf[i+1] == 0x58 &&
			buf[i+2] == 0x20 && buf[i+3] == 0x25 {
			coreSize = i - dtsSyncPos
			break
		}
		// Next DTS core sync: 7F FE 80 01 (validated)
		if buf[i] == 0x7F && buf[i+1] == 0xFE &&
			buf[i+2] == 0x80 && buf[i+3] == 0x01 {
			if i+6 < len(buf) && DTSCoreFrameSize(buf[i:i+7]) > 0 {
				coreSize = i - dtsSyncPos
				break
			}
		}
	}

	if coreSize == 0 {
		// Could not find boundary — fall back to FSIZE from header.
		return DTSCoreFrameSize(buf[dtsSyncPos : dtsSyncPos+7])
	}

	// Validate that the detected core size is consistent across additional
	// frames. DTS core on Blu-ray uses CBR, so the core portion of each
	// access unit should be the same size. The DTS-HD extension data can
	// vary in size (making total access units differ), so we validate the
	// core boundary directly: at syncPos + coreSize we expect either an
	// ExSS sync word (64 58 20 25) or the next DTS core sync word.
	// The first frame's boundary is already validated (it produced coreSize),
	// so if the buffer is too short to check any additional frames we still
	// trust the measurement.
	for _, sp := range syncPositions[1:] {
		boundary := sp + coreSize
		if boundary+3 >= len(buf) {
			break
		}
		// ExSS sync at expected boundary — core size is correct (4 bytes needed)
		if buf[boundary] == 0x64 && buf[boundary+1] == 0x58 &&
			buf[boundary+2] == 0x20 && buf[boundary+3] == 0x25 {
			continue
		}
		// Next DTS core sync at boundary — no extension in this frame,
		// but core size still matches. Validate the header to avoid false
		// positives from extension data containing the sync word pattern.
		// Requires 7 bytes for DTSCoreFrameSize validation.
		if boundary+6 < len(buf) &&
			buf[boundary] == 0x7F && buf[boundary+1] == 0xFE &&
			buf[boundary+2] == 0x80 && buf[boundary+3] == 0x01 &&
			DTSCoreFrameSize(buf[boundary:boundary+7]) > 0 {
			continue
		}
		// Neither marker at expected boundary — core size may be wrong.
		// If there aren't enough bytes for DTS header validation, don't
		// treat it as a mismatch — just stop checking.
		if boundary+6 >= len(buf) {
			break
		}
		log.Printf("mpegts: warning: DTS core boundary mismatch at offset %d (expected ExSS or DTS sync at +%d); skipping core extraction", sp, coreSize)
		return 0
	}

	return coreSize
}

// splitDTSHDCoreRanges extracts DTS core frame ranges from a combined DTS-HD
// stream. It walks through PES payload ranges, identifies DTS core frames by
// their sync word, and collects only the core bytes (excluding DTS-HD extension
// data).
//
// In DTS-HD streams, the FSIZE header field reports the full access unit size
// (core + extension), not the core-only size. We detect the actual core size
// by scanning for the ExSS boundary in detectActualDTSCoreSize.
func (p *MPEGTSParser) splitDTSHDCoreRanges(ranges []PESPayloadRange) []PESPayloadRange {
	s := p.newDTSCoreSplitter(ranges)
	if s == nil {
		return nil
	}
	s.feed(ranges)
	s.finish()
	return s.coreRanges
}

// dtsCoreSplitter is the state of splitDTSHDCoreRanges, which can be fed a
// stream's ranges a few at a time, in order.
type dtsCoreSplitter struct {
	p              *MPEGTSParser
	actualCoreSize int
	coreRanges     []PESPayloadRange
	coreES         int64 // cumulative ES offset for core output
	coreRemaining  int   // bytes remaining in current DTS core frame

	// Buffer for DTS core header detection across range boundaries.
	// We need bytes 0-6: 4-byte sync word + 3 bytes for frame size field.
	headerBuf           [7]byte
	headerBufLen        int
	headerPendingRanges []PESPayloadRange
}

// newDTSCoreSplitter returns a splitter for the stream that starts with
// ranges, or nil if its actual core frame size can't be determined.
func (p *MPEGTSParser) newDTSCoreSplitter(ranges []PESPayloadRange) *dtsCoreSplitter {
	size := p.detectActualDTSCoreSize(ranges)
	if size <= 0 {
		return nil
	}
	return &dtsCoreSplitter{p: p, actualCoreSize: size}
}

// feed extracts the cores in the next ranges of the stream.
func (s *dtsCoreSplitter) feed(ranges []PESPayloadRange) {
	for _, r := range ranges {
		endOffset := r.FileOffset + int64(r.Size)
		if endOffset > s.p.size {
			continue
		}
		data := s.p.dataSlice(r.FileOffset, endOffset)
		pos := 0

		// Handle header bytes buffered from previous range
		if s.headerBufLen > 0 && s.coreRemaining == 0 {
			need := 7 - s.headerBufLen
			if need > len(data) {
				// This range doesn't have enough bytes to complete the
				// 7-byte header. Buffer these bytes and continue accumulating
				// across subsequent ranges until we have a full 7-byte header.
				copy(s.headerBuf[s.headerBufLen:], data)
				s.headerBufLen += len(data)
				s.headerPendingRanges = append(s.headerPendingRanges, r)
				// Move to the next range; do not rescan these bytes individually.
				continue
			} else {
				copy(s.headerBuf[s.headerBufLen:], data[:need])
				if DTSCoreFrameSize(s.headerBuf[:7]) > 0 {
					// Valid DTS core frame spanning range boundary.
					// Add any intermediate pending ranges to core.
					for _, pr := range s.headerPendingRanges {
						s.coreRanges = append(s.coreRanges, PESPayloadRange{
							FileOffset: pr.FileOffset,
							Size:       pr.Size,
							ESOffset:   s.coreES,
						})
						s.coreES += int64(pr.Size)
					}
					s.headerPendingRanges = nil
					s.coreRanges = append(s.coreRanges, PESPayloadRange{
						FileOffset: r.FileOffset,
						Size:       need,
						ESOffset:   s.coreES,
					})
					s.coreES += int64(need)
					// Use detected core size, not FSIZE. Subtract the 7 header
					// bytes already consumed (from buffer + current range).
					s.coreRemaining = s.actualCoreSize - 7
					pos = need
					s.headerBufLen = 0
					goto scanLoop
				}
				// Not a valid DTS core header — discard buffered bytes (they're extension data).
				// Re-attribute the optimistic core range back (remove it).
				if len(s.coreRanges) > 0 {
					last := s.coreRanges[len(s.coreRanges)-1]
					s.coreRanges = s.coreRanges[:len(s.coreRanges)-1]
					s.coreES -= int64(last.Size)
				}
				s.headerPendingRanges = nil
				s.headerBufLen = 0
			}
		}

	scanLoop:
		for pos < len(data) {
			if s.coreRemaining > 0 {
				// Inside a DTS core frame — consume bytes
				consume := s.coreRemaining
				if consume > len(data)-pos {
					consume = len(data) - pos
				}
				s.coreRanges = append(s.coreRanges, PESPayloadRange{
					FileOffset: r.FileOffset + int64(pos),
					Size:       consume,
					ESOffset:   s.coreES,
				})
				s.coreES += int64(consume)
				s.coreRemaining -= consume
				pos += consume
				continue
			}

			// Look for DTS core sync word (need 7 bytes: 4-byte sync + 3 for frame size)
			if pos+6 < len(data) &&
				data[pos] == 0x7F && data[pos+1] == 0xFE &&
				data[pos+2] == 0x80 && data[pos+3] == 0x01 {
				if DTSCoreFrameSize(data[pos:pos+7]) > 0 {
					s.coreRemaining = s.actualCoreSize
					continue // will be consumed in s.coreRemaining branch
				}
			}

			// Not DTS core data (extension or other) — skip forward to next
			// potential DTS core sync word or end of range
			pos++
			for pos < len(data) {
				if pos+6 < len(data) &&
					data[pos] == 0x7F && data[pos+1] == 0xFE &&
					data[pos+2] == 0x80 && data[pos+3] == 0x01 {
					if DTSCoreFrameSize(data[pos:pos+7]) > 0 {
						break
					}
				}
				pos++
			}
		}

		// After processing, check if trailing bytes could be a partial DTS core header
		if s.coreRemaining == 0 && len(data) > 0 {
			// Look for 0x7F (start of DTS sync word) near end of range.
			// We need up to 7 bytes (4-byte sync + 3 bytes) for DTSCoreFrameSize(),
			// so search the last 6 bytes in case the sync word starts at len(data)-6
			// or len(data)-5 and continues into the next range.
			checkStart := len(data) - 6
			if checkStart < 0 {
				checkStart = 0
			}
			bufStart := -1
			for j := len(data) - 1; j >= checkStart; j-- {
				if data[j] == 0x7F {
					bufStart = j
					break
				}
			}
			if bufStart >= 0 {
				tailLen := len(data) - bufStart
				copy(s.headerBuf[:], data[bufStart:])
				s.headerBufLen = tailLen
				// Add trimmed bytes to core optimistically
				s.coreRanges = append(s.coreRanges, PESPayloadRange{
					FileOffset: r.FileOffset + int64(bufStart),
					Size:       tailLen,
					ESOffset:   s.coreES,
				})
				s.coreES += int64(tailLen)
			}
		}
	}
}

// finish drops bytes still buffered at the end of the stream.
func (s *dtsCoreSplitter) finish() {
	// If we ended with buffered bytes, they weren't a valid DTS core header — remove
	if s.headerBufLen > 0 {
		if len(s.coreRanges) > 0 {
			last := s.coreRanges[len(s.coreRanges)-1]
			s.coreRanges = s.coreRanges[:len(s.coreRanges)-1]
			s.coreES -= int64(last.Size)
		}
	}
}
