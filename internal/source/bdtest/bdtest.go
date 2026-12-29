// Package bdtest builds synthetic Blu-ray M2TS clips, BDMV folders and
// matching MKV files for tests.
package bdtest

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// M2TS stream types used by Build.
const (
	StreamH264 = 0x1B
	StreamLPCM = 0x80
	StreamAC3  = 0x81
	StreamPGS  = 0x90
	StreamIG   = 0x91
)

// LPCMFormat describes one LPCM track: a channel count (1-8) and bits per
// sample (16, 20 or 24).
type LPCMFormat struct {
	Channels int
	Bits     int
}

// Options controls Build.
type Options struct {
	Seed        uint64
	VideoFrames int
	AC3Tracks   int
	AC3Frames   int // per AC3 track
	PGSTracks   int
	PGSSegments int // per PGS track
	LPCM        []LPCMFormat
	LPCMFrames  int // PES packets per LPCM track, 240 samples per channel each
}

// Track is one track of the MKV that Build pairs with the clip.
type Track struct {
	Type     byte // 1 = video, 2 = audio, 0x11 = subtitle
	Codec    string
	Channels int
	BitDepth int
	Blocks   [][]byte
}

// Disc is a synthetic main-title clip and the MKV tracks cut from it.
type Disc struct {
	Clip []byte
	// Tracks in PMT order: video, AC3, PGS, then LPCM.
	Tracks []Track
}

// stream is one elementary stream of a clip: its PID, stream type and the
// payload of each of its PES packets.
type stream struct {
	pid        uint16
	streamType byte
	pes        [][]byte
}

// Build generates a clip holding H.264-like video, AC3, PGS and LPCM tracks,
// interleaved one PES packet per stream in turn, and the MKV tracks
// carrying the same content.
func Build(o Options) *Disc {
	rng := rand.New(rand.NewPCG(o.Seed, 0))
	nonZero := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(1 + rng.IntN(255))
		}
		return b
	}

	d := &Disc{}
	var streams []stream
	add := func(s stream, t Track) {
		streams = append(streams, s)
		d.Tracks = append(d.Tracks, t)
	}

	video := stream{pid: 0x1011, streamType: StreamH264}
	videoTrack := Track{Type: 1, Codec: "V_MPEG4/ISO/AVC"}
	for i := 0; i < o.VideoFrames; i++ {
		frame := append([]byte{0, 0, 0, 1, 0x65}, nonZero(1500+rng.IntN(6000))...)
		video.pes = append(video.pes, frame)
		videoTrack.Blocks = append(videoTrack.Blocks, frame)
	}
	add(video, videoTrack)

	pid := uint16(0x1100)
	for n := 0; n < o.AC3Tracks; n++ {
		s := stream{pid: pid, streamType: StreamAC3}
		t := Track{Type: 2, Codec: "A_AC3"}
		for i := 0; i < o.AC3Frames; i++ {
			frame := append([]byte{0x0B, 0x77}, nonZero(766)...)
			s.pes = append(s.pes, frame)
			t.Blocks = append(t.Blocks, frame)
		}
		add(s, t)
		pid++
	}

	pid = 0x1200
	for n := 0; n < o.PGSTracks; n++ {
		s := stream{pid: pid, streamType: StreamPGS}
		t := Track{Type: 0x11, Codec: "S_HDMV/PGS"}
		for i := 0; i < o.PGSSegments; i++ {
			size := 100 + rng.IntN(400)
			seg := append([]byte{0x16, byte(size >> 8), byte(size)}, nonZero(size)...)
			s.pes = append(s.pes, seg)
			t.Blocks = append(t.Blocks, seg)
		}
		add(s, t)
		pid++
	}

	pid = 0x1300
	for _, f := range o.LPCM {
		s, t := lpcmStream(f, o.LPCMFrames, nonZero)
		s.pid = pid
		add(s, t)
		pid++
	}

	d.Clip = m2ts(streams)
	return d
}

// lpcmStream returns an LPCM stream of frames PES packets in format f and
// the MKV track holding the same samples: little-endian, with the padding
// channel a disc adds to an odd channel count removed.
func lpcmStream(f LPCMFormat, frames int, nonZero func(int) []byte) (stream, Track) {
	channelCode := map[int]byte{1: 1, 2: 3, 3: 4, 4: 6, 5: 8, 6: 9, 7: 10, 8: 11}[f.Channels]
	bitsCode := map[int]byte{16: 1, 20: 2, 24: 3}[f.Bits]
	sampleSize := 2
	if f.Bits > 16 {
		sampleSize = 3
	}
	stored := f.Channels + f.Channels%2
	const samples = 240

	s := stream{streamType: StreamLPCM}
	t := Track{Type: 2, Codec: "A_PCM/INT/LIT", Channels: f.Channels, BitDepth: 8 * sampleSize}
	for i := 0; i < frames; i++ {
		data := nonZero(samples * stored * sampleSize)
		hdr := []byte{0, 0, channelCode<<4 | 1, bitsCode << 6}
		binary.BigEndian.PutUint16(hdr, uint16(len(data)))
		s.pes = append(s.pes, append(hdr, data...))

		var block []byte
		for off := 0; off < len(data); off += stored * sampleSize {
			for ch := 0; ch < f.Channels; ch++ {
				sample := data[off+ch*sampleSize : off+(ch+1)*sampleSize]
				for k := sampleSize - 1; k >= 0; k-- {
					block = append(block, sample[k])
				}
			}
		}
		t.Blocks = append(t.Blocks, block)
	}
	return s, t
}

// MenuClip returns a clip whose PMT lists only an interactive graphics
// stream, as a Blu-ray menu clip does.
func MenuClip(seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, 1))
	data := make([]byte, 3000)
	for i := range data {
		data[i] = byte(rng.IntN(256))
	}
	return m2ts([]stream{{pid: 0x1400, streamType: StreamIG, pes: [][]byte{data}}})
}

// WriteBDMV writes the clips as dir/BDMV/STREAM/00001.m2ts, 00002.m2ts, ...
// and returns their paths relative to dir.
func WriteBDMV(dir string, clips ...[]byte) ([]string, error) {
	streamDir := filepath.Join(dir, "BDMV", "STREAM")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		return nil, err
	}
	var rel []string
	for i, clip := range clips {
		name := fmt.Sprintf("%05d.m2ts", i+1)
		if err := os.WriteFile(filepath.Join(streamDir, name), clip, 0o644); err != nil {
			return nil, err
		}
		rel = append(rel, filepath.Join("BDMV", "STREAM", name))
	}
	return rel, nil
}

// m2ts returns a clip with a PAT, a PMT listing streams, and each stream's
// PES packets, one per stream in turn.
func m2ts(streams []stream) []byte {
	const pmtPID = 0x0100
	var out []byte
	out = append(out, packet(0, true, pat(pmtPID))...)
	out = append(out, packet(pmtPID, true, pmt(streams))...)
	for i := 0; ; i++ {
		more := false
		for _, s := range streams {
			if i >= len(s.pes) {
				continue
			}
			more = true
			pes := append([]byte{0, 0, 1, 0xBD, 0, 0, 0x80, 0x00, 0x00}, s.pes[i]...)
			if s.streamType == StreamH264 {
				pes[3] = 0xE0
			}
			for first := true; len(pes) > 0; first = false {
				n := min(len(pes), 184)
				out = append(out, packet(s.pid, first, pes[:n])...)
				pes = pes[n:]
			}
		}
		if !more {
			return out
		}
	}
}

// packet returns a 192-byte M2TS packet carrying payload (at most 184
// bytes), padded with adaptation field stuffing.
func packet(pid uint16, pusi bool, payload []byte) []byte {
	p := make([]byte, 192)
	ts := p[4:]
	ts[0] = 0x47
	ts[1] = byte(pid>>8) & 0x1F
	if pusi {
		ts[1] |= 0x40
	}
	ts[2] = byte(pid)
	ts[3] = 0x10
	off := 4
	if stuff := 184 - len(payload); stuff > 0 {
		ts[3] = 0x30
		ts[4] = byte(stuff - 1)
		if stuff > 1 {
			ts[5] = 0x00
			for i := 6; i < 4+stuff; i++ {
				ts[i] = 0xFF
			}
		}
		off += stuff
	}
	copy(ts[off:], payload)
	return p
}

func pat(pmtPID uint16) []byte {
	return section(0x00, 1, []byte{0x00, 0x01, 0xE0 | byte(pmtPID>>8), byte(pmtPID)})
}

func pmt(streams []stream) []byte {
	body := []byte{0xE0 | byte(streams[0].pid>>8), byte(streams[0].pid), 0xF0, 0x00}
	for _, s := range streams {
		body = append(body, s.streamType, 0xE0|byte(s.pid>>8), byte(s.pid), 0xF0, 0x00)
	}
	return section(0x02, 1, body)
}

// section returns a PSI section with a pointer field, for the start of a
// packet payload. The CRC is left zero; mkvdup does not check it.
func section(tableID byte, id uint16, body []byte) []byte {
	length := 5 + len(body) + 4
	s := []byte{0x00, tableID, 0xB0 | byte(length>>8), byte(length), byte(id >> 8), byte(id), 0xC1, 0x00, 0x00}
	s = append(s, body...)
	return append(s, 0, 0, 0, 0)
}

// MKV returns a Matroska file with the disc's tracks, numbered from 1,
// their blocks interleaved one per track in turn.
func (d *Disc) MKV() []byte {
	var tracks []byte
	for i, t := range d.Tracks {
		num := byte(i + 1)
		body := []byte{0xD7, 0x81, num, 0x73, 0xC5, 0x81, num, 0x83, 0x81, t.Type, 0x86}
		body = append(body, vint(uint64(len(t.Codec)))...)
		body = append(body, t.Codec...)
		if t.Channels > 0 {
			audio := []byte{0x9F, 0x81, byte(t.Channels), 0x62, 0x64, 0x81, byte(t.BitDepth)}
			body = append(body, element(0xE1, audio)...)
		}
		tracks = append(tracks, element(0xAE, body)...)
	}

	var segment []byte
	segment = append(segment, element(0x1654AE6B, tracks)...)

	type block struct {
		track byte
		data  []byte
	}
	var blocks []block
	for i := 0; ; i++ {
		more := false
		for n, t := range d.Tracks {
			if i < len(t.Blocks) {
				blocks = append(blocks, block{byte(n + 1), t.Blocks[i]})
				more = true
			}
		}
		if !more {
			break
		}
	}
	for start := 0; start < len(blocks); start += 64 {
		cluster := []byte{0xE7, 0x81, 0x00}
		for i, b := range blocks[start:min(start+64, len(blocks))] {
			sb := []byte{0x80 | b.track, 0, byte(i), 0x80}
			cluster = append(cluster, element(0xA3, append(sb, b.data...))...)
		}
		segment = append(segment, element(0x1F43B675, cluster)...)
	}

	ebml := element(0x1A45DFA3, []byte{
		0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81, 0x01, 0x42, 0xF2, 0x81, 0x04,
		0x42, 0xF3, 0x81, 0x08, 0x42, 0x82, 0x88, 'm', 'a', 't', 'r', 'o', 's', 'k', 'a',
		0x42, 0x87, 0x81, 0x04, 0x42, 0x85, 0x81, 0x02,
	})
	return append(ebml, element(0x18538067, segment)...)
}

func element(id uint32, body []byte) []byte {
	var b []byte
	switch {
	case id > 0xFFFFFF:
		b = binary.BigEndian.AppendUint32(b, id)
	case id > 0xFFFF:
		b = append(b, byte(id>>16), byte(id>>8), byte(id))
	case id > 0xFF:
		b = binary.BigEndian.AppendUint16(b, uint16(id))
	default:
		b = append(b, byte(id))
	}
	b = append(b, vint(uint64(len(body)))...)
	return append(b, body...)
}

// vint encodes an EBML size as 8 bytes, except for small values.
func vint(n uint64) []byte {
	if n < 0x7F {
		return []byte{0x80 | byte(n)}
	}
	b := binary.BigEndian.AppendUint64(nil, n)
	b[0] = 0x01
	return b
}
