package source

import (
	"math/rand/v2"
	"testing"

	"github.com/stuckj/mkvdup/internal/source/dvdtest"
)

// createVideoDataWithStartCodes creates test data with video start codes (00 00 01 XX)
// at regular intervals for benchmarking.
func createVideoDataWithStartCodes(size int, startCodeInterval int) []byte {
	data := make([]byte, size)
	// Fill with random-ish data that won't accidentally create start codes
	rng := rand.New(rand.NewPCG(42, 0))
	for i := range data {
		// Avoid 0x00 to prevent accidental start codes
		data[i] = byte(rng.IntN(255)) + 1
	}

	// Insert start codes at regular intervals
	for i := 0; i+4 <= size; i += startCodeInterval {
		data[i] = 0x00
		data[i+1] = 0x00
		data[i+2] = 0x01
		data[i+3] = 0xE0 // Video stream ID
	}

	return data
}

// createAudioDataWithSyncPoints creates test data with AC3 sync patterns (0B 77)
// at regular intervals for benchmarking.
func createAudioDataWithSyncPoints(size int, syncInterval int) []byte {
	data := make([]byte, size)
	// Fill with random-ish data that won't accidentally create sync patterns
	rng := rand.New(rand.NewPCG(42, 0))
	for i := range data {
		// Avoid sync pattern bytes
		b := byte(rng.IntN(256))
		if b == 0x0B || b == 0x77 || b == 0xFF || b == 0x7F {
			b = 0x42
		}
		data[i] = b
	}

	// Insert AC3 sync patterns at regular intervals
	for i := 0; i+2 <= size; i += syncInterval {
		data[i] = 0x0B
		data[i+1] = 0x77
	}

	return data
}

// BenchmarkFindVideoStartCodes_Large benchmarks video start code detection with larger data.
// Complements the existing 1MB benchmark in video_test.go with a 10MB test.
func BenchmarkFindVideoStartCodes_Large(b *testing.B) {
	// 10MB of data with start codes every 2KB (5120 start codes)
	data := createVideoDataWithStartCodes(10*1024*1024, 2048)

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))

	for b.Loop() {
		offsets := FindVideoStartCodes(data)
		if len(offsets) == 0 {
			b.Fatal("expected to find start codes")
		}
	}
}

// BenchmarkFindAudioSyncPoints_Large benchmarks audio sync point detection with larger data.
// Complements the existing 1MB benchmark in audio_test.go with a 10MB test.
func BenchmarkFindAudioSyncPoints_Large(b *testing.B) {
	// 10MB of data with sync points every 2KB (5120 sync points)
	data := createAudioDataWithSyncPoints(10*1024*1024, 2048)

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))

	for b.Loop() {
		offsets := FindAudioSyncPoints(data)
		if len(offsets) == 0 {
			b.Fatal("expected to find sync points")
		}
	}
}

// BenchmarkFindAllSyncPoints_Large benchmarks combined sync point detection with larger data.
func BenchmarkFindAllSyncPoints_Large(b *testing.B) {
	// Create data with both video start codes and audio sync points
	// 10MB with mixed patterns every 4KB
	size := 10 * 1024 * 1024
	data := make([]byte, size)
	rng := rand.New(rand.NewPCG(42, 0))
	for i := range data {
		randomByte := byte(rng.IntN(256))
		if randomByte == 0x00 || randomByte == 0x01 || randomByte == 0x0B || randomByte == 0x77 || randomByte == 0xFF {
			randomByte = 0x42
		}
		data[i] = randomByte
	}

	// Insert alternating video and audio sync points
	for i := 0; i+4 <= size; i += 4096 {
		if (i/4096)%2 == 0 {
			// Video start code
			data[i] = 0x00
			data[i+1] = 0x00
			data[i+2] = 0x01
			data[i+3] = 0xE0
		} else {
			// AC3 sync
			data[i] = 0x0B
			data[i+1] = 0x77
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))

	for b.Loop() {
		offsets := FindAllSyncPoints(data)
		if len(offsets) == 0 {
			b.Fatal("expected to find sync points")
		}
	}
}

// BenchmarkHintedByteRead measures the matcher's per-byte read path, reading
// each stream sequentially through a single-file parser and through a vobSet
// of four files over the same disc. The two should cost about the same.
func BenchmarkHintedByteRead(b *testing.B) {
	disc := dvdtest.Build(dvdtest.Options{Seed: 8, VideoFrames: 2000, AC3Frames: 4000, LPCMBytes: 4_000_000})
	whole := NewMPEGPSParser(disc.Stream())
	if err := whole.Parse(); err != nil {
		b.Fatal(err)
	}
	n := len(disc.Packs) / 4
	var parts []*MPEGPSParser
	for _, f := range disc.Split(n, n, n) {
		p := NewMPEGPSParser(f)
		if err := p.Parse(); err != nil {
			b.Fatal(err)
		}
		parts = append(parts, p)
	}
	set := newVOBSet(parts)

	type hinted interface {
		ReadESByteWithHint(esOffset int64, isVideo bool, rangeHint int) (byte, int, bool)
		ReadAudioByteWithHint(subStreamID byte, esOffset int64, rangeHint int) (byte, int, bool)
	}
	readers := []struct {
		name string
		r    hinted
	}{{"parser", whole}, {"vobset", set}}
	streams := []struct {
		name string
		id   byte
		size int64
	}{
		{"video", 0, whole.TotalESSize(true)},
		{"ac3", dvdtest.AC3SubStream, whole.AudioSubStreamESSize(dvdtest.AC3SubStream)},
		{"lpcm", dvdtest.LPCMSubStream, whole.AudioSubStreamESSize(dvdtest.LPCMSubStream) &^ 1},
	}
	for _, st := range streams {
		for _, rd := range readers {
			b.Run(st.name+"/"+rd.name, func(b *testing.B) {
				hint := -1
				var ok bool
				for i := 0; i < b.N; i++ {
					off := int64(i) % st.size
					if st.name == "video" {
						_, hint, ok = rd.r.ReadESByteWithHint(off, true, hint)
					} else {
						_, hint, ok = rd.r.ReadAudioByteWithHint(st.id, off, hint)
					}
					if !ok {
						b.Fatalf("read at %d failed", off)
					}
				}
			})
		}
	}
}

// BenchmarkESRead measures the short reads the matcher makes to verify each
// candidate match, at random offsets, through a single-file parser and
// through a vobSet of four files over the same disc.
func BenchmarkESRead(b *testing.B) {
	disc := dvdtest.Build(dvdtest.Options{Seed: 8, VideoFrames: 2000, AC3Frames: 4000, LPCMBytes: 4_000_000})
	whole := NewMPEGPSParser(disc.Stream())
	if err := whole.Parse(); err != nil {
		b.Fatal(err)
	}
	n := len(disc.Packs) / 4
	var parts []*MPEGPSParser
	for _, f := range disc.Split(n, n, n) {
		p := NewMPEGPSParser(f)
		if err := p.Parse(); err != nil {
			b.Fatal(err)
		}
		parts = append(parts, p)
	}
	set := newVOBSet(parts)

	type esReader interface {
		ReadESData(esOffset int64, size int, isVideo bool) ([]byte, error)
		ReadAudioSubStreamData(subStreamID byte, esOffset int64, size int) ([]byte, error)
	}
	const readLen = 64
	rng := rand.New(rand.NewPCG(3, 4))
	videoOffs := make([]int64, 4096)
	audioOffs := make([]int64, 4096)
	for i := range videoOffs {
		videoOffs[i] = rng.Int64N(whole.TotalESSize(true) - readLen)
		audioOffs[i] = rng.Int64N(whole.AudioSubStreamESSize(dvdtest.AC3SubStream) - readLen)
	}
	for _, rd := range []struct {
		name string
		r    esReader
	}{{"parser", whole}, {"vobset", set}} {
		b.Run("video/"+rd.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := rd.r.ReadESData(videoOffs[i%len(videoOffs)], readLen, true); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("ac3/"+rd.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := rd.r.ReadAudioSubStreamData(dvdtest.AC3SubStream, audioOffs[i%len(audioOffs)], readLen); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
