package source

// DVD LPCM audio frame format (after 4-byte PS private stream header):
//
//	Byte 0: emphasis(1) | mute(1) | reserved(1) | frame_number(5)
//	Byte 1: quant_word_length(2) | sampling_freq(2) | reserved(1) | num_channels(3)
//	Byte 2: dynamic_range_control
//	Bytes 3+: PCM sample data (big-endian, grouped by bit depth)
//
// DVD stores big-endian samples with per-frame headers, while MKV stores
// A_PCM/INT/LIT (raw little-endian PCM, no framing). The transforms in this
// file convert between these two representations.

// LPCMHeaderSize is the size of the LPCM frame header after the 4-byte PS header.
const LPCMHeaderSize = 3

// LPCMTotalHeaderSize is the total header size to strip (4-byte PS + 3-byte LPCM).
const LPCMTotalHeaderSize = 7

// lpcmIndexSyncInterval is the interval for source-side LPCM sync points.
// One sync point per PES payload range is sufficient when the MKV side uses
// a dense interval. Keeping the source interval large minimizes hash map memory.
const lpcmIndexSyncInterval = 2048

// lpcmMatchSyncInterval is the interval for MKV-side LPCM sync points.
// DVD LPCM PES payloads are typically ~2008 bytes while MKV packets are typically
// ~6400 bytes. Since gcd(2008, 6400) = 8, using an 8-byte interval guarantees
// at least one MKV sync point aligns with each source sync point. This is
// denser than other audio codecs but adds no memory (MKV sync points are lookups,
// not stored in the hash map), and LPCM is rare.
const lpcmMatchSyncInterval = 8

// LPCMFrameHeader represents a parsed DVD LPCM frame header.
type LPCMFrameHeader struct {
	Emphasis     bool
	Mute         bool
	FrameNumber  byte // 5 bits
	Quantization byte // 2 bits: 0=16-bit, 1=20-bit, 2=24-bit
	SampleRate   byte // 2 bits: 0=48kHz, 1=96kHz
	Channels     byte // 3 bits: number of channels minus 1
}

// ParseLPCMFrameHeader parses a 3-byte DVD LPCM frame header.
func ParseLPCMFrameHeader(data []byte) LPCMFrameHeader {
	if len(data) < LPCMHeaderSize {
		return LPCMFrameHeader{}
	}
	return LPCMFrameHeader{
		Emphasis:     data[0]&0x80 != 0,
		Mute:         data[0]&0x40 != 0,
		FrameNumber:  data[0] & 0x1F,
		Quantization: (data[1] >> 6) & 0x03,
		SampleRate:   (data[1] >> 4) & 0x03,
		Channels:     data[1] & 0x07,
	}
}

// IsLPCM16Bit returns true if the quantization code indicates 16-bit LPCM.
// Only 16-bit LPCM is supported for matching and FUSE reconstruction.
// 20-bit (code 1) and 24-bit (code 2) use grouped big-endian packing that
// changes data size during transform, making in-place FUSE reconstruction
// infeasible without significant complexity.
func IsLPCM16Bit(quantization byte) bool {
	return quantization == 0
}

// TransformLPCM16BE performs an in-place byte swap for 16-bit big-endian PCM
// samples, converting to little-endian. Each pair of bytes [HI][LO] becomes
// [LO][HI]. If len(data) is odd, the last byte is left unchanged.
func TransformLPCM16BE(data []byte) {
	n := len(data) &^ 1 // round down to even
	for i := 0; i < n; i += 2 {
		data[i], data[i+1] = data[i+1], data[i]
	}
}

// InverseTransformLPCM16 converts little-endian 16-bit PCM back to big-endian.
// Byte swap is its own inverse, so this is identical to TransformLPCM16BE.
func InverseTransformLPCM16(data []byte) {
	TransformLPCM16BE(data)
}

// FindLPCMIndexSyncPoints returns sync points for source-side LPCM indexing.
// Uses a large interval to keep the source hash map small.
func FindLPCMIndexSyncPoints(data []byte) []int {
	if len(data) == 0 {
		return nil
	}
	var offsets []int
	for off := 0; off < len(data); off += lpcmIndexSyncInterval {
		offsets = append(offsets, off)
	}
	return offsets
}

// FindLPCMMatchSyncPoints returns sync points for MKV-side LPCM matching.
// Uses a dense interval (8 bytes) to ensure alignment with source sync points.
// This adds no memory overhead since MKV sync points are used for hash lookups,
// not stored in the index.
func FindLPCMMatchSyncPoints(data []byte) []int {
	if len(data) == 0 {
		return nil
	}
	var offsets []int
	for off := 0; off < len(data); off += lpcmMatchSyncInterval {
		offsets = append(offsets, off)
	}
	return offsets
}

// IsLPCMSubStreamID returns true if the sub-stream ID is in the LPCM range (0xA0-0xA7).
func IsLPCMSubStreamID(subStreamID byte) bool {
	return subStreamID >= 0xA0 && subStreamID <= 0xA7
}

// Blu-ray LPCM (M2TS stream type 0x80) starts each PES payload with a 4-byte
// header:
//
//	Bytes 0-1: audio_data_payload_size
//	Byte 2:    channel_assignment(4) | sampling_frequency(4)
//	Byte 3:    bits_per_sample(2) | start_flag(1) | reserved(5)
//	Bytes 4+:  big-endian samples, interleaved by channel
//
// 20-bit samples are stored in 3 bytes, like 24-bit ones. An odd channel
// count is padded with an extra channel. MKV stores the same samples as
// A_PCM/INT/LIT, without headers, padding or big-endian order.

// BlurayLPCMHeaderSize is the size of the header at the start of each Blu-ray
// LPCM PES payload.
const BlurayLPCMHeaderSize = 4

// PacketSyncScanSize is how many bytes at the start of an MKV packet the
// matcher searches for sync points, unless the packet is length-prefixed
// video.
const PacketSyncScanSize = 4096

// blurayLPCMIndexGrid returns the spacing of source-side sync points in a
// Blu-ray LPCM stream: the most whole frames that, with a hash window, fit in
// the part of a PES payload's worth of MKV packet that the matcher searches.
// The MKV side tries every frame, and a packet starts on a frame, so a packet
// at least one PES payload long has a sync point it can look up. pesPayload
// is 0 when unknown, giving about 1 KiB.
func blurayLPCMIndexGrid(frameSize, pesPayload, windowSize int) int64 {
	span := min(pesPayload, PacketSyncScanSize) - windowSize
	if pesPayload == 0 {
		span = 1024
	}
	return int64(frameSize * max(1, span/frameSize))
}

// blurayLPCMChannels maps channel_assignment to a channel count; 0 marks a
// reserved value.
var blurayLPCMChannels = [16]int{0, 1, 0, 2, 3, 3, 4, 4, 5, 6, 7, 8}

// blurayLPCMFormat returns the size in bytes of one sample and of one frame
// (one sample per channel) for a Blu-ray LPCM header. Both are 0 for a stream
// that cannot match an MKV: a reserved field, or an odd channel count, whose
// padding channel the MKV does not have.
func blurayLPCMFormat(hdr [BlurayLPCMHeaderSize]byte) (sampleSize, frameSize int) {
	channels := blurayLPCMChannels[hdr[2]>>4]
	switch hdr[3] >> 6 {
	case 1:
		sampleSize = 2
	case 2, 3:
		sampleSize = 3
	}
	if channels == 0 || channels%2 == 1 || sampleSize == 0 {
		return 0, 0
	}
	return sampleSize, sampleSize * channels
}

// TransformLPCM24BE converts 3-byte big-endian PCM samples to little-endian in
// place. Trailing bytes short of a whole sample are left unchanged.
func TransformLPCM24BE(data []byte) {
	for i := 0; i+3 <= len(data); i += 3 {
		data[i], data[i+2] = data[i+2], data[i]
	}
}

// TransformLPCM converts big-endian PCM samples of sampleSize bytes (2 or 3)
// to little-endian in place. It is its own inverse.
func TransformLPCM(data []byte, sampleSize int) {
	if sampleSize == 3 {
		TransformLPCM24BE(data)
	} else {
		TransformLPCM16BE(data)
	}
}

// readSwappedLPCM reads size bytes at esOffset of a big-endian LPCM stream
// whose samples start at multiples of sampleSize, and returns them in
// little-endian order. read must return the stored bytes; its result is
// copied before swapping, so it may alias the source mapping.
func readSwappedLPCM(read func(esOffset int64, size int) ([]byte, error), sampleSize int, esSize, esOffset int64, size int) ([]byte, error) {
	n := int64(sampleSize)
	start := esOffset - esOffset%n
	end := esOffset + int64(size)
	if r := end % n; r != 0 {
		end += n - r
	}
	end = min(end, esSize)
	if end <= esOffset {
		return nil, nil
	}
	raw, err := read(start, int(end-start))
	if err != nil {
		return nil, err
	}
	buf := make([]byte, len(raw))
	copy(buf, raw)
	TransformLPCM(buf, sampleSize)
	lo := esOffset - start
	if lo >= int64(len(buf)) {
		return nil, nil
	}
	return buf[lo:min(lo+int64(size), int64(len(buf)))], nil
}

// FindLPCMFrameSyncPoints returns every multiple of frameSize within data,
// for MKV-side matching against Blu-ray LPCM, whose source sync points are
// whole frames apart.
func FindLPCMFrameSyncPoints(data []byte, frameSize int) []int {
	if frameSize <= 0 {
		frameSize = 1
	}
	offsets := make([]int, 0, (len(data)+frameSize-1)/frameSize)
	for off := 0; off < len(data); off += frameSize {
		offsets = append(offsets, off)
	}
	return offsets
}
