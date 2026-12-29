package source

import (
	"bytes"
	"errors"
	"fmt"
	"log"

	"github.com/cespare/xxhash/v2"
)

// ErrNoMediaStreams is returned when the PMT lists no video or audio stream,
// as for a Blu-ray clip that carries only menu graphics.
var ErrNoMediaStreams = errors.New("no video or audio PIDs found in PMT")

// Parse scans the file and extracts all PES payload ranges.
func (p *MPEGTSParser) Parse() error {
	return p.ParseWithProgress(nil)
}

// ParseWithProgress scans the M2TS file with progress reporting.
func (p *MPEGTSParser) ParseWithProgress(progress MPEGTSProgressFunc) error {
	if p.multiRegion != nil {
		return p.parseMultiRegion(progress)
	}
	return p.parseContiguous(progress, nil)
}

// ParseAndChecksum parses like ParseWithProgress and also returns the xxhash
// of the whole file, computed in the same pass over the data.
func (p *MPEGTSParser) ParseAndChecksum(progress MPEGTSProgressFunc) (uint64, error) {
	if p.multiRegion != nil {
		return 0, fmt.Errorf("checksum of multi-region data is not supported")
	}
	h := xxhash.New()
	if err := p.parseContiguous(progress, h); err != nil {
		return 0, err
	}
	return h.Sum64(), nil
}

// parseContiguous parses p.data. When hasher is non-nil, every byte of the
// file is written to it in order, one chunk behind the packet scan.
func (p *MPEGTSParser) parseContiguous(progress MPEGTSProgressFunc, hasher *xxhash.Digest) error {
	// Step 1: Detect TS packet size
	detectLen := 192 * 16
	if detectLen > len(p.data) {
		detectLen = len(p.data)
	}
	packetSize, startOffset := detectTSPacketSize(p.data[:detectLen])
	if packetSize == 0 {
		return fmt.Errorf("cannot detect TS packet size")
	}
	p.packetSize = packetSize
	if packetSize == 192 {
		p.tsOffset = 4
	}

	// Step 2: Parse PAT/PMT to find stream PIDs
	scanLen := 2 * 1024 * 1024
	if scanLen > len(p.data) {
		scanLen = len(p.data)
	}
	if err := p.parsePATandPMT(p.data[:scanLen], startOffset); err != nil {
		return fmt.Errorf("parse PAT/PMT: %w", err)
	}
	if p.videoPID == 0 && len(p.audioPIDs) == 0 {
		return ErrNoMediaStreams
	}

	// Step 3: Scan packets and build PES ranges
	ss := p.initScanState()
	if hasher == nil {
		p.scanPackets(p.data, startOffset, 0, ss, progress)
	} else {
		const chunkSize = 16 * 1024 * 1024
		pos := startOffset
		for hashed := 0; hashed < len(p.data); {
			end := min(hashed+chunkSize, len(p.data))
			pos = p.scanPackets(p.data[:end], pos, 0, ss, progress)
			hasher.Write(p.data[hashed:end])
			hashed = end
		}
	}

	if progress != nil {
		progress(p.size, p.size)
	}

	return p.finalizeParse()
}

// parseMultiRegion handles parsing when data comes from multiple non-contiguous
// mmap regions. Processes each region sequentially, handling TS packets that
// straddle region boundaries via a small carryover buffer.
func (p *MPEGTSParser) parseMultiRegion(progress MPEGTSProgressFunc) error {
	mr := p.multiRegion
	if len(mr.regions) == 0 {
		return fmt.Errorf("no regions in multi-region data")
	}

	// Step 1: Detect TS packet size from first region
	firstRegion := mr.regions[0].data
	detectLen := 192 * 16
	if detectLen > len(firstRegion) {
		detectLen = len(firstRegion)
	}
	packetSize, startOffset := detectTSPacketSize(firstRegion[:detectLen])
	if packetSize == 0 {
		return fmt.Errorf("cannot detect TS packet size")
	}
	p.packetSize = packetSize
	if packetSize == 192 {
		p.tsOffset = 4
	}

	// Step 2: Parse PAT/PMT from first region
	scanLen := 2 * 1024 * 1024
	if scanLen > len(firstRegion) {
		scanLen = len(firstRegion)
	}
	if err := p.parsePATandPMT(firstRegion[:scanLen], startOffset); err != nil {
		return fmt.Errorf("parse PAT/PMT: %w", err)
	}
	if p.videoPID == 0 && len(p.audioPIDs) == 0 {
		return ErrNoMediaStreams
	}

	// Step 3: Scan packets across all regions
	ss := p.initScanState()

	var carryover []byte
	for i, reg := range mr.regions {
		chunk := reg.data
		logicalBase := reg.logicalStart
		chunkStart := 0

		if i == 0 {
			// First region: skip to the initial start offset
			chunkStart = startOffset
		}

		// Handle carryover from previous region boundary
		if len(carryover) > 0 {
			needed := p.packetSize - len(carryover)
			if needed <= len(chunk) {
				// Assemble the straddling packet and process it
				bridgePkt := make([]byte, p.packetSize)
				copy(bridgePkt, carryover)
				copy(bridgePkt[len(carryover):], chunk[:needed])
				bridgeBase := logicalBase - int64(len(carryover))
				p.scanPackets(bridgePkt, 0, bridgeBase, ss, nil)
				chunkStart = needed
				carryover = nil
			} else {
				// Region too small to complete the packet — accumulate and continue
				carryover = append(carryover, chunk...)
				continue
			}
		}

		// Process complete packets in this region
		available := len(chunk) - chunkStart
		nComplete := (available / p.packetSize) * p.packetSize
		if nComplete > 0 {
			p.scanPackets(chunk[chunkStart:chunkStart+nComplete], 0, logicalBase+int64(chunkStart), ss, progress)
		}

		// Save any remainder for the next region
		remainder := available - nComplete
		if remainder > 0 {
			carryover = make([]byte, remainder)
			copy(carryover, chunk[chunkStart+nComplete:])
		}
	}

	if len(carryover) > 0 {
		log.Printf("mpegts: warning: discarding %d carryover bytes at end of multi-region data (incomplete TS packet)", len(carryover))
	}

	if progress != nil {
		progress(p.size, p.size)
	}

	return p.finalizeParse()
}

// pesState tracks PES header parsing state across TS packets.
type pesState struct {
	headerBytesRemaining int
}

// scanState holds mutable state for the packet scanning loop.
type scanState struct {
	trackedPIDs    map[uint16]bool
	pesStates      map[uint16]*pesState
	videoESOffset  int64
	audioESOffsets map[byte]int64
	lpcmPIDs       map[uint16]bool // Blu-ray LPCM: PES payloads start with a header to skip
	lastProgress   int64
}

// initScanState sets up PID tracking and PES state for scanning.
func (p *MPEGTSParser) initScanState() *scanState {
	if p.videoPID == 0 && len(p.audioPIDs) == 0 {
		return nil
	}

	trackedPIDs := make(map[uint16]bool)
	if p.videoPID != 0 {
		trackedPIDs[p.videoPID] = true
	}
	for _, pid := range p.audioPIDs {
		trackedPIDs[pid] = true
	}

	// Pre-allocate range slices
	estimatedPackets := int(p.size) / p.packetSize
	if p.videoPID != 0 {
		p.videoRanges = make([]PESPayloadRange, 0, estimatedPackets*7/10)
	}
	for _, pid := range p.audioPIDs {
		subID := p.pidToSubStream[pid]
		p.audioBySubStream[subID] = make([]PESPayloadRange, 0, estimatedPackets/10/len(p.audioPIDs))
	}

	pesStates := make(map[uint16]*pesState)
	for pid := range trackedPIDs {
		pesStates[pid] = &pesState{}
	}

	lpcmPIDs := make(map[uint16]bool)
	for _, pid := range p.audioPIDs {
		if p.subStreamCodec[p.pidToSubStream[pid]] == CodecLPCMAudio {
			lpcmPIDs[pid] = true
		}
	}

	return &scanState{
		trackedPIDs:    trackedPIDs,
		pesStates:      pesStates,
		audioESOffsets: make(map[byte]int64),
		lpcmPIDs:       lpcmPIDs,
	}
}

// scanPackets processes TS packets in a data buffer, recording PES payload ranges.
// logicalBase is added to all FileOffset values to produce logical (assembled) offsets.
// It returns the position of the first packet not wholly within data.
func (p *MPEGTSParser) scanPackets(data []byte, startPos int, logicalBase int64, ss *scanState, progress MPEGTSProgressFunc) int {
	pos := startPos
	if ss == nil {
		return pos
	}

	for ; pos+p.packetSize <= len(data); pos += p.packetSize {
		tsStart := pos + p.tsOffset
		if tsStart >= len(data) || data[tsStart] != 0x47 {
			continue
		}

		pid := uint16(data[tsStart+1]&0x1F)<<8 | uint16(data[tsStart+2])
		if !ss.trackedPIDs[pid] {
			continue
		}

		pusi := data[tsStart+1]&0x40 != 0
		adaptFieldCtrl := (data[tsStart+3] >> 4) & 0x03

		// Find payload start
		payloadOff := tsStart + 4
		switch adaptFieldCtrl {
		case 0x01: // payload only
		case 0x03: // adaptation field + payload
			if payloadOff < pos+p.packetSize {
				adaptLen := int(data[payloadOff])
				payloadOff += 1 + adaptLen
			}
		default: // 0x02 = adaptation only, 0x00 = reserved
			continue
		}

		payloadEnd := pos + p.packetSize
		if payloadEnd > len(data) {
			payloadEnd = len(data)
		}
		if payloadOff >= payloadEnd {
			continue
		}

		payload := data[payloadOff:payloadEnd]
		state := ss.pesStates[pid]

		// File offset in the logical (assembled) coordinate space
		logPayloadOff := logicalBase + int64(payloadOff)

		if pusi {
			// New PES packet starts here
			if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
				continue
			}
			pesHeaderDataLen := int(payload[8])
			pesHeaderSize := 9 + pesHeaderDataLen
			if ss.lpcmPIDs[pid] {
				subID := p.pidToSubStream[pid]
				p.lpcmPES[subID]++
				if _, ok := p.lpcmHeaders[subID]; !ok && pesHeaderSize+BlurayLPCMHeaderSize <= len(payload) {
					p.lpcmHeaders[subID] = [BlurayLPCMHeaderSize]byte(payload[pesHeaderSize:])
				}
				pesHeaderSize += BlurayLPCMHeaderSize
			}

			if pesHeaderSize >= len(payload) {
				state.headerBytesRemaining = pesHeaderSize - len(payload)
				continue
			}

			esPayload := payload[pesHeaderSize:]
			fileOffset := logPayloadOff + int64(pesHeaderSize)

			if pid == p.videoPID {
				p.videoRanges = append(p.videoRanges, PESPayloadRange{
					FileOffset: fileOffset,
					Size:       len(esPayload),
					ESOffset:   ss.videoESOffset,
				})
				ss.videoESOffset += int64(len(esPayload))
			} else {
				subID := p.pidToSubStream[pid]
				p.audioBySubStream[subID] = append(p.audioBySubStream[subID], PESPayloadRange{
					FileOffset: fileOffset,
					Size:       len(esPayload),
					ESOffset:   ss.audioESOffsets[subID],
				})
				ss.audioESOffsets[subID] += int64(len(esPayload))
			}
			state.headerBytesRemaining = 0
		} else {
			// Continuation packet
			esPayload := payload
			fileOffset := logPayloadOff

			if state.headerBytesRemaining > 0 {
				if state.headerBytesRemaining >= len(esPayload) {
					state.headerBytesRemaining -= len(esPayload)
					continue
				}
				esPayload = esPayload[state.headerBytesRemaining:]
				fileOffset += int64(state.headerBytesRemaining)
				state.headerBytesRemaining = 0
			}

			if len(esPayload) == 0 {
				continue
			}

			if pid == p.videoPID {
				p.videoRanges = append(p.videoRanges, PESPayloadRange{
					FileOffset: fileOffset,
					Size:       len(esPayload),
					ESOffset:   ss.videoESOffset,
				})
				ss.videoESOffset += int64(len(esPayload))
			} else {
				subID := p.pidToSubStream[pid]
				p.audioBySubStream[subID] = append(p.audioBySubStream[subID], PESPayloadRange{
					FileOffset: fileOffset,
					Size:       len(esPayload),
					ESOffset:   ss.audioESOffsets[subID],
				})
				ss.audioESOffsets[subID] += int64(len(esPayload))
			}
		}

		// Report progress
		logPos := logicalBase + int64(pos)
		if progress != nil && logPos-ss.lastProgress > 100*1024*1024 {
			progress(logPos, p.size)
			ss.lastProgress = logPos
		}
	}
	return pos
}

// finalizeParse performs post-scan processing: video range filtering and
// TrueHD+AC3 stream splitting. Shared by contiguous and multi-region paths.
func (p *MPEGTSParser) finalizeParse() error {
	if p.videoPID == 0 && len(p.audioPIDs) == 0 {
		return ErrNoMediaStreams
	}

	if err := p.buildFilteredVideoRanges(); err != nil {
		return fmt.Errorf("build filtered video ranges: %w", err)
	}

	p.filterUserData = true
	p.splitTrueHDAC3Streams()
	p.splitDTSHDCoreStreams()

	for id, hdr := range p.lpcmHeaders {
		sample, frame := blurayLPCMFormat(hdr)
		p.lpcmSample[id], p.lpcmFrame[id] = uint8(sample), uint8(frame)
	}

	p.audioTable = &subStreamTable{}
	for id, ranges := range p.audioBySubStream {
		p.audioTable.ranges[id] = ranges
	}

	return nil
}

// parsePATandPMT finds the PAT and PMT in the first portion of the file
// and extracts video/audio PIDs and stream types.
func (p *MPEGTSParser) parsePATandPMT(data []byte, startOffset int) error {
	// Find PAT (PID 0) and extract PMT PID
	patSection, err := reassemblePSISection(data, startOffset, p.packetSize, p.tsOffset, 0, 0x00)
	if err != nil {
		return fmt.Errorf("reassemble PAT: %w", err)
	}

	pmtPID := pmtPIDFromPAT(patSection)
	if pmtPID == 0 {
		return fmt.Errorf("PMT PID not found in PAT")
	}

	// Find PMT and extract stream types.
	// PMT sections can span multiple TS packets, so we must reassemble.
	pmtSection, err := reassemblePSISection(data, startOffset, p.packetSize, p.tsOffset, pmtPID, 0x02)
	if err != nil {
		return fmt.Errorf("reassemble PMT: %w", err)
	}

	if len(pmtSection) >= 12 {
		progInfoLen := int(pmtSection[10]&0x0F)<<8 | int(pmtSection[11])
		streamsStart := 12 + progInfoLen
		sectionLen := int(pmtSection[1]&0x0F)<<8 | int(pmtSection[2])
		streamsEnd := 3 + sectionLen - 4 // exclude CRC32

		if streamsEnd > len(pmtSection) {
			streamsEnd = len(pmtSection)
		}

		var subStreamSeq byte
		for j := streamsStart; j+5 <= streamsEnd; {
			streamType := pmtSection[j]
			esPID := uint16(pmtSection[j+1]&0x1F)<<8 | uint16(pmtSection[j+2])
			esInfoLen := int(pmtSection[j+3]&0x0F)<<8 | int(pmtSection[j+4])

			ct := tsStreamTypeToCodecType(streamType)
			if ct != CodecUnknown {
				if IsVideoCodec(ct) && p.videoPID == 0 {
					p.videoPID = esPID
					p.videoCodec = ct
				} else if IsAudioCodec(ct) || IsSubtitleCodec(ct) {
					p.audioPIDs = append(p.audioPIDs, esPID)
					p.pidToSubStream[esPID] = subStreamSeq
					p.subStreamToPID[subStreamSeq] = esPID
					p.subStreamCodec[subStreamSeq] = ct
					p.audioSubStreams = append(p.audioSubStreams, subStreamSeq)
					subStreamSeq++
				}
			}

			next := j + 5 + esInfoLen
			if next < j || next > streamsEnd {
				break
			}
			j = next
		}
	}

	return nil
}

// reassemblePSISection collects a complete PSI section (PAT, PMT, etc.) from
// one or more TS packets. packetSize is 188 (standard TS) or 192 (M2TS).
// tsOffset is the offset from packet start to TS sync byte (4 for M2TS, 0 for TS).
func reassemblePSISection(data []byte, startOffset, packetSize, tsOffset int, targetPID uint16, tableID byte) ([]byte, error) {
	var section []byte
	sectionLen := -1
	collecting := false

	for i := startOffset; i+packetSize <= len(data); i += packetSize {
		tsStart := i + tsOffset
		if tsStart+188 > len(data) || data[tsStart] != 0x47 {
			continue
		}

		pid := uint16(data[tsStart+1]&0x1F)<<8 | uint16(data[tsStart+2])
		if pid != targetPID {
			continue
		}

		pusi := data[tsStart+1]&0x40 != 0
		adaptFieldCtrl := (data[tsStart+3] >> 4) & 0x03
		hdrLen := 4
		switch adaptFieldCtrl {
		case 0x02: // Adaptation field only, no payload
			continue
		case 0x03: // Adaptation field + payload
			if tsStart+4 >= len(data) {
				continue
			}
			hdrLen = 5 + int(data[tsStart+4])
		case 0x01: // Payload only
		default:
			continue
		}
		if tsStart+hdrLen >= tsStart+188 {
			continue
		}

		payload := data[tsStart+hdrLen : tsStart+188]

		if pusi {
			// PUSI packet: pointer_field indicates how many bytes at the start
			// of the payload belong to the tail of a previous section.
			pointerField := int(payload[0])
			sectionStart := 1 + pointerField
			if sectionStart > len(payload) {
				continue
			}

			// If we're mid-collection, the bytes before sectionStart are the
			// tail of the section we're assembling.
			if collecting && pointerField > 0 {
				tail := payload[1:sectionStart]
				remaining := sectionLen - len(section)
				if len(tail) > remaining {
					tail = tail[:remaining]
				}
				section = append(section, tail...)
				if len(section) >= sectionLen {
					return section, nil
				}
			}

			payload = payload[sectionStart:]
			if len(payload) < 3 || payload[0] != tableID {
				continue
			}

			sectionLen = 3 + (int(payload[1]&0x0F)<<8 | int(payload[2]))
			section = make([]byte, 0, sectionLen)
			collecting = true

			// Append what we have from this packet
			n := len(payload)
			if n > sectionLen {
				n = sectionLen
			}
			section = append(section, payload[:n]...)
		} else if collecting {
			// Continuation packet
			remaining := sectionLen - len(section)
			n := len(payload)
			if n > remaining {
				n = remaining
			}
			section = append(section, payload[:n]...)
		}

		if collecting && len(section) >= sectionLen {
			return section, nil
		}
	}

	if collecting {
		return nil, fmt.Errorf("truncated PSI section for table ID 0x%02X on PID 0x%04X: got %d of %d bytes", tableID, targetPID, len(section), sectionLen)
	}
	return nil, fmt.Errorf("PSI section with table ID 0x%02X not found on PID 0x%04X", tableID, targetPID)
}

// pmtPIDFromPAT extracts the PMT PID from a reassembled PAT section.
// Returns the PID of the first non-zero program, or 0 if none found.
func pmtPIDFromPAT(patSection []byte) uint16 {
	if len(patSection) < 8 {
		return 0
	}
	sectionLen := int(patSection[1]&0x0F)<<8 | int(patSection[2])
	progsEnd := 3 + sectionLen - 4 // section_length counts from byte 3; subtract 4 for CRC
	if progsEnd > len(patSection) {
		progsEnd = len(patSection)
	}
	for j := 8; j+4 <= progsEnd; j += 4 {
		progNum := uint16(patSection[j])<<8 | uint16(patSection[j+1])
		if progNum == 0 {
			continue // Network PID, skip
		}
		return uint16(patSection[j+2]&0x1F)<<8 | uint16(patSection[j+3])
	}
	return 0
}

// buildFilteredVideoRanges creates filtered video ranges.
// For MPEG-2 video, this excludes user_data (00 00 01 B2) sections.
// For H.264/H.265, filtered ranges are the same as raw ranges (no filtering needed).
func (p *MPEGTSParser) buildFilteredVideoRanges() error {
	if len(p.videoRanges) == 0 {
		return nil
	}

	// Only MPEG-2 needs user_data filtering
	if p.videoCodec != CodecMPEG2Video {
		// For H.264/H.265/etc, no filtering needed — use raw ranges directly
		p.filteredVideoRanges = p.videoRanges
		return nil
	}

	// MPEG-2: scan for user_data sections and exclude them
	// Same algorithm as MPEGPSParser.buildFilteredVideoRanges
	filteredRanges := make([]PESPayloadRange, 0, len(p.videoRanges))
	var filteredESOffset int64

	for _, rawRange := range p.videoRanges {
		endOffset := rawRange.FileOffset + int64(rawRange.Size)
		if endOffset > p.size {
			continue
		}
		data := p.dataSlice(rawRange.FileOffset, endOffset)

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
					filteredRanges = append(filteredRanges, PESPayloadRange{
						FileOffset: rawRange.FileOffset + int64(rangeStart),
						Size:       startCodePos - rangeStart,
						ESOffset:   filteredESOffset,
					})
					filteredESOffset += int64(startCodePos - rangeStart)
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
			filteredRanges = append(filteredRanges, PESPayloadRange{
				FileOffset: rawRange.FileOffset + int64(rangeStart),
				Size:       len(data) - rangeStart,
				ESOffset:   filteredESOffset,
			})
			filteredESOffset += int64(len(data) - rangeStart)
		}
	}

	p.filteredVideoRanges = filteredRanges
	return nil
}
