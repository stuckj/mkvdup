package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/stuckj/mkvdup/internal/dedup"
)

// showInfo displays information about a dedup file.
func showInfo(dedupPath string, hideUnused bool) error {
	reader, err := dedup.NewReader(dedupPath, "")
	if err != nil {
		return fmt.Errorf("open dedup file: %w", err)
	}
	defer reader.Close()

	info := reader.Info()

	if jsonOutput {
		return emitJSON(infoReport(dedupPath, reader, info, hideUnused))
	}

	fmt.Printf("Dedup file: %s\n", dedupPath)
	fmt.Println()

	creatorVersion := info["creator_version"].(string)
	if creatorVersion != "" {
		fmt.Printf("Created by:         %s\n", creatorVersion)
	} else {
		fmt.Printf("Created by:         unknown (pre-0.9.0)\n")
	}
	fmt.Printf("Format version:     %d\n", info["version"].(uint32))
	fmt.Printf("Original MKV size:  %s bytes (%.2f MB)\n",
		formatInt(info["original_size"].(int64)),
		float64(info["original_size"].(int64))/(1024*1024))
	fmt.Printf("Original checksum:  %016x\n", info["original_checksum"].(uint64))
	fmt.Println()

	fmt.Printf("Source type:        %s\n", sourceTypeName(info["source_type"].(uint8)))
	fmt.Printf("Uses ES offsets:    %v\n", info["uses_es_offsets"].(bool))
	if info["has_range_maps"].(bool) {
		fmt.Printf("Has range maps:     true\n")
	}
	fmt.Printf("Source file count:  %d\n", info["source_file_count"].(int))
	fmt.Printf("Index entry count:  %d\n", info["entry_count"].(int))
	fmt.Printf("Delta size:         %s bytes (%.2f MB)\n",
		formatInt(info["delta_size"].(int64)),
		float64(info["delta_size"].(int64))/(1024*1024))
	fmt.Println()

	// Source files
	fmt.Println("Source files:")
	hasUsedFlags := reader.HasSourceUsedFlags()
	for _, sf := range reader.SourceFiles() {
		if hideUnused && hasUsedFlags && !sf.Used {
			continue
		}
		suffix := ""
		if hasUsedFlags && !sf.Used {
			suffix = " (unused)"
		}
		fmt.Printf("  %s (%s bytes)%s\n", sf.RelativePath, formatInt(sf.Size), suffix)
	}

	return nil
}

// infoJSON is the info --json document.
type infoJSON struct {
	SchemaVersion  int                  `json:"schema_version"`
	Command        string               `json:"command"`
	DedupFile      string               `json:"dedup_file"`
	FormatVersion  uint32               `json:"format_version"`
	CreatorVersion string               `json:"creator_version"`
	MKVSize        int64                `json:"mkv_size"`
	MKVChecksum    string               `json:"mkv_checksum"`
	DedupSize      int64                `json:"dedup_size"`
	SavingsBytes   int64                `json:"savings_bytes"`
	SavingsPercent float64              `json:"savings_percent"`
	SourceType     string               `json:"source_type"`
	UsesESOffsets  bool                 `json:"uses_es_offsets"`
	HasRangeMaps   bool                 `json:"has_range_maps"`
	SourceFiles    int                  `json:"source_file_count"`
	IndexEntries   int                  `json:"index_entries"`
	DeltaSize      int64                `json:"delta_size"`
	Files          []infoSourceFileJSON `json:"source_files"`
}

// infoSourceFileJSON is one source file of a dedup file. Used is omitted for
// dedup files that predate per-file used flags.
type infoSourceFileJSON struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Used *bool  `json:"used,omitempty"`
}

func infoReport(dedupPath string, reader *dedup.Reader, info map[string]any, hideUnused bool) infoJSON {
	report := infoJSON{
		SchemaVersion:  jsonSchemaVersion,
		Command:        "info",
		DedupFile:      dedupPath,
		FormatVersion:  info["version"].(uint32),
		CreatorVersion: info["creator_version"].(string),
		MKVSize:        info["original_size"].(int64),
		MKVChecksum:    fmt.Sprintf("%016x", info["original_checksum"].(uint64)),
		SourceType:     sourceTypeName(info["source_type"].(uint8)),
		UsesESOffsets:  info["uses_es_offsets"].(bool),
		HasRangeMaps:   info["has_range_maps"].(bool),
		SourceFiles:    info["source_file_count"].(int),
		IndexEntries:   info["entry_count"].(int),
		DeltaSize:      info["delta_size"].(int64),
		Files:          []infoSourceFileJSON{},
	}
	if st, err := os.Stat(dedupPath); err == nil {
		report.DedupSize = st.Size()
		report.SavingsBytes = report.MKVSize - report.DedupSize
		report.SavingsPercent = savingsPercent(report.MKVSize, report.DedupSize)
	}
	hasUsedFlags := reader.HasSourceUsedFlags()
	for _, sf := range reader.SourceFiles() {
		if hideUnused && hasUsedFlags && !sf.Used {
			continue
		}
		f := infoSourceFileJSON{Path: sf.RelativePath, Size: sf.Size}
		if hasUsedFlags {
			used := sf.Used
			f.Used = &used
		}
		report.Files = append(report.Files, f)
	}
	return report
}

// calculateFileChecksum calculates xxhash checksum of a file.
func calculateFileChecksum(path string) (uint64, error) {
	return calculateFileChecksumWithProgress(path, 0, "")
}

// calculateFileChecksumWithProgress calculates xxhash checksum of a file,
// showing inline progress when expectedSize > 0.
func calculateFileChecksumWithProgress(path string, expectedSize int64, displayName string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	hasher := xxhash.New()
	showProgress := expectedSize > 0

	if !showProgress {
		if _, err := io.Copy(hasher, f); err != nil {
			return 0, err
		}
		return hasher.Sum64(), nil
	}

	buf := make([]byte, 4*1024*1024) // 4MB buffer
	var processed int64
	lastProgress := time.Time{}

	for {
		n, err := f.Read(buf)
		if n > 0 {
			if _, werr := hasher.Write(buf[:n]); werr != nil {
				return 0, werr
			}
			processed += int64(n)

			if time.Since(lastProgress) > 500*time.Millisecond {
				pct := float64(processed) / float64(expectedSize) * 100
				fmt.Fprintf(infoOut(), "\r  Verifying %s... %.1f%%", displayName, pct)
				lastProgress = time.Now()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}

	// Clear progress line
	progressText := fmt.Sprintf("  Verifying %s... 100.0%%", displayName)
	fmt.Fprintf(infoOut(), "\r%s\r", strings.Repeat(" ", len(progressText)))

	return hasher.Sum64(), nil
}

// hashSourceFile reads and hashes one source file for check. It is a variable
// so tests can count the reads.
var hashSourceFile = calculateFileChecksumWithProgress

// checkJSON is the check --json document.
type checkJSON struct {
	SchemaVersion   int                   `json:"schema_version"`
	Command         string                `json:"command"`
	DedupFile       string                `json:"dedup_file"`
	SourceDir       string                `json:"source_dir"`
	Status          string                `json:"status"`    // "passed" or "failed"
	Integrity       string                `json:"integrity"` // "ok", "failed" or "not_checked"
	SourceChecksums bool                  `json:"source_checksums"`
	Files           []checkSourceFileJSON `json:"source_files"`
	Errors          int                   `json:"errors"`
	Error           string                `json:"error,omitempty"`
}

// checkSourceFileJSON is the result for one source file. Status is "ok",
// "missing", "size_mismatch", "checksum_mismatch" or "error"; Checksum is
// "ok", "mismatch", "error" or "not_checked".
type checkSourceFileJSON struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	ActualSize *int64 `json:"actual_size,omitempty"`
	Status     string `json:"status"`
	Checksum   string `json:"checksum"`
	Error      string `json:"error,omitempty"`
}

// checkDedup checks the integrity of a dedup file and its source files.
// With --json, the report goes to stdout and the progress text to stderr.
func checkDedup(dedupPath, sourceDir string, sourceChecksums bool) error {
	report := checkJSON{
		SchemaVersion:   jsonSchemaVersion,
		Command:         "check",
		DedupFile:       dedupPath,
		SourceDir:       sourceDir,
		Integrity:       "not_checked",
		SourceChecksums: sourceChecksums,
		Files:           []checkSourceFileJSON{},
	}
	err := runCheck(&report, sourceChecksums)
	report.Status = "passed"
	if err != nil {
		report.Status = "failed"
		report.Error = err.Error()
	}
	if jsonOutput {
		if jerr := emitJSON(report); jerr != nil {
			return jerr
		}
	}
	return err
}

func runCheck(report *checkJSON, sourceChecksums bool) error {
	out := infoOut()
	dedupPath, sourceDir := report.DedupFile, report.SourceDir
	fmt.Fprintf(out, "Checking dedup file: %s\n", dedupPath)
	fmt.Fprintf(out, "Source directory:    %s\n", sourceDir)
	fmt.Fprintln(out)

	// Phase 1: Open and verify dedup file integrity
	reader, err := dedup.NewReader(dedupPath, sourceDir)
	if err != nil {
		return fmt.Errorf("open dedup file: %w", err)
	}
	defer reader.Close()

	fmt.Fprint(out, "Checking dedup file integrity...")
	if err := reader.VerifyIntegrity(); err != nil {
		fmt.Fprintln(out, " FAILED")
		report.Integrity = "failed"
		return fmt.Errorf("integrity check: %w", err)
	}
	fmt.Fprintln(out, " OK")
	report.Integrity = "ok"

	// Phase 2: Check source files exist with correct sizes
	sourceFiles := reader.SourceFiles()
	fmt.Fprintf(out, "\nChecking source files (%d %s)...\n", len(sourceFiles), plural(len(sourceFiles), "file", "files"))

	for _, sf := range sourceFiles {
		f := checkSourceFileJSON{Path: sf.RelativePath, Size: sf.Size, Status: "ok", Checksum: "not_checked"}
		sfPath := filepath.Join(sourceDir, sf.RelativePath)
		stat, err := os.Stat(sfPath)
		switch {
		case err != nil:
			fmt.Fprintf(out, "  FAILED  %s: %v\n", sf.RelativePath, err)
			f.Status, f.Error = "error", err.Error()
			if os.IsNotExist(err) {
				f.Status = "missing"
			}
		case stat.Size() != sf.Size:
			fmt.Fprintf(out, "  FAILED  %s: size mismatch (expected %s, got %s)\n",
				sf.RelativePath, formatInt(sf.Size), formatInt(stat.Size()))
			actual := stat.Size()
			f.Status, f.ActualSize = "size_mismatch", &actual
		default:
			fmt.Fprintf(out, "  OK      %s (%s bytes)\n", sf.RelativePath, formatInt(sf.Size))
		}
		if f.Status != "ok" {
			report.Errors++
		}
		report.Files = append(report.Files, f)
	}

	// Phase 3: Optionally verify source file checksums
	if sourceChecksums {
		if report.Errors > 0 {
			fmt.Fprintln(out, "\nSkipping source checksum verification due to earlier errors")
		} else {
			fmt.Fprintf(out, "\nVerifying source file checksums...\n")

			// A Blu-ray ISO has one entry per M2TS region, all with the ISO's
			// path, so read each distinct path only once.
			type hashResult struct {
				checksum uint64
				err      error
			}
			hashed := make(map[string]hashResult)

			for i, sf := range sourceFiles {
				f := &report.Files[i]
				sfPath := filepath.Join(sourceDir, sf.RelativePath)

				res, ok := hashed[sfPath]
				if !ok {
					res.checksum, res.err = hashSourceFile(sfPath, sf.Size, sf.RelativePath)
					hashed[sfPath] = res
				}
				if res.err != nil {
					fmt.Fprintf(out, "  FAILED  %s: %v\n", sf.RelativePath, res.err)
					f.Status, f.Checksum, f.Error = "error", "error", res.err.Error()
					report.Errors++
					continue
				}
				if res.checksum != sf.Checksum {
					fmt.Fprintf(out, "  FAILED  %s: checksum mismatch (expected %016x, got %016x)\n",
						sf.RelativePath, sf.Checksum, res.checksum)
					f.Status, f.Checksum = "checksum_mismatch", "mismatch"
					report.Errors++
					continue
				}
				f.Checksum = "ok"
				fmt.Fprintf(out, "  OK      %s\n", sf.RelativePath)
			}
		}
	}

	// Final summary
	fmt.Fprintln(out)
	if report.Errors > 0 {
		return fmt.Errorf("check FAILED: %d %s found", report.Errors, plural(report.Errors, "error", "errors"))
	}
	fmt.Fprintln(out, "Check PASSED")
	return nil
}
