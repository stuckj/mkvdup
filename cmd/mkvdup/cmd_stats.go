package main

import (
	"fmt"
	"os"

	"github.com/stuckj/mkvdup/internal/dedup"
)

// fileStats holds statistics for a single dedup file.
type fileStats struct {
	name        string
	configPath  string
	dedupFile   string
	sourceDir   string
	origSize    int64
	dedupSize   int64
	sourceType  string
	sourceFiles int
	entryCount  int
	err         error
}

// showStats displays space savings and file statistics for mkvdup-managed files.
func showStats(configPaths []string, configDir bool) error {
	resolved, err := resolveConfigPaths(configPaths, configDir)
	if err != nil {
		return err
	}

	// Resolve each config independently so a single bad config doesn't
	// abort the entire stats run.
	var stats, loadFailures []fileStats
	for _, cfgPath := range resolved {
		cfgs, _, _, cfgErr := dedup.ResolveConfigs([]string{cfgPath})
		if cfgErr != nil {
			printWarn("Failed to load config %s: %v\n", cfgPath, cfgErr)
			loadFailures = append(loadFailures, fileStats{configPath: cfgPath, err: fmt.Errorf("load config: %w", cfgErr)})
			continue
		}
		for _, cfg := range cfgs {
			fs := collectFileStats(cfg)
			fs.configPath = cfgPath
			stats = append(stats, fs)
		}
	}

	if jsonOutput {
		return emitJSON(statsReport(append(stats, loadFailures...)))
	}

	if len(stats) == 0 {
		printInfoln("No files found.")
		return nil
	}

	for _, fs := range stats {
		if fs.err != nil {
			printWarn("%s\n  Error: %v\n\n", fs.name, fs.err)
			continue
		}
		printFileStats(fs)
	}

	printRollupStats(stats)

	return nil
}

// statsFileJSON is one file in stats --json output. When Error is set, only
// the name and path fields are meaningful.
type statsFileJSON struct {
	Name           string  `json:"name"`
	Config         string  `json:"config"`
	DedupFile      string  `json:"dedup_file"`
	SourceDir      string  `json:"source_dir"`
	SourceType     string  `json:"source_type"`
	SourceFiles    int     `json:"source_files"`
	IndexEntries   int     `json:"index_entries"`
	MKVSize        int64   `json:"mkv_size"`
	DedupSize      int64   `json:"dedup_size"`
	SavingsBytes   int64   `json:"savings_bytes"`
	SavingsPercent float64 `json:"savings_percent"`
	Error          string  `json:"error,omitempty"`
}

// statsTotalsJSON sums the files of stats --json output that have no error.
type statsTotalsJSON struct {
	Files          int     `json:"files"`
	Failed         int     `json:"failed"`
	MKVSize        int64   `json:"mkv_size"`
	DedupSize      int64   `json:"dedup_size"`
	SavingsBytes   int64   `json:"savings_bytes"`
	SavingsPercent float64 `json:"savings_percent"`
	UniqueSources  int     `json:"unique_sources"`
}

type statsJSON struct {
	SchemaVersion int             `json:"schema_version"`
	Command       string          `json:"command"`
	Files         []statsFileJSON `json:"files"`
	Totals        statsTotalsJSON `json:"totals"`
}

func statsReport(stats []fileStats) statsJSON {
	report := statsJSON{SchemaVersion: jsonSchemaVersion, Command: "stats", Files: []statsFileJSON{}}
	uniqueSources := map[string]struct{}{}
	for _, fs := range stats {
		f := statsFileJSON{
			Name:      fs.name,
			Config:    fs.configPath,
			DedupFile: fs.dedupFile,
			SourceDir: fs.sourceDir,
		}
		if fs.err != nil {
			f.Error = fs.err.Error()
			report.Totals.Failed++
			report.Files = append(report.Files, f)
			continue
		}
		f.SourceType = fs.sourceType
		f.SourceFiles = fs.sourceFiles
		f.IndexEntries = fs.entryCount
		f.MKVSize = fs.origSize
		f.DedupSize = fs.dedupSize
		f.SavingsBytes = fs.origSize - fs.dedupSize
		f.SavingsPercent = savingsPercent(fs.origSize, fs.dedupSize)
		report.Files = append(report.Files, f)

		report.Totals.Files++
		report.Totals.MKVSize += fs.origSize
		report.Totals.DedupSize += fs.dedupSize
		uniqueSources[fs.sourceDir] = struct{}{}
	}
	report.Totals.SavingsBytes = report.Totals.MKVSize - report.Totals.DedupSize
	report.Totals.SavingsPercent = savingsPercent(report.Totals.MKVSize, report.Totals.DedupSize)
	report.Totals.UniqueSources = len(uniqueSources)
	return report
}

// collectFileStats gathers statistics for a single dedup file from its config.
func collectFileStats(cfg dedup.Config) fileStats {
	fs := fileStats{
		name:      cfg.Name,
		dedupFile: cfg.DedupFile,
		sourceDir: cfg.SourceDir,
	}

	reader, err := dedup.NewReaderLazy(cfg.DedupFile, cfg.SourceDir)
	if err != nil {
		fs.err = fmt.Errorf("open dedup file: %w", err)
		return fs
	}
	defer reader.Close()

	info := reader.Info()
	if errMsg, ok := info["error"]; ok {
		fs.err = fmt.Errorf("read dedup file: %v", errMsg)
		return fs
	}

	fs.origSize = info["original_size"].(int64)
	fs.sourceFiles = info["source_file_count"].(int)
	fs.entryCount = info["entry_count"].(int)

	fs.sourceType = sourceTypeName(info["source_type"].(uint8))

	dedupInfo, err := os.Stat(cfg.DedupFile)
	if err != nil {
		fs.err = fmt.Errorf("stat dedup file: %w", err)
		return fs
	}
	fs.dedupSize = dedupInfo.Size()

	return fs
}

// printFileStats prints per-file statistics.
func printFileStats(fs fileStats) {
	savings := savingsPercent(fs.origSize, fs.dedupSize)

	printInfo("%s\n", fs.name)
	printInfo("  Original size:     %s bytes (%s)\n", formatInt(fs.origSize), formatSize(fs.origSize))
	printInfo("  Dedup file size:   %s bytes (%s)\n", formatInt(fs.dedupSize), formatSize(fs.dedupSize))
	printInfo("  Space savings:     %s bytes (%.2f%%)\n", formatInt(fs.origSize-fs.dedupSize), savings)
	printInfo("  Source type:       %s\n", fs.sourceType)
	printInfo("  Source directory:  %s\n", fs.sourceDir)
	printInfo("  Source files:      %d\n", fs.sourceFiles)
	printInfo("  Index entries:     %s\n", formatInt(int64(fs.entryCount)))
	printInfoln()
}

// printRollupStats prints aggregate statistics across all successful files.
func printRollupStats(stats []fileStats) {
	var totalOrig, totalDedup int64
	var succeeded int
	uniqueSources := map[string]struct{}{}

	for _, fs := range stats {
		if fs.err != nil {
			continue
		}
		succeeded++
		totalOrig += fs.origSize
		totalDedup += fs.dedupSize
		uniqueSources[fs.sourceDir] = struct{}{}
	}

	if succeeded < 2 {
		return
	}

	savings := float64(0)
	if totalOrig > 0 {
		savings = float64(totalOrig-totalDedup) / float64(totalOrig) * 100
	}

	printInfo("Totals (%d %s):\n", succeeded, plural(succeeded, "file", "files"))
	printInfo("  Original size:     %s bytes (%s)\n", formatInt(totalOrig), formatSize(totalOrig))
	printInfo("  Dedup file size:   %s bytes (%s)\n", formatInt(totalDedup), formatSize(totalDedup))
	printInfo("  Space savings:     %s bytes (%.2f%%)\n", formatInt(totalOrig-totalDedup), savings)
	printInfo("  Unique sources:    %d\n", len(uniqueSources))
}
