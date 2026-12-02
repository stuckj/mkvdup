package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stuckj/mkvdup/internal/dedup"
	"github.com/stuckj/mkvdup/internal/source/dvdtest"
)

// createFromSynthetic dedups mkvPath against sourceDir through the same path
// as create and batch-create, including post-write verification.
func createFromSynthetic(t *testing.T, mkvPath, sourceDir, outDir string) *createResult {
	t.Helper()
	indexer, index, err := buildSourceIndex(sourceDir, "index")
	if err != nil {
		t.Fatalf("index %s: %v", sourceDir, err)
	}
	defer index.Close()
	out := filepath.Join(outDir, "out.mkvdup")
	r := createDedupWithIndex(mkvPath, sourceDir, out, "out.mkv", indexer, index, 1, 4, true, false)
	if r.Err != nil || r.VerifyErr != nil {
		t.Fatalf("create from %s: err=%v verify=%v", sourceDir, r.Err, r.VerifyErr)
	}
	return r
}

// A VIDEO_TS folder must dedup exactly as well as an ISO of the same disc:
// matching runs over the whole disc's streams, so VOB file boundaries cost
// nothing beyond 16-bit LPCM pairs that straddle one.
func TestCreate_VideoTSFolderEquivalentToISO(t *testing.T) {
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()

	for _, tt := range []struct {
		name string
		odd  bool
	}{{"even LPCM payloads", false}, {"odd LPCM payloads", true}} {
		t.Run(tt.name, func(t *testing.T) {
			disc := dvdtest.Build(dvdtest.Options{Seed: 11, VideoFrames: 80, AC3Frames: 300, LPCMBytes: 400_000, OddLPCMPayloads: tt.odd})
			root := t.TempDir()
			mkvPath := filepath.Join(root, "title.mkv")
			if err := os.WriteFile(mkvPath, disc.MKV(), 0o644); err != nil {
				t.Fatal(err)
			}
			isoDir := filepath.Join(root, "iso")
			if err := disc.WriteISO(isoDir, "disc.iso"); err != nil {
				t.Fatal(err)
			}
			folderDir := filepath.Join(root, "folder")
			n := len(disc.Packs) / 4
			vobs, err := disc.WriteVideoTS(folderDir, n, n, n)
			if err != nil {
				t.Fatal(err)
			}

			outISO, outFolder := filepath.Join(root, "out-iso"), filepath.Join(root, "out-folder")
			for _, d := range []string{outISO, outFolder} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			fromISO := createFromSynthetic(t, mkvPath, isoDir, outISO)
			fromFolder := createFromSynthetic(t, mkvPath, folderDir, outFolder)
			t.Logf("MKV %d bytes: matched %d from ISO, %d from folder", fromISO.MkvSize, fromISO.MatchedBytes, fromFolder.MatchedBytes)

			// All video and part of the audio match; equivalence is what matters.
			if fromISO.MatchedBytes < fromISO.MkvSize/2 {
				t.Fatalf("ISO matched only %d of %d bytes", fromISO.MatchedBytes, fromISO.MkvSize)
			}
			// Each LPCM pair straddling one of the three boundaries costs 2 bytes.
			if diff := fromISO.MatchedBytes - fromFolder.MatchedBytes; diff < 0 || diff > 6 || (!tt.odd && diff != 0) {
				t.Errorf("matched bytes: ISO %d, folder %d", fromISO.MatchedBytes, fromFolder.MatchedBytes)
			}

			// Matches crossing a VOB boundary are stored as one entry per file.
			if fromFolder.IndexEntries <= fromISO.IndexEntries {
				t.Errorf("entries: folder %d, ISO %d; expected matches split at VOB boundaries",
					fromFolder.IndexEntries, fromISO.IndexEntries)
			}

			r, err := dedup.NewReader(fromFolder.OutputPath, folderDir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var got []string
			for _, sf := range r.SourceFiles() {
				got = append(got, sf.RelativePath)
			}
			if len(got) != len(vobs) {
				t.Fatalf("dedup source files = %v, want %v", got, vobs)
			}
			for i := range got {
				if got[i] != vobs[i] {
					t.Errorf("source file %d = %s, want %s", i, got[i], vobs[i])
				}
			}
			if err := r.LoadSourceFiles(); err != nil {
				t.Fatal(err)
			}
			want, _ := os.ReadFile(mkvPath)
			buf := make([]byte, len(want))
			if _, err := r.ReadAt(buf, 0); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(buf, want) {
				t.Error("reconstruction from VIDEO_TS folder differs from the MKV")
			}
		})
	}
}
