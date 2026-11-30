package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// jsonSchemaVersion is the schema_version of every JSON document mkvdup
// writes. It changes only when a field is removed or changes meaning; new
// fields may appear without a version change.
const jsonSchemaVersion = 1

// jsonOutput is set by --json. Stdout then carries a single JSON document and
// all informational and progress output goes to stderr.
var jsonOutput bool

// jsonCommands lists the commands that accept --json.
var jsonCommands = map[string]bool{
	"batch-create": true,
	"check":        true,
	"info":         true,
	"stats":        true,
	"verify":       true,
}

// infoOut is where informational and progress output goes: stdout, or stderr
// while stdout is reserved for JSON.
func infoOut() io.Writer {
	if jsonOutput {
		return os.Stderr
	}
	return os.Stdout
}

// writeJSON writes v as an indented JSON document.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// writeJSONFile writes v as a JSON document to path.
func writeJSONFile(path string, v any) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := writeJSON(f, v); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// emitJSON writes v to stdout and reports a failure to do so.
func emitJSON(v any) error {
	if err := writeJSON(os.Stdout, v); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}
	return nil
}

// savingsPercent returns the space saved by a dedup file as a percentage of
// the original MKV size.
func savingsPercent(mkvSize, dedupSize int64) float64 {
	if mkvSize <= 0 {
		return 0
	}
	return float64(mkvSize-dedupSize) / float64(mkvSize) * 100
}

// sourceTypeName names the source type stored in a dedup file header.
func sourceTypeName(t uint8) string {
	switch t {
	case 0:
		return "DVD"
	case 1:
		return "Blu-ray"
	default:
		return "Unknown"
	}
}
