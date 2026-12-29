package source

// splitTrueHDAC3Streams replaces each combined TrueHD+AC3 audio stream with
// separate sub-streams. On Blu-ray, TrueHD streams (PMT type 0x83) interleave
// an AC3 compatibility core in the same PID. Video extraction tools split
// these into separate MKV tracks, so we must split them here to match. The
// splitting itself was done during the scan (see scanSplitter).
func (p *MPEGTSParser) splitTrueHDAC3Streams(sp *scanSplitter) {
	for _, subID := range p.audioSubStreams {
		t := sp.truehd[subID]
		if t == nil {
			continue
		}
		t.finish()
		if len(t.ac3Ranges) == 0 {
			continue
		}

		// Replace original sub-stream with TrueHD-only ranges, merging
		// adjacent ones to reduce their count
		p.audioBySubStream[subID] = mergeAdjacentRanges(t.truehdRanges)

		// Add AC3 as a new sub-stream
		newSubID := byte(len(p.audioSubStreams))
		p.audioBySubStream[newSubID] = mergeAdjacentRanges(t.ac3Ranges)
		p.subStreamCodec[newSubID] = CodecAC3Audio
		p.audioSubStreams = append(p.audioSubStreams, newSubID)
	}
}

// detectCombinedTrueHDAC3 checks if a TrueHD audio stream contains interleaved
// AC3 frames by scanning the first few KB of ES data for both sync patterns.
func (p *MPEGTSParser) detectCombinedTrueHDAC3(ranges []PESPayloadRange) bool {
	// Read up to 16KB of ES data to check for both patterns
	hasAC3 := false
	hasTrueHD := false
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
		// Clamp to remaining check budget
		remaining := maxCheck - bytesChecked
		if remaining < len(data) {
			data = data[:remaining]
		}
		for i := 0; i < len(data)-1; i++ {
			if data[i] == 0x0B && data[i+1] == 0x77 {
				hasAC3 = true
			}
			if i+3 < len(data) &&
				data[i] == 0xF8 && data[i+1] == 0x72 &&
				data[i+2] == 0x6F && data[i+3] == 0xBA {
				hasTrueHD = true
			}
			if hasAC3 && hasTrueHD {
				return true
			}
		}
		bytesChecked += len(data)
	}
	return false
}

// splitCombinedAudioRanges splits PES payload ranges of a combined TrueHD+AC3
// stream into separate AC3 and TrueHD ranges using AU-aware parsing.
//
// The interleaved stream alternates between AC3 frames and TrueHD access units
// at unit boundaries. At each boundary, the parser checks for the AC3 sync word
// (0B 77) to identify AC3 frames, or reads the TrueHD AU length header to
// determine the AU size. This avoids false-positive AC3 detection inside TrueHD
// AU data, which the previous byte-scan approach was susceptible to.
func (p *MPEGTSParser) splitCombinedAudioRanges(ranges []PESPayloadRange) (ac3Ranges, truehdRanges []PESPayloadRange) {
	s := &truehdSplitter{p: p}
	s.feed(ranges)
	s.finish()
	return s.ac3Ranges, s.truehdRanges
}

// splitPending is a run of buffered header bytes not yet attributed to a unit.
type splitPending struct {
	fileOffset int64
	size       int
}

// truehdSplitter is the state of splitCombinedAudioRanges, which can be fed a
// stream's ranges a few at a time, in order.
type truehdSplitter struct {
	p                       *MPEGTSParser
	ac3Ranges, truehdRanges []PESPayloadRange

	ac3ES, truehdES int64
	ac3Remaining    int // bytes remaining in current AC3 frame
	truehdRemaining int // bytes remaining in current TrueHD AU

	// Cross-boundary header buffer. At unit boundaries, we need 2 bytes
	// to determine type (AC3 vs TrueHD), or 5 bytes if starting with
	// AC3 sync 0B 77 (to read fscod+frmsizecod at byte 4).
	headerBuf     [5]byte
	headerBufLen  int
	pendingRanges []splitPending
}

// feed splits the next ranges of the stream.
func (s *truehdSplitter) feed(ranges []PESPayloadRange) {
	for _, r := range ranges {
		endOffset := r.FileOffset + int64(r.Size)
		if endOffset > s.p.size {
			continue
		}
		data := s.p.dataSlice(r.FileOffset, endOffset)
		pos := 0

		// Resolve buffered header bytes from previous range
		if s.headerBufLen > 0 && s.ac3Remaining == 0 && s.truehdRemaining == 0 {
			// Determine how many total bytes we need
			needTotal := 2
			if s.headerBufLen >= 2 && s.headerBuf[0] == 0x0B && s.headerBuf[1] == 0x77 {
				needTotal = 5
			}
			need := needTotal - s.headerBufLen
			available := len(data) - pos
			if need > available {
				// Still not enough data — buffer more
				copy(s.headerBuf[s.headerBufLen:], data[pos:])
				s.headerBufLen += available
				s.pendingRanges = append(s.pendingRanges, splitPending{r.FileOffset + int64(pos), available})
				continue
			}

			copy(s.headerBuf[s.headerBufLen:], data[pos:pos+need])
			consumedFromCurrent := need
			s.headerBufLen += need

			// Re-check: we may now have 0B 77 and need more bytes
			if s.headerBufLen >= 2 && s.headerBuf[0] == 0x0B && s.headerBuf[1] == 0x77 && s.headerBufLen < 5 {
				moreNeed := 5 - s.headerBufLen
				moreAvail := len(data) - pos - consumedFromCurrent
				if moreNeed > moreAvail {
					// Still not enough for full AC3 header
					copy(s.headerBuf[s.headerBufLen:], data[pos+consumedFromCurrent:])
					s.pendingRanges = append(s.pendingRanges, splitPending{r.FileOffset + int64(pos), consumedFromCurrent + moreAvail})
					s.headerBufLen += moreAvail
					continue
				}
				copy(s.headerBuf[s.headerBufLen:], data[pos+consumedFromCurrent:pos+consumedFromCurrent+moreNeed])
				consumedFromCurrent += moreNeed
				s.headerBufLen += moreNeed
			}

			// Classify the unit
			isAC3 := false
			unitSize := 0

			if s.headerBuf[0] == 0x0B && s.headerBuf[1] == 0x77 && s.headerBufLen >= 5 {
				fscod := (s.headerBuf[4] >> 6) & 0x03
				frmsizecod := s.headerBuf[4] & 0x3F
				frameSize := AC3FrameSize(fscod, frmsizecod)
				if frameSize > 0 {
					isAC3 = true
					unitSize = frameSize
				}
			}

			if !isAC3 {
				auLen := ParseTrueHDAULength(s.headerBuf[:2])
				if auLen >= 4 {
					unitSize = auLen
				}
			}

			if unitSize > 0 {
				// Attribute pending ranges + consumed bytes from current range
				if isAC3 {
					for _, pr := range s.pendingRanges {
						s.ac3Ranges = append(s.ac3Ranges, PESPayloadRange{
							FileOffset: pr.fileOffset,
							Size:       pr.size,
							ESOffset:   s.ac3ES,
						})
						s.ac3ES += int64(pr.size)
					}
					if consumedFromCurrent > 0 {
						s.ac3Ranges = append(s.ac3Ranges, PESPayloadRange{
							FileOffset: r.FileOffset + int64(pos),
							Size:       consumedFromCurrent,
							ESOffset:   s.ac3ES,
						})
						s.ac3ES += int64(consumedFromCurrent)
					}
					s.ac3Remaining = unitSize - s.headerBufLen
				} else {
					for _, pr := range s.pendingRanges {
						s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
							FileOffset: pr.fileOffset,
							Size:       pr.size,
							ESOffset:   s.truehdES,
						})
						s.truehdES += int64(pr.size)
					}
					if consumedFromCurrent > 0 {
						s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
							FileOffset: r.FileOffset + int64(pos),
							Size:       consumedFromCurrent,
							ESOffset:   s.truehdES,
						})
						s.truehdES += int64(consumedFromCurrent)
					}
					s.truehdRemaining = unitSize - s.headerBufLen
				}
			} else {
				// Unrecognized — attribute all buffered bytes to TrueHD
				for _, pr := range s.pendingRanges {
					s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
						FileOffset: pr.fileOffset,
						Size:       pr.size,
						ESOffset:   s.truehdES,
					})
					s.truehdES += int64(pr.size)
				}
				if consumedFromCurrent > 0 {
					s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
						FileOffset: r.FileOffset + int64(pos),
						Size:       consumedFromCurrent,
						ESOffset:   s.truehdES,
					})
					s.truehdES += int64(consumedFromCurrent)
				}
			}

			pos += consumedFromCurrent
			s.headerBufLen = 0
			s.pendingRanges = nil
		}

		for pos < len(data) {
			if s.ac3Remaining > 0 {
				consume := min(s.ac3Remaining, len(data)-pos)
				s.ac3Ranges = append(s.ac3Ranges, PESPayloadRange{
					FileOffset: r.FileOffset + int64(pos),
					Size:       consume,
					ESOffset:   s.ac3ES,
				})
				s.ac3ES += int64(consume)
				s.ac3Remaining -= consume
				pos += consume
				continue
			}

			if s.truehdRemaining > 0 {
				consume := min(s.truehdRemaining, len(data)-pos)
				s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
					FileOffset: r.FileOffset + int64(pos),
					Size:       consume,
					ESOffset:   s.truehdES,
				})
				s.truehdES += int64(consume)
				s.truehdRemaining -= consume
				pos += consume
				continue
			}

			// At unit boundary — determine type
			available := len(data) - pos

			// Need at least 2 bytes to determine type
			if available < 2 {
				copy(s.headerBuf[:], data[pos:])
				s.headerBufLen = available
				s.pendingRanges = []splitPending{{r.FileOffset + int64(pos), available}}
				pos = len(data)
				continue
			}

			// Check for AC3 sync word
			if data[pos] == 0x0B && data[pos+1] == 0x77 {
				if available < 5 {
					// Need more bytes for AC3 header
					copy(s.headerBuf[:], data[pos:pos+available])
					s.headerBufLen = available
					s.pendingRanges = []splitPending{{r.FileOffset + int64(pos), available}}
					pos = len(data)
					continue
				}

				fscod := (data[pos+4] >> 6) & 0x03
				frmsizecod := data[pos+4] & 0x3F
				frameSize := AC3FrameSize(fscod, frmsizecod)
				if frameSize > 0 {
					s.ac3Remaining = frameSize
					continue
				}
			}

			// TrueHD AU: parse length from first 2 bytes
			auLen := ParseTrueHDAULength(data[pos:])
			if auLen >= 4 {
				s.truehdRemaining = auLen
				continue
			}

			// Unrecognized — consume byte-by-byte as TrueHD
			s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
				FileOffset: r.FileOffset + int64(pos),
				Size:       1,
				ESOffset:   s.truehdES,
			})
			s.truehdES++
			pos++
		}
	}
}

// finish accounts for bytes still buffered at the end of the stream.
func (s *truehdSplitter) finish() {
	// Attribute remaining buffered bytes to TrueHD
	if s.headerBufLen > 0 {
		for _, pr := range s.pendingRanges {
			s.truehdRanges = append(s.truehdRanges, PESPayloadRange{
				FileOffset: pr.fileOffset,
				Size:       pr.size,
				ESOffset:   s.truehdES,
			})
			s.truehdES += int64(pr.size)
		}
	}
}
