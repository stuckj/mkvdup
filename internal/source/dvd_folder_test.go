package source

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stuckj/mkvdup/internal/security"
	"github.com/stuckj/mkvdup/internal/source/dvdtest"
)

func writeFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetectType_VideoTSFolder(t *testing.T) {
	tests := []struct {
		name  string
		files map[string][]byte
		want  []string // EnumerateMediaFiles result
	}{
		{
			name: "VIDEO_TS subdirectory",
			files: map[string][]byte{
				"VIDEO_TS/VIDEO_TS.IFO": []byte("x"),
				"VIDEO_TS/VIDEO_TS.VOB": []byte("menu"),
				"VIDEO_TS/VTS_01_0.IFO": []byte("x"),
				"VIDEO_TS/VTS_01_0.VOB": {},
				"VIDEO_TS/VTS_01_2.VOB": []byte("b"),
				"VIDEO_TS/VTS_01_1.VOB": []byte("a"),
				"VIDEO_TS/VTS_02_1.VOB": []byte("c"),
				"VIDEO_TS/VTS_01_0.BUP": []byte("x"),
			},
			want: []string{"VIDEO_TS/VIDEO_TS.VOB", "VIDEO_TS/VTS_01_1.VOB", "VIDEO_TS/VTS_01_2.VOB", "VIDEO_TS/VTS_02_1.VOB"},
		},
		{
			name: "source dir is VIDEO_TS itself",
			files: map[string][]byte{
				"VIDEO_TS.IFO": []byte("x"),
				"VTS_01_1.VOB": []byte("a"),
			},
			want: []string{"VTS_01_1.VOB"},
		},
		{
			name: "lowercase names",
			files: map[string][]byte{
				"video_ts/video_ts.ifo": []byte("x"),
				"video_ts/vts_01_1.vob": []byte("a"),
			},
			want: []string{"video_ts/vts_01_1.vob"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, tt.files)
			typ, err := DetectType(dir)
			if err != nil || typ != TypeDVD {
				t.Fatalf("DetectType = %v, %v; want DVD", typ, err)
			}
			files, err := EnumerateMediaFiles(dir, TypeDVD)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(files, tt.want) {
				t.Errorf("EnumerateMediaFiles = %v, want %v", files, tt.want)
			}
		})
	}
}

func TestDetectType_VideoTSWithoutIFOIsUnknown(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"VIDEO_TS/VTS_01_1.VOB": []byte("a")})
	if _, err := DetectType(dir); err != ErrUnknownSourceType {
		t.Errorf("DetectType error = %v, want ErrUnknownSourceType", err)
	}
}

func TestDetectType_MixedLayoutsRejected(t *testing.T) {
	dvdISO := make([]byte, 64)
	tests := []struct {
		name  string
		files map[string][]byte
		want  []string // layout names the error must mention
	}{
		{
			name:  "ISO and BDMV folder",
			files: map[string][]byte{"disc.iso": dvdISO, "BDMV/STREAM/00001.m2ts": []byte("x")},
			want:  []string{"DVD ISO", "BDMV folder"},
		},
		{
			name:  "ISO and VIDEO_TS folder",
			files: map[string][]byte{"disc.iso": dvdISO, "VIDEO_TS/VIDEO_TS.IFO": []byte("x")},
			want:  []string{"DVD ISO", "VIDEO_TS folder"},
		},
		{
			name:  "BDMV and VIDEO_TS folders",
			files: map[string][]byte{"BDMV/STREAM/00001.m2ts": []byte("x"), "VIDEO_TS/VIDEO_TS.IFO": []byte("x")},
			want:  []string{"BDMV folder", "VIDEO_TS folder"},
		},
		{
			name:  "DVD ISO and Blu-ray ISO",
			files: map[string][]byte{"dvd/dvd.iso": dvdISO, "bluray.iso": buildTestBlurayISO(make([]byte, 192))},
			want:  []string{"DVD ISO", "Blu-ray ISO"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, tt.files)
			_, err := DetectType(dir)
			if !errors.Is(err, ErrMixedSourceLayouts) {
				t.Fatalf("DetectType error = %v, want ErrMixedSourceLayouts", err)
			}
			for _, name := range tt.want {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not mention %s", err, name)
				}
			}
			if _, err := NewIndexer(dir, DefaultWindowSize); !errors.Is(err, ErrMixedSourceLayouts) {
				t.Errorf("NewIndexer error = %v, want ErrMixedSourceLayouts", err)
			}
		})
	}
}

// Several ISOs of the same kind remain one source, as before.
func TestDetectType_SeveralDVDISOs(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"a.iso": make([]byte, 64), "b.iso": make([]byte, 64)})
	if typ, err := DetectType(dir); err != nil || typ != TypeDVD {
		t.Errorf("DetectType = %v, %v; want DVD", typ, err)
	}
}

func TestDetectSourceCodecsFromDir_VideoTSFolderIFO(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{
		"VIDEO_TS/VIDEO_TS.IFO": []byte("x"),
		"VIDEO_TS/VTS_01_0.IFO": buildTestIFO(1, [][2]byte{{0, 5}}),
		"VIDEO_TS/VTS_02_0.IFO": buildTestIFO(1, [][2]byte{{4, 1}}),
		"VIDEO_TS/VTS_01_1.VOB": []byte("not scanned"),
	})
	codecs, err := DetectSourceCodecsFromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(codecs.VideoCodecs, []CodecType{CodecMPEG2Video}) ||
		!slices.Contains(codecs.AudioCodecs, CodecAC3Audio) || !slices.Contains(codecs.AudioCodecs, CodecLPCMAudio) {
		t.Errorf("codecs = %+v", codecs)
	}
}

func TestDetectSourceCodecsFromDir_VideoTSFolderVOBFallback(t *testing.T) {
	disc := dvdtest.Build(dvdtest.Options{Seed: 3, VideoFrames: 20, AC3Frames: 40, LPCMBytes: 50_000})
	dir := t.TempDir()
	if _, err := disc.WriteVideoTS(dir); err != nil {
		t.Fatal(err)
	}
	// An unparseable IFO forces the VOB scan.
	writeFiles(t, dir, map[string][]byte{"VIDEO_TS/VTS_01_0.IFO": []byte("short")})
	codecs, err := DetectSourceCodecsFromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(codecs.AudioCodecs, CodecAC3Audio) {
		t.Errorf("codecs = %+v", codecs)
	}
}

// A symlinked VIDEO_TS directory or VOB file counts like a real one, as
// symlinked ISOs and BDMV folders already do. The links point outside the
// source directory, which root may not use (see
// TestEnumerateMediaFiles_ConfinementAsRoot), so this runs as non-root.
func TestDetectType_SymlinkedVideoTS(t *testing.T) {
	oldEuid := security.Geteuid
	defer func() { security.Geteuid = oldEuid }()
	security.Geteuid = func() int { return 1000 }

	real := t.TempDir()
	writeFiles(t, real, map[string][]byte{
		"VIDEO_TS/VIDEO_TS.IFO":  []byte("x"),
		"VIDEO_TS/VTS_01_1.VOB":  []byte("title"),
		"elsewhere/VTS_01_2.VOB": []byte("second part"),
		"elsewhere/empty.VOB":    {},
	})
	if err := os.Symlink(filepath.Join(real, "elsewhere", "VTS_01_2.VOB"), filepath.Join(real, "VIDEO_TS", "VTS_01_2.VOB")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "elsewhere", "empty.VOB"), filepath.Join(real, "VIDEO_TS", "VTS_01_3.VOB")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(real, "VIDEO_TS"), filepath.Join(dir, "VIDEO_TS")); err != nil {
		t.Fatal(err)
	}
	if typ, err := DetectType(dir); err != nil || typ != TypeDVD {
		t.Fatalf("DetectType = %v, %v; want DVD", typ, err)
	}
	files, err := EnumerateMediaFiles(dir, TypeDVD)
	if err != nil {
		t.Fatal(err)
	}
	// The symlink to an empty file is skipped like an empty file.
	if want := []string{"VIDEO_TS/VTS_01_1.VOB", "VIDEO_TS/VTS_01_2.VOB"}; !slices.Equal(files, want) {
		t.Errorf("EnumerateMediaFiles = %v, want %v", files, want)
	}

	// Beside an ISO, the symlinked folder makes the directory mixed.
	writeFiles(t, dir, map[string][]byte{"disc.iso": make([]byte, 64)})
	if _, err := DetectType(dir); !errors.Is(err, ErrMixedSourceLayouts) {
		t.Errorf("DetectType error = %v, want ErrMixedSourceLayouts", err)
	}
}

// As root, a source file that resolves outside the source directory is
// rejected when the source is enumerated, before any indexing, since the
// reader would refuse it at verification. Symlinks that stay inside the
// directory are fine, and non-root use is unrestricted.
func TestEnumerateMediaFiles_ConfinementAsRoot(t *testing.T) {
	outside := t.TempDir()
	writeFiles(t, outside, map[string][]byte{
		"disc.iso":              make([]byte, 64),
		"VIDEO_TS/VIDEO_TS.IFO": []byte("x"),
		"VIDEO_TS/VTS_01_1.VOB": []byte("title"),
	})
	isoLink := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "disc.iso"), filepath.Join(isoLink, "disc.iso")); err != nil {
		t.Fatal(err)
	}
	vtsLink := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "VIDEO_TS"), filepath.Join(vtsLink, "VIDEO_TS")); err != nil {
		t.Fatal(err)
	}
	inside := t.TempDir()
	writeFiles(t, inside, map[string][]byte{"store/disc.iso": make([]byte, 64)})
	if err := os.Symlink(filepath.Join(inside, "store", "disc.iso"), filepath.Join(inside, "disc.iso")); err != nil {
		t.Fatal(err)
	}

	enumerate := func(dir string) error {
		typ, err := DetectType(dir)
		if err != nil {
			return err
		}
		_, err = EnumerateMediaFiles(dir, typ)
		return err
	}
	oldEuid := security.Geteuid
	defer func() { security.Geteuid = oldEuid }()

	security.Geteuid = func() int { return 0 }
	for name, dir := range map[string]string{"ISO symlink": isoLink, "VIDEO_TS symlink": vtsLink} {
		err := enumerate(dir)
		if err == nil || !strings.Contains(err.Error(), "escapes source dir") {
			t.Errorf("%s as root: error = %v, want a confinement error", name, err)
		}
		ix, err := NewIndexer(dir, DefaultWindowSize)
		if err != nil {
			t.Fatal(err)
		}
		if err := ix.Build(nil); err == nil || !strings.Contains(err.Error(), "escapes source dir") {
			t.Errorf("%s as root: Build error = %v, want a confinement error", name, err)
		}
	}
	if err := enumerate(inside); err != nil {
		t.Errorf("symlink inside the source dir as root: %v", err)
	}

	security.Geteuid = func() int { return 1000 }
	for name, dir := range map[string]string{"ISO symlink": isoLink, "VIDEO_TS symlink": vtsLink} {
		if err := enumerate(dir); err != nil {
			t.Errorf("%s as non-root: %v", name, err)
		}
	}
}
