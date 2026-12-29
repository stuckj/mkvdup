package source

import (
	"bytes"
	"testing"
)

// splitClip is a clip whose streams need splitting or filtering, with the
// elementary streams a parse should find in it.
type splitClip struct {
	data                 []byte
	truehd, ac3, dtsCore []byte
}

// longSplitClip returns a clip with MPEG-2 video that carries user_data, a
// TrueHD stream with an AC3 core and a DTS-HD stream with a DTS core. It is
// longer than two scan chunks, so units of the streams straddle chunks.
func longSplitClip() splitClip {
	const pmtPID = 0x0100
	pids := []uint16{0x1011, 0x1100, 0x1101}
	const rounds = 22000

	// Each round takes 5 packets of video and 2 of each audio stream. Unit
	// sizes are no multiple of a packet's payload.
	var clip splitClip
	var video, thd, dts []byte
	for i := 0; len(video) < rounds*5*184; i++ {
		video = append(video, 0, 0, 1, UserDataStartCode)
		video = append(video, bytes.Repeat([]byte{0x55}, 31)...)
		video = append(video, 0, 0, 1, 0x01)
		video = append(video, bytes.Repeat([]byte{byte(i%200 + 20)}, 1501)...)
	}
	for i := 0; len(thd) < rounds*2*184; i++ {
		core, au := makeAC3Frame(byte(i%100+20)), makeTrueHDMajorSyncUnit(334, 0x22)
		thd = append(append(thd, core...), au...)
		clip.ac3 = append(clip.ac3, core...)
		clip.truehd = append(clip.truehd, au...)
	}
	for i := 0; len(dts) < rounds*2*184; i++ {
		core := makeDTSCoreFrame(256, byte(i%60+2))
		dts = append(append(dts, core...), makeDTSHDExSSUnit(130+i%7, 0x33)...)
		clip.dtsCore = append(clip.dtsCore, core...)
	}

	es := [][]byte{video, thd, dts}
	clip.data = append(makeM2TSPacket(0, true, 1, 0, 0, makePATPayload(pmtPID)),
		makeM2TSPacket(pmtPID, true, 1, 0, 0, makePMTPayload(pids[0], 0x02, pids[1:], []byte{0x83, 0x86}))...)
	started := make([]bool, len(pids))
	for range rounds {
		for _, s := range []int{0, 0, 1, 2, 0, 0, 1, 2, 0} {
			n, payload := 184, es[s][:184]
			if !started[s] {
				n = 184 - 9
				payload = makePESStart(0xBD, 0, es[s][:n])
			}
			es[s] = es[s][n:]
			clip.data = append(clip.data, makeM2TSPacket(pids[s], !started[s], 1, 0, 0, payload)...)
			started[s] = true
		}
	}
	return clip
}

// TestParse_ReadsDataOnce checks that a parse is finished with the data when
// it reports completion: splitting TrueHD from AC3, extracting DTS cores and
// filtering user_data must not walk the clip again, unreported, afterwards.
func TestParse_ReadsDataOnce(t *testing.T) {
	clip := longSplitClip()
	want := NewMPEGTSParser(clip.data)
	if err := want.Parse(); err != nil {
		t.Fatal(err)
	}
	if n := len(want.AudioSubStreams()); n != 4 {
		t.Fatalf("got %d audio sub-streams, want 4 (TrueHD, DTS-HD and their cores)", n)
	}
	// TrueHD-only, DTS-HD (left whole), then the extracted cores.
	for id, es := range map[byte][]byte{0: clip.truehd, 2: clip.ac3, 3: clip.dtsCore} {
		// The clip ends mid-unit, so allow for the last unit.
		size := int(want.AudioSubStreamESSize(id))
		if size > len(es) || size < len(es)-1024 {
			t.Fatalf("sub-stream %d holds %d bytes, want about %d", id, size, len(es))
		}
		got, err := want.ReadAudioSubStreamData(id, 0, size)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, es[:size]) {
			t.Errorf("sub-stream %d does not hold the units written", id)
		}
	}

	parsers := map[string]func(data []byte) *MPEGTSParser{
		"contiguous": NewMPEGTSParser,
		"multi-region": func(data []byte) *MPEGTSParser {
			cut := len(data)/3 + 50 // mid-packet
			return NewMPEGTSParserMultiRegion(&multiRegionData{
				regions: []multiRegion{
					{data: data[:cut]},
					{data: data[cut:], logicalStart: int64(cut)},
				},
				totalSize: int64(len(data)),
			})
		},
	}
	for name, newParser := range parsers {
		t.Run(name, func(t *testing.T) {
			data := bytes.Clone(clip.data)
			p := newParser(data)
			done := false
			if err := p.ParseWithProgress(func(processed, total int64) {
				if processed == total && !done {
					done = true
					clear(data)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if !done {
				t.Fatal("completion was not reported")
			}
			compareParsed(t, p, want)
		})
	}
}

// compareParsed checks that got found the same streams and ranges as want.
func compareParsed(t *testing.T, got, want *MPEGTSParser) {
	t.Helper()
	if !equalRanges(collectRanges(got.VideoRangeList()), collectRanges(want.VideoRangeList())) {
		t.Errorf("video ranges differ: %d, want %d", len(collectRanges(got.VideoRangeList())), len(collectRanges(want.VideoRangeList())))
	}
	if !bytes.Equal(got.AudioSubStreams(), want.AudioSubStreams()) {
		t.Fatalf("audio sub-streams = %v, want %v", got.AudioSubStreams(), want.AudioSubStreams())
	}
	for _, id := range want.AudioSubStreams() {
		if got.SubStreamCodec(id) != want.SubStreamCodec(id) {
			t.Errorf("sub-stream %d: codec %v, want %v", id, got.SubStreamCodec(id), want.SubStreamCodec(id))
		}
		if g, w := collectRanges(got.AudioRangeList(id)), collectRanges(want.AudioRangeList(id)); !equalRanges(g, w) {
			t.Errorf("sub-stream %d: ranges differ: %d (%d bytes), want %d (%d bytes)",
				id, len(g), totalESSizeFromRanges(g), len(w), totalESSizeFromRanges(w))
		}
	}
}

func equalRanges(a, b []PESPayloadRange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
