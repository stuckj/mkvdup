package source

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/stuckj/mkvdup/internal/mmap"
)

const (
	// DefaultWindowSize is the default number of bytes to hash at each sync point
	DefaultWindowSize = 64

	// MinWindowSize is the minimum allowed window size
	MinWindowSize = 32

	// MaxWindowSize is the maximum allowed window size
	MaxWindowSize = 4096
)

// Indexer builds a hash index from source media files.
type Indexer struct {
	sourceDir      string
	sourceType     Type
	windowSize     int
	index          *Index
	useRawIndexing bool      // Force raw file indexing even for DVDs
	verboseWriter  io.Writer // Destination for diagnostic output (nil = disabled)
}

// NewIndexer creates a new Indexer for the given source directory.
func NewIndexer(sourceDir string, windowSize int) (*Indexer, error) {
	return NewIndexerWithOptions(sourceDir, windowSize, false)
}

// NewIndexerWithOptions creates a new Indexer with additional options.
// useRawIndexing forces raw file indexing even for DVDs (useful for finding
// content from any title/stream in the ISO).
func NewIndexerWithOptions(sourceDir string, windowSize int, useRawIndexing bool) (*Indexer, error) {
	sourceType, err := DetectType(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("detect source type: %w", err)
	}

	if windowSize < MinWindowSize {
		windowSize = MinWindowSize
	}
	if windowSize > MaxWindowSize {
		windowSize = MaxWindowSize
	}

	return &Indexer{
		sourceDir:      sourceDir,
		sourceType:     sourceType,
		windowSize:     windowSize,
		index:          NewIndex(sourceDir, sourceType, windowSize),
		useRawIndexing: useRawIndexing,
	}, nil
}

// SourceType returns the detected source type.
func (idx *Indexer) SourceType() Type {
	return idx.sourceType
}

// SetVerboseWriter sets the destination for diagnostic output during indexing.
// Pass nil to disable verbose output.
func (idx *Indexer) SetVerboseWriter(w io.Writer) {
	idx.verboseWriter = w
}

// SourceDir returns the source directory path.
func (idx *Indexer) SourceDir() string {
	return idx.sourceDir
}

// ProgressFunc is called during indexing to report progress.
// processed is the number of bytes processed so far, total is the total bytes to process.
type ProgressFunc func(processed, total int64)

// Build scans all media files and builds the hash index.
// If progress is non-nil, it will be called periodically to report progress.
func (idx *Indexer) Build(progress ProgressFunc) error {
	files, err := EnumerateMediaFiles(idx.sourceDir, idx.sourceType)
	if err != nil {
		return fmt.Errorf("enumerate media files: %w", err)
	}

	if len(files) == 0 {
		return fmt.Errorf("no media files found in %s", idx.sourceDir)
	}

	// Calculate total size for progress reporting
	var totalSize int64
	for _, relPath := range files {
		fullPath := filepath.Join(idx.sourceDir, relPath)
		size, err := GetFileInfo(fullPath)
		if err != nil {
			return fmt.Errorf("get file info for %s: %w", relPath, err)
		}
		totalSize += size
	}

	// Pre-allocate hash map to reduce reallocation
	// Estimate: ~1 sync point per 2KB of data on average
	estimatedSyncPoints := int(totalSize / 2048)
	if estimatedSyncPoints < 10000 {
		estimatedSyncPoints = 10000
	}
	idx.index.HashToLocations = make(map[uint64][]Location, estimatedSyncPoints)

	// For DVDs (MPEG-PS) and Blu-rays (MPEG-TS), use ES-based indexing
	// so the matcher works with continuous ES data.
	// Raw indexing is available as fallback for DVDs.
	if idx.sourceType == TypeDVD && !idx.useRawIndexing {
		idx.index.UsesESOffsets = true
	} else if idx.sourceType == TypeBluray {
		idx.index.UsesESOffsets = true
	}

	if idx.sourceType == TypeDVD && !idx.useRawIndexing && isVOBFile(files[0]) {
		return idx.indexVOBSet(files, totalSize, progress)
	}

	var processedSize int64

	// Process each file
	// fileIndex tracks the next available index for source file entries.
	// Most files produce one entry, but Blu-ray ISOs produce one per M2TS region.
	fileIndex := 0
	for _, relPath := range files {
		fullPath := filepath.Join(idx.sourceDir, relPath)

		size, err := GetFileInfo(fullPath)
		if err != nil {
			return fmt.Errorf("get file info for %s: %w", relPath, err)
		}

		var checksum uint64
		if idx.sourceType == TypeDVD && !idx.useRawIndexing {
			checksum, err = idx.indexMPEGPSFile(uint16(fileIndex), fullPath, size, func(fileProcessed int64) {
				if progress != nil {
					progress(processedSize+fileProcessed, totalSize)
				}
			})
		} else if idx.sourceType == TypeBluray && isISOFile(relPath) {
			// Blu-ray ISO: one ISO may contain multiple M2TS regions,
			// each producing a separate source file entry.
			var n int
			n, _, err = idx.indexBlurayISOFile(uint16(fileIndex), fullPath, relPath, size, func(fileProcessed int64) {
				if progress != nil {
					progress(processedSize+fileProcessed, totalSize)
				}
			})
			if err != nil {
				return fmt.Errorf("index file %s: %w", relPath, err)
			}
			// indexBlurayISOFile already added source file entries
			fileIndex += n
			processedSize += size
			continue
		} else if idx.sourceType == TypeBluray {
			checksum, err = idx.indexM2TSFile(uint16(fileIndex), fullPath, size, func(fileProcessed int64) {
				if progress != nil {
					progress(processedSize+fileProcessed, totalSize)
				}
			})
			// A clip with only menu graphics has nothing an MKV can use.
			if errors.Is(err, ErrNoMediaStreams) {
				if idx.verboseWriter != nil {
					fmt.Fprintf(idx.verboseWriter, "  [index] skipping %s: %v\n", relPath, err)
				}
				processedSize += size
				continue
			}
		} else {
			checksum, err = idx.indexRawFile(uint16(fileIndex), fullPath, size, func(fileProcessed int64) {
				if progress != nil {
					progress(processedSize+fileProcessed, totalSize)
				}
			})
		}
		if err != nil {
			return fmt.Errorf("index file %s: %w", relPath, err)
		}

		idx.index.Files = append(idx.index.Files, File{
			RelativePath: relPath,
			Size:         size,
			Checksum:     checksum,
		})

		fileIndex++
		processedSize += size
	}

	if len(idx.index.Files) == 0 {
		return fmt.Errorf("no media files with video or audio found in %s", idx.sourceDir)
	}
	return nil
}

// isISOFile returns true if the path has an .iso extension.
func isISOFile(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".iso")
}

// checksumWithProgress computes xxhash checksum of data in chunks, calling
// progress with the number of bytes processed so far after each chunk.
func checksumWithProgress(data []byte, progress func(int64)) uint64 {
	hasher := xxhash.New()
	const chunkSize = 16 * 1024 * 1024 // 16MB chunks
	for offset := 0; offset < len(data); offset += chunkSize {
		end := offset + chunkSize
		if end > len(data) {
			end = len(data)
		}
		hasher.Write(data[offset:end])
		if progress != nil {
			progress(int64(end))
		}
	}
	return hasher.Sum64()
}

// indexMPEGPSFile processes an MPEG-PS file (DVD ISO) using ES-aware indexing.
// It extracts the elementary stream data and indexes sync points within it.
func (idx *Indexer) indexMPEGPSFile(fileIndex uint16, path string, size int64, progress func(int64)) (uint64, error) {
	// Memory-map the file with zero-copy access
	mmapFile, err := mmap.Open(path)
	if err != nil {
		return 0, fmt.Errorf("mmap open: %w", err)
	}
	// Note: Don't close mmapFile - it's stored in MmapFiles for later use

	// Store the mmap file for cleanup
	idx.index.MmapFiles = append(idx.index.MmapFiles, mmapFile)

	// Parse MPEG-PS structure with progress reporting using zero-copy data
	parser := NewMPEGPSParser(mmapFile.Data())

	// Phase 1: Parse MPEG-PS structure (0% → 33%)
	if err := parser.ParseWithProgress(func(processed, total int64) {
		if progress != nil {
			progress(processed / 3)
		}
	}); err != nil {
		return 0, fmt.Errorf("parse MPEG-PS: %w", err)
	}

	// Store parser for later use by matcher
	idx.index.ESReaders = append(idx.index.ESReaders, parser)

	// Phase 2: Checksum (33% → 66%)
	checksum := checksumWithProgress(mmapFile.Data(), func(processed int64) {
		if progress != nil {
			progress(size/3 + processed/3)
		}
	})

	// Phase 3: Index ES data (66% → 100%)
	idx.indexTracks(fileIndex, parser, mpegPSTracks(parser, parser, parser.TotalESSize(true), parser.AudioSubStreamESSize), func(fileOffset int64) {
		if progress != nil {
			progress(2*size/3 + fileOffset/3)
		}
	})

	if progress != nil {
		progress(size)
	}

	return checksum, nil
}

// mpegPSTracks returns the elementary streams of a parsed MPEG-PS file to
// index, read through p, with the ES size that bounds each one's windows.
// LPCM has no sync words, so it is indexed at fixed intervals.
func mpegPSTracks(p esDataProvider, parser *MPEGPSParser, videoESSize int64, audioESSize func(byte) int64) []*indexTrack {
	tracks := []*indexTrack{videoTrack(p, videoESSize)}
	for _, id := range parser.AudioSubStreams() {
		find := FindAudioSyncPoints
		if parser.IsLPCMSubStream(id) {
			find = FindLPCMIndexSyncPoints
		}
		tracks = append(tracks, audioTrack(p, id, audioESSize(id), find))
	}
	return tracks
}

// Index returns the built index. Must call Build first.
func (idx *Indexer) Index() *Index {
	return idx.index
}

// indexVOBSet indexes the VOBs of a VIDEO_TS folder as one stream (see vobSet).
// Every file is parsed and checksummed first, since a file's position in the
// set's streams depends on the sizes of the files before it.
func (idx *Indexer) indexVOBSet(files []string, totalSize int64, progress ProgressFunc) error {
	report := func(done int64) {
		if progress != nil {
			progress(done, totalSize)
		}
	}

	// Parsing and checksumming all files is the first two thirds of the
	// progress; hash indexing is the last third.
	parts := make([]*MPEGPSParser, len(files))
	sizes := make([]int64, len(files))
	var processedSize int64
	for i, relPath := range files {
		fullPath := filepath.Join(idx.sourceDir, relPath)
		mmapFile, err := mmap.Open(fullPath)
		if err != nil {
			return fmt.Errorf("index file %s: mmap open: %w", relPath, err)
		}
		idx.index.MmapFiles = append(idx.index.MmapFiles, mmapFile)
		size := int64(len(mmapFile.Data()))
		sizes[i] = size

		parser := NewMPEGPSParser(mmapFile.Data())
		if err := parser.ParseWithProgress(func(processed, _ int64) {
			report(2 * (processedSize + processed/2) / 3)
		}); err != nil {
			return fmt.Errorf("index file %s: parse MPEG-PS: %w", relPath, err)
		}
		checksum := checksumWithProgress(mmapFile.Data(), func(processed int64) {
			report(2 * (processedSize + size/2 + processed/2) / 3)
		})
		parts[i] = parser
		idx.index.FileESReaders = append(idx.index.FileESReaders, parser)
		idx.index.Files = append(idx.index.Files, File{
			RelativePath: relPath,
			Size:         size,
			Checksum:     checksum,
		})
		processedSize += size
	}

	set := newVOBSet(parts)
	idx.index.ESReaders = []ESReader{set}

	var indexedSize int64
	for i, parser := range parts {
		view := vobPartView{MPEGPSParser: parser, set: set, part: i}
		base := 2*totalSize/3 + indexedSize/3
		// Windows may run on into later files, so they are bounded by the
		// set's stream, not this file's.
		var videoESSize int64
		if parser.TotalESSize(true) > 0 {
			videoESSize = set.TotalESSize(true) - view.esBase(true, 0)
		}
		audioESSize := func(id byte) int64 {
			if parser.AudioSubStreamESSize(id) == 0 {
				return 0
			}
			return set.AudioSubStreamESSize(id) - view.esBase(false, id)
		}
		idx.indexTracks(0, view, mpegPSTracks(view, parser, videoESSize, audioESSize), func(fileOffset int64) {
			report(base + fileOffset/3)
		})
		indexedSize += sizes[i]
		report(2*totalSize/3 + indexedSize/3)
	}
	report(totalSize)
	return nil
}
