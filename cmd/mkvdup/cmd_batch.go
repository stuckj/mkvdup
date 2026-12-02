package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/stuckj/mkvdup/internal/dedup"
	"github.com/stuckj/mkvdup/internal/mkv"
	"github.com/stuckj/mkvdup/internal/source"
)

// sourceGroup represents a set of files sharing the same source directory.
type sourceGroup struct {
	sourceDir string
	indices   []int // indices into the manifest Files slice
}

// groupBySource groups batch manifest files by their SourceDir.
// Groups are returned in first-seen order, and file indices within each group
// preserve their original manifest order.
func groupBySource(files []dedup.BatchManifestFile) []sourceGroup {
	var groups []sourceGroup
	seen := map[string]int{} // sourceDir -> index in groups
	for i, f := range files {
		if gi, ok := seen[f.SourceDir]; ok {
			groups[gi].indices = append(groups[gi].indices, i)
		} else {
			seen[f.SourceDir] = len(groups)
			groups = append(groups, sourceGroup{sourceDir: f.SourceDir, indices: []int{i}})
		}
	}
	return groups
}

// codecMismatchAction controls how reportCodecMismatches handles a mismatch.
type codecMismatchAction int

const (
	codecMismatchPrompt   codecMismatchAction = iota // interactive: prompt user
	codecMismatchContinue                            // non-interactive: warn and continue
	codecMismatchSkip                                // skip: warn and signal skip
)

// reportCodecMismatches prints codec mismatch warnings and handles the response
// based on the action: prompt the user, continue without prompting (still logging to stderr),
// or signal a skip. Returns an error if the user declines to continue (prompt mode only).
func reportCodecMismatches(mismatches []source.CodecMismatch, action codecMismatchAction) error {
	if len(mismatches) == 0 {
		return nil
	}

	// Print warning to stderr (always visible, even in quiet mode)
	printWarnln()
	printWarnln("  WARNING: Codec mismatch detected")
	for _, m := range mismatches {
		mkvName := source.CodecTypeName(m.MKVCodecType)
		var sourceNames []string
		for _, sc := range m.SourceCodecs {
			sourceNames = append(sourceNames, source.CodecTypeName(sc))
		}
		printWarn("    MKV %s:    %s (%s)\n", m.TrackType, mkvName, m.MKVCodecID)
		printWarn("    Source %s: %s\n", m.TrackType, strings.Join(sourceNames, ", "))
	}
	printWarnln()
	printWarnln("  Deduplication may produce poor results if the MKV was transcoded.")

	switch action {
	case codecMismatchSkip:
		printWarnln("  Skipping (--skip-codec-mismatch)...")
		printWarnln()
		return nil
	case codecMismatchContinue:
		printWarnln("  Continuing (non-interactive mode)...")
		printWarnln()
		return nil
	default:
		// Interactive prompt — auto-continue if stdin is not a terminal
		if !isTerminal() {
			printWarnln("  Continuing (non-interactive mode)...")
			printWarnln()
			return nil
		}
		fmt.Print("\n  Continue anyway? [y/N]: ")
		var response string
		fmt.Scanln(&response)
		response = strings.TrimSpace(strings.ToLower(response))
		if response != "y" && response != "yes" {
			return fmt.Errorf("aborted due to codec mismatch")
		}
		fmt.Println()
		return nil
	}
}

// createBatch processes multiple MKVs from a batch manifest.
// Files are grouped by source directory so each source is indexed once.
// If skipCodecMismatch is true, MKVs with codec mismatches are skipped instead of processed.
// The per-file results are written as JSON to stdout under --json and to
// reportPath when it is set.
func createBatch(manifestPath string, warnThreshold float64, skipCodecMismatch bool, reportPath string) error {
	totalStart := time.Now()

	manifest, err := dedup.ReadBatchManifest(manifestPath)
	if err != nil {
		return err
	}

	groups := groupBySource(manifest.Files)
	multiSource := len(groups) > 1

	if multiSource {
		printInfo("Batch create: %d %s from %d %s\n\n",
			len(manifest.Files), plural(len(manifest.Files), "file", "files"),
			len(groups), plural(len(groups), "source", "sources"))
	} else {
		printInfo("Batch create: %d %s from %s\n\n",
			len(manifest.Files), plural(len(manifest.Files), "file", "files"), groups[0].sourceDir)
	}

	results := make([]*createResult, len(manifest.Files))
	skipReasons := make([]string, len(manifest.Files))
	sources := make([]batchSourceJSON, len(groups))
	outputErrs := make([]error, len(manifest.Files))
	processed := 0

	// finishUnprocessed records the result of a file that is not deduplicated:
	// skipped, or failed because its output cannot be written.
	finishUnprocessed := func(fi int) {
		f := manifest.Files[fi]
		if outputErrs[fi] != nil {
			results[fi] = &createResult{MkvPath: f.MKV, Err: outputErrs[fi]}
			printWarn("  ERROR: %v\n", outputErrs[fi])
			return
		}
		results[fi] = newSkipResult(f.MKV, f.Output, skipReasons[fi])
		printSkipStatus(results[fi])
	}
	var totalIndexDuration time.Duration

	for gi, g := range groups {
		sources[gi] = batchSourceJSON{SourceDir: g.sourceDir, Files: len(g.indices)}
		if multiSource {
			if gi > 0 {
				printInfoln()
			}
			fileWord := "files"
			if len(g.indices) == 1 {
				fileWord = "file"
			}
			printInfo("--- Source %d/%d: %s (%d %s) ---\n", gi+1, len(groups), g.sourceDir, len(g.indices), fileWord)
		}

		// Pre-check: skip files whose output already exists (resuming an
		// interrupted batch), and fail those whose output can't be written
		// before any time is spent indexing and matching for them.
		for _, fi := range g.indices {
			f := manifest.Files[fi]
			if _, err := os.Stat(f.Output); err == nil {
				skipReasons[fi] = "output exists"
			} else if err := checkOutputWritable(f.Output); err != nil {
				outputErrs[fi] = err
				skipReasons[fi] = "output not writable"
			}
		}

		// Pre-check: detect source codecs and warn about incompatible MKVs
		// before the expensive indexing step.
		sourceCodecs, codecErr := source.DetectSourceCodecsFromDir(g.sourceDir)
		if codecErr != nil {
			if vw := verboseWriter(); vw != nil {
				fmt.Fprintf(vw, "Note: could not detect source codecs for %s: %v\n", g.sourceDir, codecErr)
			}
			printInfoln()
		} else {
			for _, fi := range g.indices {
				if skipReasons[fi] != "" {
					continue
				}
				f := manifest.Files[fi]
				codecParser, err := mkv.NewParser(f.MKV)
				if err != nil {
					if vw := verboseWriter(); vw != nil {
						fmt.Fprintf(vw, "Note: skipping codec pre-check for %s: %v\n", filepath.Base(f.MKV), err)
					}
					continue
				}
				if err := codecParser.ParseTracksOnly(); err != nil {
					codecParser.Close()
					if vw := verboseWriter(); vw != nil {
						fmt.Fprintf(vw, "Note: skipping codec pre-check for %s: %v\n", filepath.Base(f.MKV), err)
					}
					continue
				}
				mismatches := source.CheckCodecCompatibility(codecParser.Tracks(), sourceCodecs)
				codecParser.Close()
				if skipCodecMismatch && len(mismatches) > 0 {
					reportCodecMismatches(mismatches, codecMismatchSkip)
					skipReasons[fi] = "codec mismatch"
					continue
				}
				if err := reportCodecMismatches(mismatches, codecMismatchContinue); err != nil {
					return err
				}
			}
			printInfoln()
		}

		// Check if all files in this group are already skipped — skip indexing entirely
		allSkipped := true
		for _, fi := range g.indices {
			if skipReasons[fi] == "" {
				allSkipped = false
				break
			}
		}
		if allSkipped {
			for _, fi := range g.indices {
				processed++
				f := manifest.Files[fi]
				printInfo("\n[%d/%d] %s\n", processed, len(manifest.Files), f.MKV)
				finishUnprocessed(fi)
			}
			continue
		}

		// Index this source directory
		indexLabel := "Indexing source directory..."
		if multiSource {
			indexLabel = fmt.Sprintf("Indexing source %d/%d...", gi+1, len(groups))
		}
		indexStart := time.Now()
		indexer, index, err := buildSourceIndex(g.sourceDir, indexLabel)
		totalIndexDuration += time.Since(indexStart)
		sources[gi].Indexed = err == nil
		sources[gi].IndexSeconds = seconds(time.Since(indexStart))
		if err != nil {
			sources[gi].Error = err.Error()
			printWarn("  ERROR indexing %s: %v\n", g.sourceDir, err)
			// Mark non-skipped files in this group as failed
			for _, fi := range g.indices {
				processed++
				f := manifest.Files[fi]
				printInfo("\n[%d/%d] %s\n", processed, len(manifest.Files), f.MKV)
				if skipReasons[fi] != "" {
					finishUnprocessed(fi)
				} else {
					results[fi] = &createResult{MkvPath: f.MKV, Err: fmt.Errorf("index %s: %w", g.sourceDir, err)}
				}
			}
			if gi < len(groups)-1 {
				printWarnln("  Continuing with remaining sources...")
			}
			continue
		}

		// Process files in this group
		for _, fi := range g.indices {
			processed++
			f := manifest.Files[fi]
			printInfo("\n[%d/%d] %s\n", processed, len(manifest.Files), f.MKV)
			if skipReasons[fi] != "" {
				finishUnprocessed(fi)
				continue
			}
			results[fi] = createDedupWithIndex(f.MKV, f.SourceDir, f.Output, f.Name, indexer, index, 1, 4, true, skipCodecMismatch)
			r := results[fi]
			if r.Skipped {
				printSkipStatus(r)
			} else if r.Err != nil {
				printWarn("  ERROR: %v\n", r.Err)
				if processed < len(manifest.Files) {
					printWarnln("  Continuing with remaining files...")
				}
			} else if r.VerifyErr != nil {
				// Verification error messages are already printed by createDedupWithIndex
				if processed < len(manifest.Files) {
					printWarnln("  Continuing with remaining files...")
				}
			} else {
				printInfo("  MKV: %s bytes | Dedup: %s bytes | Savings: %.1f%% | Time: %v\n",
					formatInt(r.MkvSize), formatInt(r.DedupSize), r.Savings, r.Duration.Round(time.Second))
			}
		}
		index.Close()
	}

	// Print summary
	printBatchSummary(results, totalIndexDuration, totalStart, warnThreshold)

	if jsonOutput || reportPath != "" {
		report := batchReport(manifestPath, manifest.Files, results, sources, totalStart, totalIndexDuration)
		if jsonOutput {
			if err := emitJSON(report); err != nil {
				return err
			}
		}
		if reportPath != "" {
			if err := writeJSONFile(reportPath, report); err != nil {
				return fmt.Errorf("write report %s: %w", reportPath, err)
			}
		}
	}

	// Return error only if there were non-skipped files and all of them failed.
	// All-skipped batches (e.g., codec mismatch) are not considered failures.
	// "output exists" (cached) files count as successes — they represent prior
	// successful runs and are shown as "OK [cached]" in the summary.
	hasNonSkipped := false
	anyNonSkippedSucceeded := false
	for _, r := range results {
		isSkipped := r.Skipped && r.SkipReason != "output exists"
		if isSkipped {
			continue
		}
		hasNonSkipped = true
		if r.Err == nil && r.VerifyErr == nil {
			anyNonSkippedSucceeded = true
			break
		}
	}
	if hasNonSkipped && !anyNonSkippedSucceeded {
		return fmt.Errorf("batch create completed with errors")
	}
	return nil
}

// newSkipResult creates a createResult for a skipped file. When the skip reason
// is "output exists", it populates stats from the existing MKV and dedup files.
func newSkipResult(mkvPath, outputPath, reason string) *createResult {
	r := &createResult{MkvPath: mkvPath, Skipped: true, SkipReason: reason}
	if reason == "output exists" {
		r.OutputPath = outputPath
		if mkvStat, err := os.Stat(mkvPath); err == nil {
			r.MkvSize = mkvStat.Size()
		}
		if dedupStat, err := os.Stat(outputPath); err == nil {
			r.DedupSize = dedupStat.Size()
			if r.MkvSize > 0 {
				r.Savings = float64(r.MkvSize-r.DedupSize) / float64(r.MkvSize) * 100
			}
		}
	}
	return r
}

// printSkipStatus prints the per-file skip message during batch processing.
// For "output exists" skips with populated stats, it shows file sizes and savings.
func printSkipStatus(r *createResult) {
	if r.SkipReason == "output exists" && r.MkvSize > 0 {
		printInfo("  Skipping (%s): %s bytes | Dedup: %s bytes | Savings: %.1f%%\n",
			r.SkipReason, formatInt(r.MkvSize), formatInt(r.DedupSize), r.Savings)
	} else {
		printInfo("  Skipping (%s)\n", r.SkipReason)
	}
}

// printBatchSummary prints the aggregate results of a batch create operation.
func printBatchSummary(results []*createResult, indexDuration time.Duration, totalStart time.Time, warnThreshold float64) {
	printInfoln()
	printInfoln("=== Batch Results ===")
	printInfo("Total time: %v (indexing: %v)\n\n", time.Since(totalStart), indexDuration)

	succeeded := 0
	cached := 0
	skipped := 0
	verifyFailed := 0
	var lowSavings []string
	for _, r := range results {
		if r.Skipped && r.SkipReason == "output exists" {
			// Already-processed files: show as OK with stats
			cached++
			if r.OutputPath != "" {
				printInfo("  OK    %s -> %s (%.1f%% savings) [cached]\n", r.MkvPath, filepath.Base(r.OutputPath), r.Savings)
			} else {
				printInfo("  OK    %s [cached]\n", r.MkvPath)
			}
			if r.Savings < warnThreshold && r.MkvSize > 0 {
				lowSavings = append(lowSavings, fmt.Sprintf("  %s: %.1f%% savings", r.MkvPath, r.Savings))
			}
		} else if r.Skipped {
			printInfo("  SKIP  %s: %s\n", r.MkvPath, r.SkipReason)
			skipped++
		} else if r.Err != nil {
			printWarn("  FAIL  %s: %v\n", r.MkvPath, r.Err)
		} else if r.VerifyErr != nil {
			printWarn("  FAIL  %s: verification failed: %v\n", r.MkvPath, r.VerifyErr)
			verifyFailed++
		} else {
			printInfo("  OK    %s -> %s (%.1f%% savings)\n", r.MkvPath, filepath.Base(r.OutputPath), r.Savings)
			if r.Savings < warnThreshold {
				lowSavings = append(lowSavings, fmt.Sprintf("  %s: %.1f%% savings", r.MkvPath, r.Savings))
			}
		}
		if (!r.Skipped && r.Err == nil && r.VerifyErr == nil) || (r.Skipped && r.SkipReason == "output exists") {
			succeeded++
		}
	}

	// Build summary line with optional qualifiers
	var qualifiers []string
	if cached > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d cached", cached))
	}
	if verifyFailed > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d verification failed", verifyFailed))
	}
	if skipped > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d skipped", skipped))
	}
	if len(qualifiers) > 0 {
		printInfo("\nSucceeded: %d/%d (%s)\n", succeeded, len(results), strings.Join(qualifiers, ", "))
	} else {
		printInfo("\nSucceeded: %d/%d\n", succeeded, len(results))
	}

	if !quiet && len(lowSavings) > 0 {
		printInfo("\nWARNING: %d %s with space savings below %.0f%%:\n", len(lowSavings), plural(len(lowSavings), "file", "files"), warnThreshold)
		for _, s := range lowSavings {
			printInfoln(s)
		}
		printInfoln("  This may indicate wrong source, transcoded MKV, or very small MKV file.")
	}
}

// Statuses of a file in batch-create JSON output.
const (
	batchStatusOK                   = "ok"
	batchStatusCached               = "cached" // output existed before this run; nothing was done
	batchStatusFailed               = "failed"
	batchStatusVerifyFailed         = "verify-failed"
	batchStatusSkippedCodecMismatch = "skipped-codec-mismatch"
)

func batchStatus(r *createResult) string {
	switch {
	case r.Skipped && r.SkipReason == "output exists":
		return batchStatusCached
	case r.Skipped:
		return batchStatusSkippedCodecMismatch
	case r.Err != nil:
		return batchStatusFailed
	case r.VerifyErr != nil:
		return batchStatusVerifyFailed
	default:
		return batchStatusOK
	}
}

// batchJSON is the batch-create --json and --report-json document.
type batchJSON struct {
	SchemaVersion int               `json:"schema_version"`
	Command       string            `json:"command"`
	Manifest      string            `json:"manifest"`
	Files         []batchFileJSON   `json:"files"`
	Sources       []batchSourceJSON `json:"sources"`
	Totals        batchTotalsJSON   `json:"totals"`
}

// batchFileJSON is one manifest entry. Verification is "passed", "failed" or
// "not_run"; sizes and savings are present for ok, verify-failed and cached
// files (for cached files they describe the existing output).
type batchFileJSON struct {
	MKV            string           `json:"mkv"`
	Output         string           `json:"output"`
	Name           string           `json:"name"`
	SourceDir      string           `json:"source_dir"`
	Status         string           `json:"status"`
	Error          string           `json:"error,omitempty"`
	Verification   string           `json:"verification"`
	MKVSize        int64            `json:"mkv_size"`
	DedupSize      int64            `json:"dedup_size"`
	SavingsBytes   int64            `json:"savings_bytes"`
	SavingsPercent float64          `json:"savings_percent"`
	MatchedBytes   int64            `json:"matched_bytes"`
	UnmatchedBytes int64            `json:"unmatched_bytes"`
	Timings        *batchTimingJSON `json:"timings,omitempty"`
}

// batchTimingJSON holds per-file phase times in seconds. The phases do not
// add up to total: total also covers codec checks and other overhead.
type batchTimingJSON struct {
	Parse    float64 `json:"parse_seconds"`
	Checksum float64 `json:"checksum_seconds"`
	Match    float64 `json:"match_seconds"`
	Write    float64 `json:"write_seconds"`
	Verify   float64 `json:"verify_seconds"`
	Total    float64 `json:"total_seconds"`
}

// batchSourceJSON is one source directory, indexed once for all its files.
// Indexed is false when every file was skipped or indexing failed.
type batchSourceJSON struct {
	SourceDir    string  `json:"source_dir"`
	Files        int     `json:"files"`
	Indexed      bool    `json:"indexed"`
	IndexSeconds float64 `json:"index_seconds"`
	Error        string  `json:"error,omitempty"`
}

// batchTotalsJSON counts files by status; sizes and savings cover ok and
// cached files.
type batchTotalsJSON struct {
	Files                int     `json:"files"`
	OK                   int     `json:"ok"`
	Cached               int     `json:"cached"`
	Failed               int     `json:"failed"`
	VerifyFailed         int     `json:"verify_failed"`
	SkippedCodecMismatch int     `json:"skipped_codec_mismatch"`
	MKVSize              int64   `json:"mkv_size"`
	DedupSize            int64   `json:"dedup_size"`
	SavingsBytes         int64   `json:"savings_bytes"`
	SavingsPercent       float64 `json:"savings_percent"`
	IndexSeconds         float64 `json:"index_seconds"`
	TotalSeconds         float64 `json:"total_seconds"`
}

func seconds(d time.Duration) float64 {
	return d.Round(time.Millisecond).Seconds()
}

func batchReport(manifestPath string, files []dedup.BatchManifestFile, results []*createResult,
	sources []batchSourceJSON, totalStart time.Time, indexDuration time.Duration) batchJSON {
	report := batchJSON{
		SchemaVersion: jsonSchemaVersion,
		Command:       "batch-create",
		Manifest:      manifestPath,
		Files:         make([]batchFileJSON, 0, len(results)),
		Sources:       sources,
	}
	t := &report.Totals
	for i, r := range results {
		f := files[i]
		entry := batchFileJSON{
			MKV:          f.MKV,
			Output:       f.Output,
			Name:         f.Name,
			SourceDir:    f.SourceDir,
			Status:       batchStatus(r),
			Verification: "not_run",
		}
		if r.OutputPath != "" {
			entry.Output = r.OutputPath
		}
		switch entry.Status {
		case batchStatusOK:
			entry.Verification = "passed"
			t.OK++
		case batchStatusVerifyFailed:
			entry.Verification = "failed"
			entry.Error = r.VerifyErr.Error()
			t.VerifyFailed++
		case batchStatusCached:
			t.Cached++
		case batchStatusFailed:
			entry.Error = r.Err.Error()
			t.Failed++
		case batchStatusSkippedCodecMismatch:
			t.SkippedCodecMismatch++
		}
		if entry.Status == batchStatusOK || entry.Status == batchStatusVerifyFailed || entry.Status == batchStatusCached {
			entry.MKVSize = r.MkvSize
			entry.DedupSize = r.DedupSize
			entry.SavingsBytes = r.MkvSize - r.DedupSize
			entry.SavingsPercent = savingsPercent(r.MkvSize, r.DedupSize)
			entry.MatchedBytes = r.MatchedBytes
			entry.UnmatchedBytes = r.UnmatchedBytes
		}
		if entry.Status == batchStatusOK || entry.Status == batchStatusCached {
			t.MKVSize += r.MkvSize
			t.DedupSize += r.DedupSize
		}
		if r.Duration > 0 {
			entry.Timings = &batchTimingJSON{
				Parse:    seconds(r.ParseDuration),
				Checksum: seconds(r.ChecksumDuration),
				Match:    seconds(r.MatchDuration),
				Write:    seconds(r.WriteDuration),
				Verify:   seconds(r.VerifyDuration),
				Total:    seconds(r.Duration),
			}
		}
		report.Files = append(report.Files, entry)
	}
	t.Files = len(results)
	t.SavingsBytes = t.MKVSize - t.DedupSize
	t.SavingsPercent = savingsPercent(t.MKVSize, t.DedupSize)
	t.IndexSeconds = seconds(indexDuration)
	t.TotalSeconds = seconds(time.Since(totalStart))
	return report
}
