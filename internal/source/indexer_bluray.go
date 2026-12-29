package source

import (
	"fmt"

	"github.com/stuckj/mkvdup/internal/mmap"
	"golang.org/x/sys/unix"
)

// blurayTracks returns the elementary streams of a parsed M2TS to index,
// read through p: video, audio and subtitles. LPCM is indexed at fixed
// frame-aligned intervals, since it has no sync words; LPCM that cannot
// match an MKV (see blurayLPCMFormat) is not indexed.
func (idx *Indexer) blurayTracks(p esDataProvider, parser *MPEGTSParser) []*indexTrack {
	tracks := []*indexTrack{videoTrack(p, parser.TotalESSize(true))}
	for _, id := range parser.AudioSubStreams() {
		esSize := parser.AudioSubStreamESSize(id)
		codec := parser.SubStreamCodec(id)
		switch {
		case IsSubtitleCodec(codec):
			tracks = append(tracks, audioTrack(p, id, esSize, FindPGSSyncPoints))
		case codec == CodecLPCMAudio:
			frame := int64(parser.LPCMFrameSize(id))
			if frame == 0 {
				if idx.verboseWriter != nil {
					fmt.Fprintf(idx.verboseWriter, "  [blurayTracks] not indexing LPCM sub-stream %d: unsupported format\n", id)
				}
				continue
			}
			if t := audioTrack(p, id, esSize, nil); t != nil {
				t.grid = blurayLPCMIndexGrid(int(frame), parser.LPCMPESPayloadSize(id), idx.windowSize)
				tracks = append(tracks, t)
			}
		default:
			tracks = append(tracks, audioTrack(p, id, esSize, FindAudioSyncPoints))
		}
	}
	return tracks
}

// indexM2TSFile processes a Blu-ray M2TS file using ES-aware indexing.
// It reads the file twice: once to parse the TS structure and checksum it,
// and once to index the sync points of every elementary stream. Returns an
// error wrapping ErrNoMediaStreams, having added nothing to the index, for a
// file with no video or audio.
func (idx *Indexer) indexM2TSFile(fileIndex uint16, path string, size int64, progress func(int64)) (uint64, error) {
	report := func(done int64) {
		if progress != nil {
			progress(done)
		}
	}

	mmapFile, err := mmap.Open(path)
	if err != nil {
		return 0, fmt.Errorf("mmap open: %w", err)
	}
	mmapFile.Advise(unix.MADV_SEQUENTIAL)

	// Pass 1: parse and checksum (0% → 50%)
	parser := NewMPEGTSParser(mmapFile.Data())
	checksum, err := parser.ParseAndChecksum(func(processed, _ int64) {
		report(processed / 2)
	})
	if err != nil {
		mmapFile.Close()
		return 0, fmt.Errorf("parse MPEG-TS: %w", err)
	}

	// The mapping backs the parser, which the matcher reads through later.
	idx.index.MmapFiles = append(idx.index.MmapFiles, mmapFile)
	idx.index.ESReaders = append(idx.index.ESReaders, parser)

	// Pass 2: index every track (50% → 100%)
	idx.indexTracks(fileIndex, parser, idx.blurayTracks(parser, parser), func(fileOffset int64) {
		report(size/2 + fileOffset/2)
	})

	report(size)
	return checksum, nil
}

// indexBlurayISOFile processes a Blu-ray ISO file by finding M2TS regions
// within the ISO9660 filesystem and indexing each as a separate source file entry.
// Returns the number of source file entries created and the ISO checksum.
func (idx *Indexer) indexBlurayISOFile(startFileIndex uint16, path, relPath string, size int64, progress func(int64)) (int, uint64, error) {
	report := func(done int64) {
		if progress != nil {
			progress(done)
		}
	}

	// Find M2TS file extents within the ISO
	m2tsFiles, err := findBlurayM2TSInISO(path)
	if err != nil {
		return 0, 0, fmt.Errorf("find M2TS in ISO: %w", err)
	}
	if len(m2tsFiles) == 0 {
		return 0, 0, fmt.Errorf("no M2TS files found in Blu-ray ISO")
	}
	var m2tsTotal int64
	for _, m2ts := range m2tsFiles {
		m2tsTotal += m2ts.Size
	}
	// share scales a byte count within the M2TS regions to a third of size.
	share := func(n int64) int64 {
		if m2tsTotal == 0 {
			return 0
		}
		return int64(float64(n) / float64(m2tsTotal) * float64(size) / 3)
	}

	// Memory-map the entire ISO
	mmapFile, err := mmap.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("mmap open: %w", err)
	}
	// Don't close — stored in MmapFiles for later use
	idx.index.MmapFiles = append(idx.index.MmapFiles, mmapFile)

	mmapFile.Advise(unix.MADV_SEQUENTIAL)
	isoData := mmapFile.Data()

	// Phase 1: Parse all M2TS regions (0% → 33%)
	type parsedM2TS struct {
		adapter *isoM2TSAdapter
		extent  isoFileExtent
		done    int64 // bytes of M2TS regions before this one
	}
	var parsed []parsedM2TS

	var parsedBytes int64
	for _, m2ts := range m2tsFiles {
		var adapter *isoM2TSAdapter
		done := parsedBytes
		parsedBytes += m2ts.Size
		parseProgress := func(processed, _ int64) {
			report(share(done + processed))
		}

		if m2ts.Extents != nil {
			// Multi-extent UDF file: create virtual contiguous view
			// over the existing mmap sub-slices (zero-copy, no heap allocation)
			mr := newMultiRegionData(m2ts.Extents, isoData)

			parser := NewMPEGTSParserMultiRegion(mr)
			if err := parser.ParseWithProgress(parseProgress); err != nil {
				if idx.verboseWriter != nil {
					fmt.Fprintf(idx.verboseWriter, "  [indexBlurayISO] skipping %s: %v\n", m2ts.Name, err)
				}
				continue
			}
			adapter = newISOAdapterMultiExtent(parser, mr, m2ts.Extents)
		} else {
			// Contiguous file: use sub-slice of mmap'd ISO
			endOffset := m2ts.Offset + m2ts.Size
			if endOffset > int64(len(isoData)) {
				if idx.verboseWriter != nil {
					fmt.Fprintf(idx.verboseWriter, "  [indexBlurayISO] skipping %s: extent beyond ISO bounds (%d + %d > %d)\n",
						m2ts.Name, m2ts.Offset, m2ts.Size, len(isoData))
				}
				continue
			}

			m2tsData := isoData[m2ts.Offset:endOffset]
			parser := NewMPEGTSParser(m2tsData)
			if err := parser.ParseWithProgress(parseProgress); err != nil {
				if idx.verboseWriter != nil {
					fmt.Fprintf(idx.verboseWriter, "  [indexBlurayISO] skipping %s: %v\n", m2ts.Name, err)
				}
				continue
			}
			adapter = newISOAdapter(parser, isoData, m2ts.Offset)
		}

		parsed = append(parsed, parsedM2TS{adapter: adapter, extent: m2ts, done: done})
	}

	if len(parsed) == 0 {
		return 0, 0, fmt.Errorf("no valid M2TS streams found in Blu-ray ISO")
	}

	report(size / 3)

	// Phase 2: Checksum the full ISO (33% → 66%)
	checksum := checksumWithProgress(isoData, func(processed int64) {
		report(size/3 + processed/3)
	})

	// Phase 3: Index ES data from all M2TS regions (66% → 100%)
	entriesCreated := 0
	for _, p := range parsed {
		fileIndex := startFileIndex + uint16(entriesCreated)
		adapter := p.adapter

		// Store adapter as ESReader for this source file entry
		idx.index.ESReaders = append(idx.index.ESReaders, adapter)

		idx.indexTracks(fileIndex, adapter, idx.blurayTracks(adapter, adapter.parser), func(fileOffset int64) {
			report(2*size/3 + share(p.done+fileOffset))
		})

		// Add source file entry — all entries share the same ISO path, size, checksum
		idx.index.Files = append(idx.index.Files, File{
			RelativePath: relPath,
			Size:         size,
			Checksum:     checksum,
		})

		entriesCreated++
	}

	report(size)

	return entriesCreated, checksum, nil
}
