// Package dvdtest builds synthetic DVD program streams, VIDEO_TS folders and
// matching MKV files for tests.
package dvdtest

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// PackSize is the size of a DVD MPEG-PS pack (one sector).
const PackSize = 2048

// Sub-stream IDs used by Build.
const (
	AC3SubStream  = 0x80
	LPCMSubStream = 0xA0
)

// Disc is a synthetic DVD program stream and the elementary streams it carries.
type Disc struct {
	Packs [][]byte // PackSize bytes each

	// MKV-side payloads: video frames without user_data, AC3 frames, and
	// 16-bit LPCM converted to little-endian.
	VideoFrames [][]byte
	AC3Frames   [][]byte
	LPCMFrames  [][]byte
}

// Options controls Build.
type Options struct {
	Seed        uint64
	VideoFrames int
	AC3Frames   int
	LPCMBytes   int
	// OddLPCMPayloads gives every LPCM PES an odd payload size, so LPCM
	// byte-swap pairs straddle PES packets and VOB file boundaries.
	OddLPCMPayloads bool
}

// Build generates a program stream holding MPEG-2-like video with user_data
// sections, one AC3 sub-stream and one 16-bit stereo LPCM sub-stream,
// interleaved one PES per pack.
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
	var videoES []byte
	for i := 0; i < o.VideoFrames; i++ {
		frame := append([]byte{0, 0, 1, 0x00}, nonZero(1500+rng.IntN(6000))...)
		frame = append(frame, 0, 0, 1, 0x01)
		frame = append(frame, nonZero(800+rng.IntN(3000))...)
		d.VideoFrames = append(d.VideoFrames, frame)
		videoES = append(videoES, frame...)
		if i%3 == 1 {
			// user_data runs to the next start code and is not in the MKV.
			videoES = append(videoES, 0, 0, 1, 0xB2)
			videoES = append(videoES, nonZero(40+rng.IntN(200))...)
		}
	}

	var ac3ES []byte
	for i := 0; i < o.AC3Frames; i++ {
		frame := append([]byte{0x0B, 0x77}, nonZero(766)...)
		d.AC3Frames = append(d.AC3Frames, frame)
		ac3ES = append(ac3ES, frame...)
	}

	lpcmES := nonZero(o.LPCMBytes &^ 1)
	le := make([]byte, len(lpcmES))
	for i := 0; i+1 < len(lpcmES); i += 2 {
		le[i], le[i+1] = lpcmES[i+1], lpcmES[i]
	}
	for off := 0; off < len(le); off += 1920 {
		d.LPCMFrames = append(d.LPCMFrames, le[off:min(off+1920, len(le))])
	}

	const capacity = PackSize - 14 - 9 // pack header, PES header without stuffing
	type stream struct {
		data   []byte
		header []byte // private stream 1 header
		pesID  byte
		stuff  int // PES header stuffing bytes
	}
	streams := []*stream{
		{data: videoES, pesID: 0xE0},
		{data: ac3ES, pesID: 0xBD, header: []byte{AC3SubStream, 1, 0, 1}},
		{data: lpcmES, pesID: 0xBD, header: []byte{LPCMSubStream, 1, 0, 1, 0x00, 0x01, 0x80}},
	}
	// LPCM payloads of 2016 bytes keep every PES start on the 8-byte grid the
	// matcher probes PCM packets at; 2017 bytes make them odd.
	streams[2].stuff = 2
	if o.OddLPCMPayloads {
		streams[2].stuff = 1
	}
	for turn := 0; ; turn++ {
		var s *stream
		// Video gets three packs for each audio pack.
		for k := 0; k < len(streams); k++ {
			c := streams[[]int{0, 0, 0, 1, 0, 0, 0, 2}[(turn+k)%8]]
			if len(c.data) > 0 {
				s = c
				break
			}
		}
		if s == nil {
			break
		}
		room := capacity - s.stuff - len(s.header)
		n := min(len(s.data), room)
		if pad := room - n; pad > 0 && pad < 6 {
			n -= 6 - pad
		}
		d.Packs = append(d.Packs, pack(s.pesID, s.stuff, s.header, s.data[:n]))
		s.data = s.data[n:]
	}
	return d
}

func pack(pesID byte, stuff int, header, payload []byte) []byte {
	b := make([]byte, 0, PackSize)
	b = append(b, 0, 0, 1, 0xBA, 0x44, 0, 4, 0, 4, 1, 0x01, 0x89, 0xC3, 0xF8)
	pesLen := 3 + stuff + len(header) + len(payload)
	b = append(b, 0, 0, 1, pesID)
	b = binary.BigEndian.AppendUint16(b, uint16(pesLen))
	b = append(b, 0x81, 0x00, byte(stuff))
	b = append(b, bytes.Repeat([]byte{0xFF}, stuff)...)
	b = append(b, header...)
	b = append(b, payload...)
	if pad := PackSize - len(b); pad > 0 {
		b = append(b, 0, 0, 1, 0xBE)
		b = binary.BigEndian.AppendUint16(b, uint16(pad-6))
		b = append(b, bytes.Repeat([]byte{0xFF}, pad-6)...)
	}
	return b
}

// Stream returns all packs as one program stream.
func (d *Disc) Stream() []byte {
	return bytes.Join(d.Packs, nil)
}

// Split cuts the packs into consecutive files of the given pack counts; the
// last file takes the remaining packs.
func (d *Disc) Split(packsPerFile ...int) [][]byte {
	var files [][]byte
	rest := d.Packs
	for _, n := range packsPerFile {
		n = min(n, len(rest))
		files = append(files, bytes.Join(rest[:n], nil))
		rest = rest[n:]
	}
	return append(files, bytes.Join(rest, nil))
}

// WriteISO writes the program stream as dir/name. mkvdup indexes a DVD ISO as
// one program stream, so no filesystem structure is needed.
func (d *Disc) WriteISO(dir, name string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), d.Stream(), 0o644)
}

// WriteVideoTS writes dir/VIDEO_TS with a placeholder VIDEO_TS.IFO and the
// program stream split into VTS_01_1.VOB, VTS_01_2.VOB, ... at the given pack
// counts. It returns the VOB paths relative to dir.
func (d *Disc) WriteVideoTS(dir string, packsPerFile ...int) ([]string, error) {
	vts := filepath.Join(dir, "VIDEO_TS")
	if err := os.MkdirAll(vts, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(vts, "VIDEO_TS.IFO"), []byte("DVDVIDEO-VMG"), 0o644); err != nil {
		return nil, err
	}
	var rel []string
	for i, data := range d.Split(packsPerFile...) {
		name := "VTS_01_" + string(rune('1'+i)) + ".VOB"
		if err := os.WriteFile(filepath.Join(vts, name), data, 0o644); err != nil {
			return nil, err
		}
		rel = append(rel, filepath.Join("VIDEO_TS", name))
	}
	return rel, nil
}

// MKV returns a Matroska file with an MPEG-2 video track (1), an AC3 track (2)
// and a little-endian PCM track (3) holding the disc's frames.
func (d *Disc) MKV() []byte {
	return d.MKVWithVideoCodec("V_MPEG2")
}

// MKVWithVideoCodec is MKV with the video track labelled with another codec
// ID, for codec mismatch checks.
func (d *Disc) MKVWithVideoCodec(videoCodec string) []byte {
	track := func(num, typ byte, codec string) []byte {
		body := []byte{0xD7, 0x81, num, 0x73, 0xC5, 0x81, num, 0x83, 0x81, typ, 0x86}
		body = append(body, vint(uint64(len(codec)))...)
		body = append(body, codec...)
		return element(0xAE, body)
	}
	var tracks []byte
	tracks = append(tracks, track(1, 1, videoCodec)...)
	tracks = append(tracks, track(2, 2, "A_AC3")...)
	tracks = append(tracks, track(3, 2, "A_PCM/INT/LIT")...)

	var segment []byte
	segment = append(segment, element(0x1654AE6B, tracks)...)

	type block struct {
		track byte
		data  []byte
	}
	var blocks []block
	v, a, l := 0, 0, 0
	for v < len(d.VideoFrames) || a < len(d.AC3Frames) || l < len(d.LPCMFrames) {
		if v < len(d.VideoFrames) {
			blocks = append(blocks, block{1, d.VideoFrames[v]})
			v++
		}
		for k := 0; k < 2 && a < len(d.AC3Frames); k++ {
			blocks = append(blocks, block{2, d.AC3Frames[a]})
			a++
		}
		if l < len(d.LPCMFrames) {
			blocks = append(blocks, block{3, d.LPCMFrames[l]})
			l++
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
