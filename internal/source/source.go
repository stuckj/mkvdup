// Package source provides functionality for indexing source media files (DVD and Blu-ray ISOs and folders).
package source

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/stuckj/mkvdup/internal/mmap"
	"github.com/stuckj/mkvdup/internal/security"
)

// Type represents the type of source media.
type Type int

// Source type constants.
const (
	TypeDVD    Type = iota // DVD ISO or VIDEO_TS folder
	TypeBluray             // Blu-ray ISO or BDMV folder
)

func (t Type) String() string {
	switch t {
	case TypeDVD:
		return "DVD"
	case TypeBluray:
		return "Blu-ray"
	default:
		return "Unknown"
	}
}

// ErrUnknownSourceType is returned when the source directory type cannot be determined.
var ErrUnknownSourceType = errors.New("unknown source type: directory contains no ISO, BDMV or VIDEO_TS structure")

// ErrMixedSourceLayouts is returned when a source directory holds more than one
// kind of disc layout, so which one to index would be a guess.
var ErrMixedSourceLayouts = errors.New("source directory contains more than one kind of source; give each disc its own directory")

// sourceLayout is one way a disc can be laid out in a source directory.
type sourceLayout int

const (
	layoutDVDISO sourceLayout = iota
	layoutBlurayISO
	layoutBDMVFolder
	layoutVideoTSFolder
)

func (l sourceLayout) String() string {
	switch l {
	case layoutDVDISO:
		return "DVD ISO"
	case layoutBlurayISO:
		return "Blu-ray ISO"
	case layoutBDMVFolder:
		return "BDMV folder"
	default:
		return "VIDEO_TS folder"
	}
}

func (l sourceLayout) sourceType() Type {
	if l == layoutBlurayISO || l == layoutBDMVFolder {
		return TypeBluray
	}
	return TypeDVD
}

// DetectType determines whether a directory holds a DVD or a Blu-ray. A DVD is
// an ISO or a VIDEO_TS folder; a Blu-ray is an ISO or a BDMV folder. ISOs are
// inspected for VIDEO_TS or BDMV content. A directory holding more than one of
// these layouts is rejected with ErrMixedSourceLayouts.
func DetectType(dir string) (Type, error) {
	layout, err := detectLayout(dir)
	if err != nil {
		return 0, err
	}
	return layout.sourceType(), nil
}

func detectLayout(dir string) (sourceLayout, error) {
	found := make(map[sourceLayout]bool)

	isos, err := findISOs(dir)
	if err != nil {
		return 0, err
	}
	for _, iso := range isos {
		isoType, err := detectISOType(iso)
		if err != nil || isoType == TypeDVD {
			// An unreadable ISO is treated as a DVD.
			found[layoutDVDISO] = true
		} else {
			found[layoutBlurayISO] = true
		}
	}

	m2ts, err := filepath.Glob(filepath.Join(dir, "BDMV", "STREAM", "*.m2ts"))
	if err != nil {
		return 0, err
	}
	if len(m2ts) > 0 {
		found[layoutBDMVFolder] = true
	}

	if _, ok := findVideoTSDir(dir); ok {
		found[layoutVideoTSFolder] = true
	}

	switch len(found) {
	case 0:
		return 0, ErrUnknownSourceType
	case 1:
		for l := range found {
			return l, nil
		}
	}
	var names []string
	for _, l := range []sourceLayout{layoutDVDISO, layoutBlurayISO, layoutBDMVFolder, layoutVideoTSFolder} {
		if found[l] {
			names = append(names, l.String())
		}
	}
	return 0, fmt.Errorf("%w (found %s in %s)", ErrMixedSourceLayouts, strings.Join(names, ", "), dir)
}

// findISOs returns the ISO files directly in dir and one directory level below.
func findISOs(dir string) ([]string, error) {
	isos, err := filepath.Glob(filepath.Join(dir, "*.iso"))
	if err != nil {
		return nil, err
	}
	subIsos, err := filepath.Glob(filepath.Join(dir, "*", "*.iso"))
	if err != nil {
		return nil, err
	}
	return append(isos, subIsos...), nil
}

// findVideoTSDir locates a DVD's VIDEO_TS folder: either a VIDEO_TS
// subdirectory of dir, or dir itself when it holds the IFO files. The returned
// path is relative to dir ("" for dir itself). Names match case-insensitively.
func findVideoTSDir(dir string) (string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if isDirEntry(dir, e) && strings.EqualFold(e.Name(), "VIDEO_TS") && dirHasExt(filepath.Join(dir, e.Name()), ".ifo") {
			return e.Name(), true
		}
	}
	for _, e := range entries {
		if !isDirEntry(dir, e) && strings.EqualFold(e.Name(), "VIDEO_TS.IFO") {
			return "", true
		}
	}
	return "", false
}

// isDirEntry reports whether a directory entry is a directory, following a
// symlink as ISO and BDMV detection do.
func isDirEntry(dir string, e os.DirEntry) bool {
	if e.Type()&os.ModeSymlink == 0 {
		return e.IsDir()
	}
	fi, err := os.Stat(filepath.Join(dir, e.Name()))
	return err == nil && fi.IsDir()
}

func dirHasExt(dir, ext string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !isDirEntry(dir, e) && strings.EqualFold(filepath.Ext(e.Name()), ext) {
			return true
		}
	}
	return false
}

// listVOBs returns the non-empty VOB files of a VIDEO_TS folder, relative to
// sourceDir, in disc order (VIDEO_TS.VOB, then each title set's VTS_nn_0 menu
// and VTS_nn_1..N title VOBs).
func listVOBs(sourceDir, vtsRel string) ([]string, error) {
	vtsDir := filepath.Join(sourceDir, vtsRel)
	entries, err := os.ReadDir(vtsDir)
	if err != nil {
		return nil, err
	}
	var vobs []string
	for _, e := range entries {
		if !strings.EqualFold(filepath.Ext(e.Name()), ".vob") {
			continue
		}
		info, err := os.Stat(filepath.Join(vtsDir, e.Name())) // follows symlinks
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() && info.Size() > 0 {
			vobs = append(vobs, e.Name())
		}
	}
	sort.Slice(vobs, func(i, j int) bool { return strings.ToUpper(vobs[i]) < strings.ToUpper(vobs[j]) })
	for i, name := range vobs {
		vobs[i] = filepath.Join(vtsRel, name)
	}
	return vobs, nil
}

// isVOBFile returns true if the path has a .vob extension.
func isVOBFile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".vob")
}

// detectISOType examines an ISO file to determine if it's a DVD or Blu-ray.
// DVDs have VIDEO_TS directory, Blu-rays have BDMV directory.
// Uses minimal reads to avoid loading the entire ISO into memory.
func detectISOType(isoPath string) (Type, error) {
	f, err := os.Open(isoPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	// ISO9660 primary volume descriptor is at sector 16 (2048 bytes per sector)
	// The root directory record is embedded in the volume descriptor at offset 156.
	const sectorSize = 2048
	const pvdOffset = 16 * sectorSize

	// Read the primary volume descriptor
	pvd := make([]byte, sectorSize)
	if _, err := f.ReadAt(pvd, pvdOffset); err != nil {
		return 0, err
	}

	// Check volume descriptor type (byte 0) and signature "CD001" (bytes 1-5)
	if pvd[0] != 1 || string(pvd[1:6]) != "CD001" {
		// No ISO9660 PVD. Check for UDF (Blu-ray ISOs from CloneBD).
		if isUDFImage(f) {
			return detectUDFISOType(f)
		}
		return TypeDVD, nil
	}

	// Root directory record is at offset 156, length at byte 0 of the record
	rootDirRecord := pvd[156:]
	if len(rootDirRecord) < 34 {
		return TypeDVD, nil
	}

	// Extract root directory extent location (bytes 2-5, little-endian)
	rootExtent := uint32(rootDirRecord[2]) | uint32(rootDirRecord[3])<<8 |
		uint32(rootDirRecord[4])<<16 | uint32(rootDirRecord[5])<<24
	// Extract root directory data length (bytes 10-13, little-endian)
	rootDataLen := uint32(rootDirRecord[10]) | uint32(rootDirRecord[11])<<8 |
		uint32(rootDirRecord[12])<<16 | uint32(rootDirRecord[13])<<24

	// Read the root directory
	// Limit to first 16KB to avoid reading huge directories
	if rootDataLen > 16*1024 {
		rootDataLen = 16 * 1024
	}
	rootDir := make([]byte, rootDataLen)
	if _, err := f.ReadAt(rootDir, int64(rootExtent)*sectorSize); err != nil {
		return 0, err
	}

	// Parse directory entries looking for VIDEO_TS or BDMV
	hasBDMV := false
	hasVideoTS := false

	offset := 0
	for offset < len(rootDir) {
		recLen := int(rootDir[offset])
		if recLen == 0 {
			// Move to next sector boundary
			nextSector := ((offset / sectorSize) + 1) * sectorSize
			if nextSector >= len(rootDir) {
				break
			}
			offset = nextSector
			continue
		}
		if offset+recLen > len(rootDir) {
			break
		}

		// Name length is at offset 32
		if offset+33 > len(rootDir) {
			break
		}
		nameLen := int(rootDir[offset+32])
		if offset+33+nameLen > len(rootDir) {
			break
		}

		// Extract and check the filename
		name := strings.ToUpper(string(rootDir[offset+33 : offset+33+nameLen]))
		// Strip version number (;1) if present
		if idx := strings.Index(name, ";"); idx >= 0 {
			name = name[:idx]
		}
		// Strip trailing dot if present
		name = strings.TrimSuffix(name, ".")

		if name == "BDMV" {
			hasBDMV = true
		}
		if name == "VIDEO_TS" {
			hasVideoTS = true
		}

		offset += recLen
	}

	// Blu-ray takes precedence if both are present
	if hasBDMV {
		return TypeBluray, nil
	}
	if hasVideoTS {
		return TypeDVD, nil
	}

	// Default to DVD for unrecognized ISOs
	return TypeDVD, nil
}

// File represents a source file within the source directory.
type File struct {
	RelativePath string // Path relative to source directory
	Size         int64
	Checksum     uint64 // xxhash of file for integrity
}

// Location represents a position within a source file where a hash was found.
type Location struct {
	FileIndex        uint16 // Index into Files array
	Offset           int64  // Offset within that file (or ES offset for MPEG-PS)
	IsVideo          bool   // For ES-based indexes: true for video ES, false for audio ES
	AudioSubStreamID byte   // For audio in MPEG-PS: sub-stream ID (0x80-0x87 = AC3, etc.)
}

// ESRangeConverter provides an interface for converting ES offsets to raw file offsets.
// This is used during dedup file creation to convert ES-based entries to raw-offset entries.
type ESRangeConverter interface {
	// RawRangesForESRegion returns the raw file ranges that contain the given ES region.
	// Each returned range represents a contiguous chunk of raw file data.
	// The sum of all returned range sizes equals the requested ES region size.
	// For video streams only - audio should use RawRangesForAudioSubStream.
	RawRangesForESRegion(esOffset int64, size int, isVideo bool) ([]RawRange, error)
	// RawRangesForAudioSubStream returns the raw file ranges for audio data from a specific sub-stream.
	RawRangesForAudioSubStream(subStreamID byte, esOffset int64, size int) ([]RawRange, error)
}

// ESReader provides an interface for reading elementary stream data from container files.
type ESReader interface {
	// ReadESData reads size bytes of ES data starting at esOffset.
	// The data is continuous ES data, with container headers stripped.
	// For video, this works as expected. For audio, use ReadAudioSubStreamData instead.
	ReadESData(esOffset int64, size int, isVideo bool) ([]byte, error)
	// ESOffsetToFileOffset converts an ES offset to a file offset and remaining bytes in that segment.
	ESOffsetToFileOffset(esOffset int64, isVideo bool) (fileOffset int64, remaining int)
	// TotalESSize returns the total size of the elementary stream.
	// For video, returns filtered video ES size. For audio, returns 0 - use AudioSubStreamESSize.
	TotalESSize(isVideo bool) int64
	// AudioSubStreams returns the list of audio sub-stream IDs in order of appearance.
	AudioSubStreams() []byte
	// AudioSubStreamESSize returns the ES size for a specific audio sub-stream.
	AudioSubStreamESSize(subStreamID byte) int64
	// ReadAudioSubStreamData reads audio data from a specific sub-stream.
	ReadAudioSubStreamData(subStreamID byte, esOffset int64, size int) ([]byte, error)
}

// PESRangeProvider provides access to PES payload ranges for building range maps.
// Both MPEGPSParser and MPEGTSParser implement this.
type PESRangeProvider interface {
	FilteredVideoRanges() []PESPayloadRange
	FilteredAudioRanges(subStreamID byte) []PESPayloadRange
	AudioSubStreams() []byte
}

// FileOffsetAdjuster provides a function to convert parser-relative FileOffset
// values to source-file-relative offsets for range map storage.
// Implemented by isoM2TSAdapter where the parser operates on a sub-region
// of the ISO and FileOffset values need to be adjusted to ISO-relative.
type FileOffsetAdjuster interface {
	FileOffsetConverter() func(int64) int64
}

// RawReader provides an interface for reading raw file data.
type RawReader interface {
	ReadAt(buf []byte, offset int64) (int, error)
	// Slice returns a zero-copy slice of the underlying data.
	// Returns nil if offset is out of range.
	Slice(offset int64, size int) []byte
	Len() int
	Close() error
}

// Index holds the hash-to-location mapping for fast lookup of byte sequences.
type Index struct {
	// HashToLocations maps from xxhash to list of locations where that hash was found
	HashToLocations map[uint64][]Location

	// SourceDir is the path to the source directory
	SourceDir string

	// SourceType indicates whether this is DVD or Blu-ray
	SourceType Type

	// Files lists all media files in the source
	Files []File

	// WindowSize is the number of bytes used for hashing
	WindowSize int

	// ESReaders provides ES-aware reading for each file (nil for raw files)
	// For MPEG-PS files, this allows reading continuous ES data.
	ESReaders []ESReader

	// FileESReaders holds one ES reader per entry in Files when ESReaders
	// are instead matching streams spanning several files: a VIDEO_TS folder
	// is matched as a single stream (ESReaders[0]) over all its VOBs, which
	// also implements ESSegmenter. Nil when ESReaders line up with Files.
	FileESReaders []ESReader

	// RawReaders provides raw file reading for each file.
	// Used when raw file indexing is enabled.
	RawReaders []RawReader

	// MmapFiles holds the mmap file handles for proper cleanup.
	// These back the ESReaders for MPEG-PS files.
	MmapFiles []*mmap.File

	// UsesESOffsets indicates whether Location.Offset values are ES offsets
	// rather than raw file offsets. True for DVD (MPEG-PS) sources.
	UsesESOffsets bool

	// sortOnce ensures SortLocationsByOffset runs only once.
	sortOnce sync.Once
}

// PerFileESReaders returns one ES reader per entry in Files, for converting
// entries that reference individual files.
func (idx *Index) PerFileESReaders() []ESReader {
	if idx.FileESReaders != nil {
		return idx.FileESReaders
	}
	return idx.ESReaders
}

// LPCMSampleSize returns the size in bytes of the samples at loc when it is
// in an LPCM stream, or 0: 2 for any DVD LPCM sub-stream (0xA0-0xA7), and
// for Blu-ray the size of a stream that reads return byte-swapped to
// little-endian. A match against it must cover whole samples, and its entry
// is flagged so that reconstruction swaps the bytes stored on disc.
func (idx *Index) LPCMSampleSize(loc Location) int {
	if loc.IsVideo {
		return 0
	}
	if idx.SourceType == TypeDVD {
		if IsLPCMSubStreamID(loc.AudioSubStreamID) {
			return 2
		}
		return 0
	}
	if int(loc.FileIndex) < len(idx.ESReaders) {
		if r, ok := idx.ESReaders[loc.FileIndex].(interface{ LPCMSampleSize(byte) int }); ok {
			return r.LPCMSampleSize(loc.AudioSubStreamID)
		}
	}
	return 0
}

// NewIndex creates a new empty Index for the given source directory.
func NewIndex(sourceDir string, sourceType Type, windowSize int) *Index {
	return &Index{
		HashToLocations: make(map[uint64][]Location),
		SourceDir:       sourceDir,
		SourceType:      sourceType,
		WindowSize:      windowSize,
	}
}

// SortLocationsByOffset sorts all location slices by (FileIndex, Offset).
// Offsets are per elementary stream, so locations in different streams can
// tie; those are ordered video first, then by sub-stream ID, which keeps the
// order independent of the order the indexer found them in.
// This is a one-time cost at match setup time that enables binary search
// for nearby locations during matching. Must be called before concurrent access.
func (idx *Index) SortLocationsByOffset() {
	idx.sortOnce.Do(func() {
		for hash, locs := range idx.HashToLocations {
			if len(locs) > 1 {
				sort.Slice(locs, func(i, j int) bool {
					a, b := locs[i], locs[j]
					if a.FileIndex != b.FileIndex {
						return a.FileIndex < b.FileIndex
					}
					if a.Offset != b.Offset {
						return a.Offset < b.Offset
					}
					if a.IsVideo != b.IsVideo {
						return a.IsVideo
					}
					return a.AudioSubStreamID < b.AudioSubStreamID
				})
				idx.HashToLocations[hash] = locs
			}
		}
	})
}

// EnumerateMediaFiles returns the list of media files to index based on
// source type, as paths relative to dir.
//
// When running as root, every file must resolve, through any symlinks, to a
// path inside dir: the dedup reader refuses other source files when it runs
// as root (security.CheckPathConfinement), so indexing one would only fail
// at verification after all the matching work.
func EnumerateMediaFiles(dir string, sourceType Type) ([]string, error) {
	files, err := enumerateMediaFiles(dir, sourceType)
	if err != nil {
		return nil, err
	}
	for _, rel := range files {
		if _, err := security.CheckPathConfinement(dir, rel); err != nil {
			return nil, fmt.Errorf("%w; when running as root, use the directory that holds the source files as the source directory instead of a symlink to them", err)
		}
	}
	return files, nil
}

func enumerateMediaFiles(dir string, sourceType Type) ([]string, error) {
	var files []string

	switch sourceType {
	case TypeDVD:
		// A VIDEO_TS folder's paths are already relative to dir.
		if vtsRel, ok := findVideoTSDir(dir); ok {
			return listVOBs(dir, vtsRel)
		}
		isos, err := findISOs(dir)
		if err != nil {
			return nil, err
		}
		files = append(files, isos...)

	case TypeBluray:
		// Look for m2ts files in BDMV/STREAM (extracted Blu-ray)
		m2ts, err := filepath.Glob(filepath.Join(dir, "BDMV", "STREAM", "*.m2ts"))
		if err != nil {
			return nil, err
		}
		files = append(files, m2ts...)

		// If no extracted M2TS files, look for Blu-ray ISOs
		if len(files) == 0 {
			isos, err := filepath.Glob(filepath.Join(dir, "*.iso"))
			if err != nil {
				return nil, err
			}
			files = append(files, isos...)

			// Also check subdirectory (same pattern as DVD)
			isos, err = filepath.Glob(filepath.Join(dir, "*", "*.iso"))
			if err != nil {
				return nil, err
			}
			files = append(files, isos...)
		}
	}

	// Convert to relative paths
	relFiles := make([]string, 0, len(files))
	for _, f := range files {
		rel, err := filepath.Rel(dir, f)
		if err != nil {
			return nil, err
		}
		relFiles = append(relFiles, rel)
	}

	return relFiles, nil
}

// GetFileInfo returns size information for a file.
func GetFileInfo(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// ReadRawDataAt reads raw data from the source file at the given location.
// This is used for raw file indexing (non-ES mode).
// Note: This copies data. Prefer RawSlice for zero-copy access.
func (idx *Index) ReadRawDataAt(loc Location, size int) ([]byte, error) {
	if int(loc.FileIndex) >= len(idx.RawReaders) || idx.RawReaders[loc.FileIndex] == nil {
		return nil, errors.New("no raw reader for file")
	}
	buf := make([]byte, size)
	n, err := idx.RawReaders[loc.FileIndex].ReadAt(buf, loc.Offset)
	if err != nil && n < size {
		return buf[:n], err
	}
	return buf[:n], nil
}

// RawSlice returns a zero-copy slice of raw data at the given location.
// Returns nil if the location is out of range.
func (idx *Index) RawSlice(loc Location, size int) []byte {
	if int(loc.FileIndex) >= len(idx.RawReaders) || idx.RawReaders[loc.FileIndex] == nil {
		return nil
	}
	return idx.RawReaders[loc.FileIndex].Slice(loc.Offset, size)
}
