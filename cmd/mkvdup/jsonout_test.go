package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuckj/mkvdup/internal/source"
	"github.com/stuckj/mkvdup/internal/source/dvdtest"
)

// withJSON runs f in --json mode and returns what it wrote to stdout and
// stderr. Both pipes are drained while f runs.
func withJSON(t *testing.T, f func()) (stdout, stderr string) {
	t.Helper()
	oldJSON, oldQuiet, oldProgress := jsonOutput, quiet, showProgress
	jsonOutput, quiet, showProgress = true, false, false
	defer func() { jsonOutput, quiet, showProgress = oldJSON, oldQuiet, oldProgress }()

	capture := func(target **os.File) (func() string, func()) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := *target
		*target = w
		done := make(chan []byte)
		go func() {
			b, _ := io.ReadAll(r)
			done <- b
		}()
		restore := func() { *target = old }
		return func() string { w.Close(); return string(<-done) }, restore
	}
	readOut, restoreOut := capture(&os.Stdout)
	readErr, restoreErr := capture(&os.Stderr)
	f()
	restoreOut()
	restoreErr()
	return readOut(), readErr()
}

// decodeJSON requires stdout to hold exactly one JSON document.
func decodeJSON(t *testing.T, stdout string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not the expected JSON document: %v\n%s", err, stdout)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout holds more than one JSON document:\n%s", stdout)
	}
}

// syntheticDedup builds a VIDEO_TS folder and an MKV from a synthetic disc
// and dedups it, returning the MKV path, source dir and dedup path.
func syntheticDedup(t *testing.T, root string) (mkvPath, sourceDir, dedupPath string) {
	t.Helper()
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()

	disc := dvdtest.Build(dvdtest.Options{Seed: 5, VideoFrames: 30, AC3Frames: 80, LPCMBytes: 60_000})
	mkvPath = filepath.Join(root, "title.mkv")
	if err := os.WriteFile(mkvPath, disc.MKV(), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceDir = filepath.Join(root, "disc")
	n := len(disc.Packs) / 2
	if _, err := disc.WriteVideoTS(sourceDir, n); err != nil {
		t.Fatal(err)
	}
	r := createFromSynthetic(t, mkvPath, sourceDir, root)
	return mkvPath, sourceDir, r.OutputPath
}

func TestStatsJSON(t *testing.T) {
	root := t.TempDir()
	mkvPath, sourceDir, dedupPath := syntheticDedup(t, root)
	mkvInfo, _ := os.Stat(mkvPath)
	dedupInfo, _ := os.Stat(dedupPath)

	goodCfg := dedupPath + ".yaml"
	badCfg := filepath.Join(root, "bad.yaml")
	writeTestYAML(t, badCfg, "name: [unclosed\n")

	stdout, stderr := withJSON(t, func() {
		if err := showStats([]string{goodCfg, badCfg}, false); err != nil {
			t.Errorf("showStats: %v", err)
		}
	})
	var got statsJSON
	decodeJSON(t, stdout, &got)

	if got.SchemaVersion != jsonSchemaVersion || got.Command != "stats" || len(got.Files) != 2 {
		t.Fatalf("report = %+v", got)
	}
	f := got.Files[0]
	want := statsFileJSON{
		Name: "out.mkv", Config: goodCfg, DedupFile: dedupPath, SourceDir: sourceDir,
		SourceType: "DVD", SourceFiles: 2, IndexEntries: f.IndexEntries,
		MKVSize: mkvInfo.Size(), DedupSize: dedupInfo.Size(),
		SavingsBytes:   mkvInfo.Size() - dedupInfo.Size(),
		SavingsPercent: savingsPercent(mkvInfo.Size(), dedupInfo.Size()),
	}
	if f != want || f.IndexEntries == 0 {
		t.Errorf("file = %+v\nwant %+v", f, want)
	}
	if bad := got.Files[1]; bad.Config != badCfg || !strings.Contains(bad.Error, "load config") {
		t.Errorf("bad config entry = %+v", bad)
	}
	if got.Totals != (statsTotalsJSON{Files: 1, Failed: 1, MKVSize: want.MKVSize, DedupSize: want.DedupSize,
		SavingsBytes: want.SavingsBytes, SavingsPercent: want.SavingsPercent, UniqueSources: 1}) {
		t.Errorf("totals = %+v", got.Totals)
	}
	if !strings.Contains(stderr, "Failed to load config") {
		t.Errorf("stderr = %q", stderr)
	}
}

// When no config loads, the document still lists each failure.
func TestStatsJSON_AllConfigsFail(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	writeTestYAML(t, bad, "dedup_file: /nonexistent.mkvdup\n")
	stdout, _ := withJSON(t, func() {
		if err := showStats([]string{bad}, false); err != nil {
			t.Errorf("showStats: %v", err)
		}
	})
	var got statsJSON
	decodeJSON(t, stdout, &got)
	if len(got.Files) != 1 || got.Files[0].Error == "" || got.Totals.Files != 0 || got.Totals.Failed != 1 {
		t.Errorf("report = %+v", got)
	}
}

func TestInfoJSON(t *testing.T) {
	root := t.TempDir()
	mkvPath, _, dedupPath := syntheticDedup(t, root)
	mkvInfo, _ := os.Stat(mkvPath)

	stdout, stderr := withJSON(t, func() {
		if err := showInfo(dedupPath, false); err != nil {
			t.Errorf("showInfo: %v", err)
		}
	})
	if stderr != "" {
		t.Errorf("stderr = %q", stderr)
	}
	var got infoJSON
	decodeJSON(t, stdout, &got)
	if got.Command != "info" || got.DedupFile != dedupPath || got.MKVSize != mkvInfo.Size() ||
		got.SourceType != "DVD" || got.SourceFiles != 2 || len(got.Files) != 2 ||
		len(got.MKVChecksum) != 16 || got.DedupSize == 0 || got.CreatorVersion == "" {
		t.Errorf("report = %+v", got)
	}
	for i, f := range got.Files {
		if f.Path != filepath.Join("VIDEO_TS", fmt.Sprintf("VTS_01_%d.VOB", i+1)) || f.Used == nil || !*f.Used {
			t.Errorf("source file %d = %+v", i, f)
		}
	}
}

func TestCheckJSON(t *testing.T) {
	root := t.TempDir()
	_, sourceDir, dedupPath := syntheticDedup(t, root)

	stdout, stderr := withJSON(t, func() {
		if err := checkDedup(dedupPath, sourceDir, true); err != nil {
			t.Errorf("checkDedup: %v", err)
		}
	})
	var got checkJSON
	decodeJSON(t, stdout, &got)
	if got.Status != "passed" || got.Integrity != "ok" || !got.SourceChecksums || got.Errors != 0 || len(got.Files) != 2 {
		t.Errorf("report = %+v", got)
	}
	for _, f := range got.Files {
		if f.Status != "ok" || f.Checksum != "ok" {
			t.Errorf("source file = %+v", f)
		}
	}
	if !strings.Contains(stderr, "Check PASSED") {
		t.Errorf("progress text not on stderr: %q", stderr)
	}

	// One VOB truncated, one removed.
	vob1 := filepath.Join(sourceDir, "VIDEO_TS", "VTS_01_1.VOB")
	if err := os.Truncate(vob1, 10); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(sourceDir, "VIDEO_TS", "VTS_01_2.VOB")); err != nil {
		t.Fatal(err)
	}
	stdout, _ = withJSON(t, func() {
		if err := checkDedup(dedupPath, sourceDir, true); err == nil {
			t.Error("checkDedup passed with broken sources")
		}
	})
	got = checkJSON{}
	decodeJSON(t, stdout, &got)
	if got.Status != "failed" || got.Errors != 2 || got.Error == "" {
		t.Fatalf("report = %+v", got)
	}
	if f := got.Files[0]; f.Status != "size_mismatch" || f.ActualSize == nil || *f.ActualSize != 10 || f.Checksum != "not_checked" {
		t.Errorf("truncated file = %+v", f)
	}
	if f := got.Files[1]; f.Status != "missing" || f.Error == "" {
		t.Errorf("removed file = %+v", f)
	}
}

func TestCheckJSON_UnreadableDedup(t *testing.T) {
	bogus := filepath.Join(t.TempDir(), "x.mkvdup")
	if err := os.WriteFile(bogus, []byte("not a dedup file"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _ := withJSON(t, func() {
		if err := checkDedup(bogus, t.TempDir(), false); err == nil {
			t.Error("checkDedup passed")
		}
	})
	var got checkJSON
	decodeJSON(t, stdout, &got)
	if got.Status != "failed" || got.Integrity != "not_checked" || got.Error == "" {
		t.Errorf("report = %+v", got)
	}
}

func TestVerifyJSON(t *testing.T) {
	root := t.TempDir()
	mkvPath, sourceDir, dedupPath := syntheticDedup(t, root)

	stdout, stderr := withJSON(t, func() {
		if err := verifyDedup(dedupPath, sourceDir, mkvPath); err != nil {
			t.Errorf("verifyDedup: %v", err)
		}
	})
	var got verifyJSON
	decodeJSON(t, stdout, &got)
	if got != (verifyJSON{SchemaVersion: jsonSchemaVersion, Command: "verify", DedupFile: dedupPath,
		SourceDir: sourceDir, MKV: mkvPath, Status: "passed"}) {
		t.Errorf("report = %+v", got)
	}
	if !strings.Contains(stderr, "Verification PASSED") {
		t.Errorf("progress text not on stderr: %q", stderr)
	}

	// A changed byte in a copy of the MKV is reported with its offset.
	data, _ := os.ReadFile(mkvPath)
	data[5000] ^= 0xFF
	changed := filepath.Join(root, "changed.mkv")
	if err := os.WriteFile(changed, data, 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _ = withJSON(t, func() {
		var mm *mismatchError
		if err := verifyDedup(dedupPath, sourceDir, changed); !errors.As(err, &mm) {
			t.Errorf("verifyDedup error = %v, want a mismatch", err)
		}
	})
	got = verifyJSON{}
	decodeJSON(t, stdout, &got)
	if got.Status != "failed" || got.MismatchOffset == nil || *got.MismatchOffset != 5000 ||
		got.Error != "data mismatch at offset 5000" {
		t.Errorf("report = %+v", got)
	}
}

func TestBatchCreateJSON(t *testing.T) {
	root := t.TempDir()
	disc := dvdtest.Build(dvdtest.Options{Seed: 9, VideoFrames: 30, AC3Frames: 80, LPCMBytes: 60_000})
	sourceDir := filepath.Join(root, "disc")
	if _, err := disc.WriteVideoTS(sourceDir, len(disc.Packs)/2); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("ok.mkv", disc.MKV())
	verifyMKV := write("verify.mkv", disc.MKV())
	write("cached.mkv", disc.MKV())
	write("cached.mkvdup", []byte("pre-existing output"))
	write("avc.mkv", disc.MKVWithVideoCodec("V_MPEG4/ISO/AVC"))
	write("broken.mkv", []byte("not a matroska file"))

	manifest := filepath.Join(root, "batch.yaml")
	writeTestYAML(t, manifest, fmt.Sprintf(`source_dir: %s
files:
  - {mkv: ok.mkv, output: ok.mkvdup, name: Movies/ok.mkv}
  - {mkv: verify.mkv, output: verify.mkvdup}
  - {mkv: cached.mkv, output: cached.mkvdup}
  - {mkv: avc.mkv, output: avc.mkvdup}
  - {mkv: broken.mkv, output: broken.mkvdup}
  - {mkv: ok.mkv, output: elsewhere.mkvdup, source_dir: %s}
`, sourceDir, filepath.Join(root, "missing-source")))

	oldVerify := verifyReconstructionFunc
	verifyReconstructionFunc = func(dedupPath, sourceDir, mkvPath string, index *source.Index, prefix string) error {
		if mkvPath == verifyMKV {
			return &mismatchError{Offset: 7, What: "data"}
		}
		return oldVerify(dedupPath, sourceDir, mkvPath, index, prefix)
	}
	defer func() { verifyReconstructionFunc = oldVerify }()

	reportPath := filepath.Join(root, "report.json")
	stdout, stderr := withJSON(t, func() {
		if err := createBatch(manifest, 75, true, reportPath); err != nil {
			t.Errorf("createBatch: %v", err)
		}
	})
	var got batchJSON
	decodeJSON(t, stdout, &got)
	fileReport, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSpace(fileReport), bytes.TrimSpace([]byte(stdout))) {
		t.Error("--report-json file differs from --json output")
	}
	if !strings.Contains(stderr, "=== Batch Results ===") {
		t.Errorf("summary not on stderr: %q", stderr)
	}

	if got.Command != "batch-create" || got.Manifest != manifest || len(got.Files) != 6 {
		t.Fatalf("report = %+v", got)
	}
	type summary struct{ status, verification, output string }
	want := []summary{
		{"ok", "passed", filepath.Join(root, "ok.mkvdup")},
		{"verify-failed", "failed", filepath.Join(root, "verify.mkvdup.failed")},
		{"cached", "not_run", filepath.Join(root, "cached.mkvdup")},
		{"skipped-codec-mismatch", "not_run", filepath.Join(root, "avc.mkvdup")},
		{"failed", "not_run", filepath.Join(root, "broken.mkvdup")},
		{"failed", "not_run", filepath.Join(root, "elsewhere.mkvdup")},
	}
	for i, w := range want {
		f := got.Files[i]
		if (summary{f.Status, f.Verification, f.Output}) != w {
			t.Errorf("file %d: status %s, verification %s, output %s; want %+v", i, f.Status, f.Verification, f.Output, w)
		}
	}

	ok := got.Files[0]
	if ok.Name != "Movies/ok.mkv" || ok.SourceDir != sourceDir || ok.MKVSize == 0 || ok.DedupSize == 0 ||
		ok.MatchedBytes == 0 || ok.SavingsBytes != ok.MKVSize-ok.DedupSize || ok.Error != "" ||
		ok.Timings == nil || ok.Timings.Total <= 0 {
		t.Errorf("ok file = %+v (timings %+v)", ok, ok.Timings)
	}
	if !strings.Contains(stdout, `"checksum_seconds"`) {
		t.Error("batch-create JSON missing checksum_seconds")
	}
	if ok.Timings != nil {
		// Checksum runs for every processed file; synthetic MKVs may round to 0 ms.
		if ok.Timings.Checksum < 0 || ok.Timings.Parse < 0 || ok.Timings.Match < 0 ||
			ok.Timings.Write < 0 || ok.Timings.Verify < 0 {
			t.Errorf("ok timings have negative phase: %+v", ok.Timings)
		}
		sum := ok.Timings.Parse + ok.Timings.Checksum + ok.Timings.Match + ok.Timings.Write + ok.Timings.Verify
		if sum > ok.Timings.Total+0.05 {
			t.Errorf("phase sum %.3f exceeds total_seconds %.3f: %+v", sum, ok.Timings.Total, ok.Timings)
		}
	}
	if v := got.Files[1]; v.Error != "data mismatch at offset 7" || v.DedupSize == 0 {
		t.Errorf("verify-failed file = %+v", v)
	}
	if c := got.Files[2]; c.DedupSize != int64(len("pre-existing output")) || c.Timings != nil {
		t.Errorf("cached file = %+v", c)
	}
	if b := got.Files[4]; b.Error == "" || b.MKVSize != 0 {
		t.Errorf("broken file = %+v", b)
	}
	if m := got.Files[5]; !strings.Contains(m.Error, "missing-source") {
		t.Errorf("missing source file = %+v", m)
	}

	if len(got.Sources) != 2 || !got.Sources[0].Indexed || got.Sources[0].Files != 5 ||
		got.Sources[1].Indexed || got.Sources[1].Error == "" {
		t.Errorf("sources = %+v", got.Sources)
	}
	wantTotals := batchTotalsJSON{Files: 6, OK: 1, Cached: 1, Failed: 2, VerifyFailed: 1, SkippedCodecMismatch: 1}
	gotCounts := got.Totals
	gotCounts.MKVSize, gotCounts.DedupSize, gotCounts.SavingsBytes, gotCounts.SavingsPercent = 0, 0, 0, 0
	gotCounts.IndexSeconds, gotCounts.TotalSeconds = 0, 0
	if gotCounts != wantTotals {
		t.Errorf("totals = %+v", got.Totals)
	}
	if got.Totals.MKVSize != ok.MKVSize+got.Files[2].MKVSize || got.Totals.TotalSeconds <= 0 {
		t.Errorf("totals sizes = %+v", got.Totals)
	}
}

// --report-json alone leaves the normal text output on stdout.
func TestBatchCreateReportJSONOnly(t *testing.T) {
	root := t.TempDir()
	write := filepath.Join(root, "a.mkv")
	if err := os.WriteFile(write, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.mkvdup"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "batch.yaml")
	writeTestYAML(t, manifest, "source_dir: "+root+"\nfiles:\n  - {mkv: a.mkv, output: a.mkvdup}\n")
	reportPath := filepath.Join(root, "report.json")

	stdout := captureStdout(t, func() {
		if err := createBatch(manifest, 75, false, reportPath); err != nil {
			t.Errorf("createBatch: %v", err)
		}
	})
	if !strings.Contains(stdout, "=== Batch Results ===") {
		t.Errorf("stdout = %q", stdout)
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var got batchJSON
	decodeJSON(t, string(data), &got)
	if len(got.Files) != 1 || got.Files[0].Status != "cached" {
		t.Errorf("report = %+v", got)
	}
}

// An output that cannot be written fails its file before the source is
// indexed; with nothing else to do for that source, it is never indexed.
func TestBatchCreate_UnwritableOutputFailsBeforeIndexing(t *testing.T) {
	root := t.TempDir()
	disc := dvdtest.Build(dvdtest.Options{Seed: 3, VideoFrames: 10, AC3Frames: 20, LPCMBytes: 10_000})
	sourceDir := filepath.Join(root, "disc")
	if _, err := disc.WriteVideoTS(sourceDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.mkv"), disc.MKV(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "not-a-dir"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "batch.yaml")
	writeTestYAML(t, manifest, "source_dir: disc\nfiles:\n"+
		"  - {mkv: a.mkv, output: missing/a.mkvdup}\n"+
		"  - {mkv: a.mkv, output: not-a-dir/a.mkvdup}\n")

	stdout, _ := withJSON(t, func() {
		if err := createBatch(manifest, 75, false, ""); err == nil {
			t.Error("createBatch succeeded with no writable output")
		}
	})
	var got batchJSON
	decodeJSON(t, stdout, &got)
	for i, want := range []string{"no such file or directory", "is not a directory"} {
		f := got.Files[i]
		if f.Status != batchStatusFailed || !strings.Contains(f.Error, "output directory") || !strings.Contains(f.Error, want) {
			t.Errorf("file %d = %+v, want failed with %q", i, f, want)
		}
	}
	if got.Sources[0].Indexed {
		t.Error("source was indexed although no file could be written")
	}
}

func TestCreate_UnwritableOutputFailsFirst(t *testing.T) {
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()
	out := filepath.Join(t.TempDir(), "missing", "a.mkvdup")
	// Neither the MKV nor the source exists: the output check comes first.
	err := createDedup("/nonexistent.mkv", "/nonexistent-source", out, "", 75, true)
	if err == nil || !strings.Contains(err.Error(), "output directory") {
		t.Errorf("createDedup error = %v, want an output directory error", err)
	}
}

// probe reports a source it cannot index as an error, not as 0% matching,
// keeps going with the other sources, and fails overall.
func TestProbe_FailedSourceIsAnError(t *testing.T) {
	root := t.TempDir()
	disc := dvdtest.Build(dvdtest.Options{Seed: 6, VideoFrames: 30, AC3Frames: 60, LPCMBytes: 20_000})
	good := filepath.Join(root, "disc")
	if _, err := disc.WriteVideoTS(good); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "empty")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	mkvPath := filepath.Join(root, "a.mkv")
	if err := os.WriteFile(mkvPath, disc.MKV(), 0o644); err != nil {
		t.Fatal(err)
	}

	var probeErr error
	stdout := captureStdout(t, func() { probeErr = probe([]string{mkvPath}, []string{good, bad}) })
	if probeErr == nil || !strings.Contains(probeErr.Error(), "1 of 2 sources") {
		t.Errorf("probe error = %v, want 1 of 2 sources unreadable", probeErr)
	}
	if !strings.Contains(stdout, bad+"  ERROR: could not index source") {
		t.Errorf("failed source not reported as an error:\n%s", stdout)
	}
	if !strings.Contains(stdout, good+"  15/20 matches") {
		t.Errorf("good source not reported as a match:\n%s", stdout)
	}
}
