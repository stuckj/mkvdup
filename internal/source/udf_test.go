package source

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// buildTestUDFBlurayISO creates a minimal UDF (Type 1 physical partition)
// filesystem containing a BDMV/STREAM/ directory with a single M2TS file.
// Returns the raw ISO bytes. This uses no ISO9660 bridge — sector 16
// contains VRS markers instead of a PVD.
//
// UDF layout (2048-byte sectors):
//
//	Sector  0-15:  System area (zeros)
//	Sector 16:     BEA01 (Volume Recognition Sequence)
//	Sector 17:     NSR03 (UDF 2.x marker)
//	Sector 18:     TEA01 (VRS terminator)
//	Sector 32-34:  Volume Descriptor Sequence (Partition Desc, LVD, Terminator)
//	Sector 256:    Anchor Volume Descriptor Pointer (→ VDS at sector 32)
//	Sector 257:    File Set Descriptor (→ root at sector 258)
//	Sector 258:    Root directory File Entry (→ dir data at sector 259)
//	Sector 259:    Root directory FIDs (contains BDMV)
//	Sector 260:    BDMV File Entry (→ dir data at sector 261)
//	Sector 261:    BDMV directory FIDs (contains STREAM)
//	Sector 262:    STREAM File Entry (→ dir data at sector 263)
//	Sector 263:    STREAM directory FIDs (contains 00000.M2TS)
//	Sector 264:    00000.M2TS File Entry (→ data at sector 265+)
//	Sector 265+:   M2TS file data
//
// Partition starts at sector 257 (all logical blocks are relative to this).
func buildTestUDFBlurayISO(m2tsData []byte) []byte {
	const sector = 2048
	const partStart = 257 // partition start sector

	m2tsStartSector := 265
	m2tsSectors := (len(m2tsData) + sector - 1) / sector
	totalSectors := m2tsStartSector + m2tsSectors
	if totalSectors < 266 {
		totalSectors = 266
	}

	iso := make([]byte, totalSectors*sector)

	// --- Volume Recognition Sequence (sectors 16-18) ---
	writeVRSDescriptor(iso[16*sector:], "BEA01")
	writeVRSDescriptor(iso[17*sector:], "NSR03")
	writeVRSDescriptor(iso[18*sector:], "TEA01")

	// --- VDS: Partition Descriptor (sector 32) ---
	writeUDFPartitionDesc(iso[32*sector:], 32, 0, uint32(partStart))

	// --- VDS: Logical Volume Descriptor (sector 33) ---
	// FSD at logical block 0 (= physical sector partStart + 0 = 257), partition ref 0
	writeUDFLogicalVolumeDesc(iso[33*sector:], 33, uint32(sector), 0, 0)

	// --- VDS: Terminating Descriptor (sector 34) ---
	writeUDFTag(iso[34*sector:], 8, 34)

	// --- AVDP at sector 256 ---
	writeUDFAVDP(iso[256*sector:], 32, 3*sector) // VDS at sector 32, length 3 sectors

	// --- File Set Descriptor (sector 257 = partition LB 0) ---
	// Root directory ICB at LB 1 (= sector 258), partition ref 0
	writeUDFFSD(iso[257*sector:], 0, 1, 0)

	// --- Root directory ---
	// File Entry at sector 258 (LB 1), dir data at LB 2 (sector 259), size = 1 sector
	writeUDFFileEntry(iso[258*sector:], 1, 4, uint64(sector), 0, 2, uint32(sector))
	// FIDs: parent + BDMV (pointing to LB 3 = sector 260)
	writeRootDirFIDs(iso[259*sector:], 2, 3, 0)

	// --- BDMV directory ---
	// File Entry at sector 260 (LB 3), dir data at LB 4 (sector 261), size = 1 sector
	writeUDFFileEntry(iso[260*sector:], 3, 4, uint64(sector), 0, 4, uint32(sector))
	// FIDs: parent + STREAM (pointing to LB 5 = sector 262)
	writeBDMVDirFIDs(iso[261*sector:], 4, 5, 0)

	// --- STREAM directory ---
	// File Entry at sector 262 (LB 5), dir data at LB 6 (sector 263), size = 1 sector
	writeUDFFileEntry(iso[262*sector:], 5, 4, uint64(sector), 0, 6, uint32(sector))
	// FIDs: parent + 00000.M2TS (pointing to LB 7 = sector 264)
	writeSTREAMDirFIDs(iso[263*sector:], 6, 7, 0)

	// --- 00000.M2TS File Entry at sector 264 (LB 7) ---
	m2tsLB := uint32(m2tsStartSector - partStart) // logical block within partition
	writeUDFFileEntry(iso[264*sector:], 7, 5, uint64(len(m2tsData)), 0, m2tsLB, uint32(len(m2tsData)))

	// --- M2TS data at sector 265+ ---
	copy(iso[m2tsStartSector*sector:], m2tsData)

	return iso
}

// --- UDF structure writers for test ISO construction ---

// writeVRSDescriptor writes a Volume Recognition Sequence descriptor.
func writeVRSDescriptor(buf []byte, ident string) {
	buf[0] = 0 // Structure Type
	copy(buf[1:6], []byte(ident))
	buf[6] = 1 // Version
}

// writeUDFTag writes a 16-byte UDF descriptor tag.
func writeUDFTag(buf []byte, tagID uint16, tagLocation uint32) {
	binary.LittleEndian.PutUint16(buf[0:2], tagID)
	binary.LittleEndian.PutUint16(buf[2:4], 2)  // Descriptor Version
	binary.LittleEndian.PutUint16(buf[6:8], 0)  // Descriptor CRC Length
	binary.LittleEndian.PutUint16(buf[8:10], 0) // Descriptor CRC
	binary.LittleEndian.PutUint32(buf[12:16], tagLocation)
	// Compute tag checksum (sum of bytes 0-3 + 5-15, skipping byte 4)
	var sum byte
	for i := 0; i < 16; i++ {
		if i == 4 {
			continue
		}
		sum += buf[i]
	}
	buf[4] = sum
}

// writeUDFAVDP writes an Anchor Volume Descriptor Pointer.
func writeUDFAVDP(buf []byte, vdsLocation uint32, vdsLength int) {
	writeUDFTag(buf, udfTagAVDP, 256)
	// Main VDS extent at offset 16
	binary.LittleEndian.PutUint32(buf[16:20], uint32(vdsLength))
	binary.LittleEndian.PutUint32(buf[20:24], vdsLocation)
	// Recompute tag checksum
	recomputeTagChecksum(buf)
}

// writeUDFPartitionDesc writes a Partition Descriptor.
func writeUDFPartitionDesc(buf []byte, tagLoc uint32, partNum uint16, startSector uint32) {
	writeUDFTag(buf, udfTagPartitionDesc, tagLoc)
	binary.LittleEndian.PutUint16(buf[22:24], partNum)
	binary.LittleEndian.PutUint32(buf[188:192], startSector)
	recomputeTagChecksum(buf)
}

// writeUDFLogicalVolumeDesc writes a Logical Volume Descriptor with a
// Type 1 physical partition map.
func writeUDFLogicalVolumeDesc(buf []byte, tagLoc uint32, blockSize uint32, fsdLB uint32, fsdPartRef uint16) {
	writeUDFTag(buf, udfTagLogicalVolume, tagLoc)
	binary.LittleEndian.PutUint32(buf[212:216], blockSize)

	// FSD location at offset 248 (long_ad: 4B length + 4B location + 2B partRef + 6B impl)
	binary.LittleEndian.PutUint32(buf[248:252], blockSize) // length = 1 block
	binary.LittleEndian.PutUint32(buf[252:256], fsdLB)
	binary.LittleEndian.PutUint16(buf[256:258], fsdPartRef)

	// Partition map table at offset 440
	// Type 1 partition map: 6 bytes
	mapTableLen := uint32(6)
	numMaps := uint32(1)
	binary.LittleEndian.PutUint32(buf[264:268], mapTableLen)
	binary.LittleEndian.PutUint32(buf[268:272], numMaps)

	// Type 1 map: type=1, length=6, volSeqNum=1, partNum=0
	buf[440] = 1                                   // Type
	buf[441] = 6                                   // Length
	binary.LittleEndian.PutUint16(buf[442:444], 1) // Volume Sequence Number
	binary.LittleEndian.PutUint16(buf[444:446], 0) // Partition Number

	recomputeTagChecksum(buf)
}

// writeUDFFSD writes a File Set Descriptor.
func writeUDFFSD(buf []byte, tagLoc uint32, rootICBLB uint32, rootICBPartRef uint16) {
	writeUDFTag(buf, udfTagFileSetDesc, tagLoc)
	// Root directory ICB at offset 400 (long_ad)
	binary.LittleEndian.PutUint32(buf[400:404], 2048)      // length
	binary.LittleEndian.PutUint32(buf[404:408], rootICBLB) // location
	binary.LittleEndian.PutUint16(buf[408:410], rootICBPartRef)
	recomputeTagChecksum(buf)
}

// writeUDFFileEntry writes a File Entry (tag 261).
// fileType: 4=directory, 5=regular file
// allocType: 0=short_ad, 1=long_ad
// allocLB/allocLen: single extent location and length
func writeUDFFileEntry(buf []byte, tagLoc uint32, fileType byte, infoLen uint64, allocType byte, allocLB uint32, allocLen uint32) {
	writeUDFTag(buf, udfTagFileEntry, tagLoc)

	// ICB Tag at offset 16 (20 bytes)
	// File type at offset 27 (= 16 + 11)
	buf[27] = fileType
	// ICB flags (alloc type) at offset 34-35 (= 16 + 18-19)
	binary.LittleEndian.PutUint16(buf[34:36], uint16(allocType))

	// Information Length at offset 56 (8 bytes)
	binary.LittleEndian.PutUint64(buf[56:64], infoLen)

	// For tag 261 (ECMA-167 14.9): L_EA at 168, L_AD at 172
	// Allocation descriptors start at offset 176 + L_EA
	if allocType == 0 {
		// short_ad: 8 bytes
		binary.LittleEndian.PutUint32(buf[168:172], 0) // L_EA (extended attributes length)
		binary.LittleEndian.PutUint32(buf[172:176], 8) // L_AD (allocation descriptors length)
		// short_ad at offset 176
		binary.LittleEndian.PutUint32(buf[176:180], allocLen)
		binary.LittleEndian.PutUint32(buf[180:184], allocLB)
	}

	recomputeTagChecksum(buf)
}

// writeRootDirFIDs writes root directory FIDs: parent entry + "BDMV" directory.
func writeRootDirFIDs(buf []byte, tagLoc uint32, bdmvLB uint32, bdmvPartRef uint16) {
	off := 0
	// Parent entry (characteristics 0x0A = parent + directory)
	off += writeUDFFID(buf[off:], tagLoc, 0x0A, udfLongAD{Length: 2048, Location: 0}, "")
	// BDMV directory entry
	off += writeUDFFID(buf[off:], tagLoc, 0x02, udfLongAD{Length: 2048, Location: bdmvLB, PartRef: bdmvPartRef}, "BDMV")
	_ = off
}

// writeBDMVDirFIDs writes BDMV directory FIDs: parent entry + "STREAM" directory.
func writeBDMVDirFIDs(buf []byte, tagLoc uint32, streamLB uint32, streamPartRef uint16) {
	off := 0
	off += writeUDFFID(buf[off:], tagLoc, 0x0A, udfLongAD{Length: 2048, Location: 0}, "")
	off += writeUDFFID(buf[off:], tagLoc, 0x02, udfLongAD{Length: 2048, Location: streamLB, PartRef: streamPartRef}, "STREAM")
	_ = off
}

// writeSTREAMDirFIDs writes STREAM directory FIDs: parent + "00000.M2TS" file.
func writeSTREAMDirFIDs(buf []byte, tagLoc uint32, m2tsLB uint32, m2tsPartRef uint16) {
	off := 0
	off += writeUDFFID(buf[off:], tagLoc, 0x0A, udfLongAD{Length: 2048, Location: 0}, "")
	off += writeUDFFID(buf[off:], tagLoc, 0x00, udfLongAD{Length: 2048, Location: m2tsLB, PartRef: m2tsPartRef}, "00000.M2TS")
	_ = off
}

// writeUDFFID writes a File Identifier Descriptor and returns the total padded length.
func writeUDFFID(buf []byte, tagLoc uint32, characteristics byte, icb udfLongAD, name string) int {
	writeUDFTag(buf, udfTagFID, tagLoc)

	buf[18] = characteristics

	// Encode name as UDF d-string (compression ID 8 = 8-bit)
	var nameBytes []byte
	if name != "" {
		nameBytes = make([]byte, 1+len(name))
		nameBytes[0] = 8 // compression ID
		copy(nameBytes[1:], name)
	}
	buf[19] = byte(len(nameBytes))

	// ICB at offset 20 (16-byte long_ad)
	binary.LittleEndian.PutUint32(buf[20:24], icb.Length)
	binary.LittleEndian.PutUint32(buf[24:28], icb.Location)
	binary.LittleEndian.PutUint16(buf[28:30], icb.PartRef)

	// L_IU (implementation use length) at offset 36
	binary.LittleEndian.PutUint16(buf[36:38], 0)

	// Name starts at offset 38 + L_IU = 38
	copy(buf[38:], nameBytes)

	recomputeTagChecksum(buf)

	// Total length padded to 4-byte boundary
	fidLen := 38 + len(nameBytes)
	fidLen = (fidLen + 3) &^ 3
	return fidLen
}

// recomputeTagChecksum updates the tag checksum byte (offset 4) for a
// UDF descriptor tag.
func recomputeTagChecksum(buf []byte) {
	if len(buf) < 16 {
		return
	}
	var sum byte
	for i := 0; i < 16; i++ {
		if i == 4 {
			continue
		}
		sum += buf[i]
	}
	buf[4] = sum
}

// --- Tests ---

func TestIsUDFImage(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "test.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if !isUDFImage(f) {
		t.Error("expected isUDFImage to return true for UDF ISO")
	}
}

func TestIsUDFImage_NotUDF(t *testing.T) {
	// A regular ISO9660 image should not be detected as UDF
	m2tsData := buildBasicM2TSData()
	isoData := buildTestBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "test.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if isUDFImage(f) {
		t.Error("expected isUDFImage to return false for ISO9660 ISO")
	}
}

func TestFindBlurayM2TSInUDF(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "test.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	extents, err := findBlurayM2TSInUDF(f)
	if err != nil {
		t.Fatal(err)
	}

	if len(extents) != 1 {
		t.Fatalf("expected 1 M2TS file, got %d", len(extents))
	}

	e := extents[0]
	if e.Name != "00000.M2TS" {
		t.Errorf("expected name 00000.M2TS, got %q", e.Name)
	}
	if e.Offset != 265*2048 {
		t.Errorf("expected offset %d, got %d", 265*2048, e.Offset)
	}
	if e.Size != int64(len(m2tsData)) {
		t.Errorf("expected size %d, got %d", len(m2tsData), e.Size)
	}
}

func TestDetectType_UDFBlurayISO(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "movie.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	typ, err := DetectType(dir)
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeBluray {
		t.Errorf("expected TypeBluray, got %v", typ)
	}
}

func TestEnumerateMediaFiles_UDFBlurayISO(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "movie.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	files, err := EnumerateMediaFiles(dir, TypeBluray)
	if err != nil {
		t.Fatal(err)
	}

	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}
	if files[0] != "movie.iso" {
		t.Errorf("expected movie.iso, got %q", files[0])
	}
}

func TestISOAdapterAdjustsOffsets_UDF(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	parser := NewMPEGTSParser(m2tsData)
	if err := parser.Parse(); err != nil {
		t.Fatal(err)
	}

	baseOffset := int64(265 * 2048) // UDF ISO offset
	fullISO := make([]byte, int(baseOffset)+len(m2tsData))
	copy(fullISO[baseOffset:], m2tsData)

	adapter := newISOAdapter(parser, fullISO, baseOffset)

	// VideoRangeList should return parser's ranges directly (zero-copy)
	parserRanges := collectRanges(parser.VideoRangeList())
	adapterRanges := collectRanges(adapter.VideoRangeList())

	if len(adapterRanges) != len(parserRanges) {
		t.Fatalf("range count mismatch: parser=%d, adapter=%d", len(parserRanges), len(adapterRanges))
	}

	for i, pr := range parserRanges {
		ar := adapterRanges[i]
		if ar.FileOffset != pr.FileOffset {
			t.Errorf("range %d: expected parser-relative FileOffset %d, got %d", i, pr.FileOffset, ar.FileOffset)
		}
	}

	// FileOffsetConverter should add baseOffset
	conv := adapter.FileOffsetConverter()
	for i, pr := range parserRanges {
		isoOff := conv(pr.FileOffset)
		expected := pr.FileOffset + baseOffset
		if isoOff != expected {
			t.Errorf("range %d: FileOffsetConverter(%d) = %d, want %d", i, pr.FileOffset, isoOff, expected)
		}
	}
}

func TestISOAdapterMultiExtentAdjustsOffsets(t *testing.T) {
	m2tsData := buildBasicM2TSData()

	// Place all M2TS data in the first extent and use a second empty-ish extent
	// to exercise the multi-extent offset mapping. Since the data is small (6 packets),
	// putting it all in extent 1 avoids packet-detection issues on tiny chunks.
	ext1Offset := int64(1000 * 2048) // First extent at sector 1000
	ext2Offset := int64(5000 * 2048) // Second extent at sector 5000 (non-contiguous)
	ext2Len := int64(192)            // One empty packet's worth

	fullISO := make([]byte, int(ext2Offset)+int(ext2Len)+2048)
	copy(fullISO[ext1Offset:], m2tsData)

	extents := []isoPhysicalRange{
		{ISOOffset: ext1Offset, Length: int64(len(m2tsData))},
		{ISOOffset: ext2Offset, Length: ext2Len},
	}

	mr := newMultiRegionData(extents, fullISO)
	parser := NewMPEGTSParserMultiRegion(mr)
	if err := parser.Parse(); err != nil {
		t.Fatal(err)
	}

	adapter := newISOAdapterMultiExtent(parser, mr, extents)

	// VideoRangeList should return parser's ranges directly (zero-copy)
	parserRanges := collectRanges(parser.VideoRangeList())
	adapterRanges := collectRanges(adapter.VideoRangeList())

	if len(adapterRanges) != len(parserRanges) {
		t.Fatalf("range count mismatch: parser=%d, adapter=%d", len(parserRanges), len(adapterRanges))
	}

	for i, pr := range parserRanges {
		ar := adapterRanges[i]
		if ar.FileOffset != pr.FileOffset {
			t.Errorf("range %d: expected parser-relative FileOffset %d, got %d",
				i, pr.FileOffset, ar.FileOffset)
		}
		if ar.Size != pr.Size || ar.ESOffset != pr.ESOffset {
			t.Errorf("range %d: Size or ESOffset changed", i)
		}
	}

	// FileOffsetConverter should map assembled offsets to ISO offsets
	conv := adapter.FileOffsetConverter()
	for i, pr := range parserRanges {
		isoOff := conv(pr.FileOffset)
		// All data is in extent 1, so ISO offset = ext1Offset + assembled offset
		expectedISOOffset := ext1Offset + pr.FileOffset
		if isoOff != expectedISOOffset {
			t.Errorf("range %d: FileOffsetConverter(%d) = %d, want %d",
				i, pr.FileOffset, isoOff, expectedISOOffset)
		}
	}

	// Verify DataSlice with parser-relative offsets returns correct data
	for i, pr := range parserRanges {
		data := adapter.DataSlice(pr.FileOffset, pr.Size)
		expected := mr.Slice(pr.FileOffset, pr.FileOffset+int64(pr.Size))
		if len(data) != len(expected) {
			t.Fatalf("range %d: DataSlice len=%d, expected %d", i, len(data), len(expected))
		}
		for j := range data {
			if data[j] != expected[j] {
				t.Errorf("range %d: DataSlice[%d] = 0x%02X, expected 0x%02X", i, j, data[j], expected[j])
				break
			}
		}
	}
}

func TestIndexBlurayUDFISO(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "movie.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	indexer, err := NewIndexer(dir, DefaultWindowSize)
	if err != nil {
		t.Fatal(err)
	}

	if indexer.SourceType() != TypeBluray {
		t.Fatalf("expected TypeBluray, got %v", indexer.SourceType())
	}

	if err := indexer.Build(nil); err != nil {
		t.Fatal(err)
	}

	index := indexer.Index()
	defer index.Close()

	if len(index.Files) == 0 {
		t.Fatal("expected at least one source file entry")
	}

	for i, f := range index.Files {
		if f.RelativePath != "movie.iso" {
			t.Errorf("file %d: expected RelativePath movie.iso, got %q", i, f.RelativePath)
		}
	}

	if !index.UsesESOffsets {
		t.Error("expected UsesESOffsets=true")
	}
}

func TestDetectBlurayCodecsFromUDFISO(t *testing.T) {
	m2tsData := buildBasicM2TSData()
	isoData := buildTestUDFBlurayISO(m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "movie.iso")
	if err := os.WriteFile(isoPath, isoData, 0644); err != nil {
		t.Fatal(err)
	}

	codecs, err := detectBlurayCodecsFromFile(isoPath)
	if err != nil {
		t.Fatal(err)
	}

	if len(codecs.VideoCodecs) != 1 || codecs.VideoCodecs[0] != CodecH264Video {
		t.Errorf("expected H.264 video codec, got %v", codecs.VideoCodecs)
	}
	if len(codecs.AudioCodecs) != 1 || codecs.AudioCodecs[0] != CodecAC3Audio {
		t.Errorf("expected AC3 audio codec, got %v", codecs.AudioCodecs)
	}
}

func TestResolveAllExtents_AllocExtentChaining(t *testing.T) {
	// Test that type-3 allocation extent descriptors (continuation chains)
	// are followed correctly. Build a minimal UDF ISO where the M2TS File Entry
	// has a type-3 short_ad pointing to a tag-258 block with the real data extent.
	//
	// Layout (extends buildTestUDFBlurayISO):
	//   Sector 264: M2TS File Entry with type-3 short_ad → LB 8 (sector 265)
	//   Sector 265: Allocation Extent Descriptor (tag 258) with actual data short_ad
	//   Sector 266+: M2TS file data
	const sector = 2048
	const partStart = 257

	m2tsData := buildBasicM2TSData()
	m2tsStartSector := 266
	m2tsSectors := (len(m2tsData) + sector - 1) / sector
	totalSectors := m2tsStartSector + m2tsSectors
	if totalSectors < 267 {
		totalSectors = 267
	}

	iso := make([]byte, totalSectors*sector)

	// Standard UDF boilerplate (same as buildTestUDFBlurayISO)
	writeVRSDescriptor(iso[16*sector:], "BEA01")
	writeVRSDescriptor(iso[17*sector:], "NSR03")
	writeVRSDescriptor(iso[18*sector:], "TEA01")
	writeUDFPartitionDesc(iso[32*sector:], 32, 0, uint32(partStart))
	writeUDFLogicalVolumeDesc(iso[33*sector:], 33, uint32(sector), 0, 0)
	writeUDFTag(iso[34*sector:], 8, 34)
	writeUDFAVDP(iso[256*sector:], 32, 3*sector)
	writeUDFFSD(iso[257*sector:], 0, 1, 0)

	// Directory structure (same as standard test)
	writeUDFFileEntry(iso[258*sector:], 1, 4, uint64(sector), 0, 2, uint32(sector))
	writeRootDirFIDs(iso[259*sector:], 2, 3, 0)
	writeUDFFileEntry(iso[260*sector:], 3, 4, uint64(sector), 0, 4, uint32(sector))
	writeBDMVDirFIDs(iso[261*sector:], 4, 5, 0)
	writeUDFFileEntry(iso[262*sector:], 5, 4, uint64(sector), 0, 6, uint32(sector))
	writeSTREAMDirFIDs(iso[263*sector:], 6, 7, 0)

	// M2TS File Entry at sector 264 (LB 7):
	// Instead of a normal data extent, write a type-3 short_ad pointing to
	// LB 8 (sector 265) which contains the Allocation Extent Descriptor.
	fe := iso[264*sector:]
	writeUDFTag(fe, udfTagFileEntry, 7)
	fe[27] = 5                                  // file type = regular file
	binary.LittleEndian.PutUint16(fe[34:36], 0) // alloc type = short_ad
	binary.LittleEndian.PutUint64(fe[56:64], uint64(len(m2tsData)))
	binary.LittleEndian.PutUint32(fe[168:172], 0) // L_EA
	binary.LittleEndian.PutUint32(fe[172:176], 8) // L_AD = 8 (one short_ad)
	// Type-3 short_ad: upper 2 bits = 3 (0xC0000000), length = sector, position = LB 8
	type3Length := uint32(0xC0000000) | uint32(sector)
	binary.LittleEndian.PutUint32(fe[176:180], type3Length)
	binary.LittleEndian.PutUint32(fe[180:184], 8) // LB 8 = sector 265
	recomputeTagChecksum(fe)

	// Allocation Extent Descriptor (tag 258) at sector 265 (LB 8):
	// Contains the actual data extent as a short_ad.
	aed := iso[265*sector:]
	writeUDFTag(aed, 258, 8)
	binary.LittleEndian.PutUint32(aed[16:20], 0) // previous alloc extent location
	binary.LittleEndian.PutUint32(aed[20:24], 8) // L_AD = 8 (one short_ad)
	// Data short_ad: type 0 (recorded+allocated), pointing to M2TS data at LB 9
	m2tsLB := uint32(m2tsStartSector - partStart)
	binary.LittleEndian.PutUint32(aed[24:28], uint32(len(m2tsData))) // length (type 0)
	binary.LittleEndian.PutUint32(aed[28:32], m2tsLB)                // position
	recomputeTagChecksum(aed)

	// M2TS data at sector 266+
	copy(iso[m2tsStartSector*sector:], m2tsData)

	// Write to temp file and test
	dir := t.TempDir()
	isoPath := filepath.Join(dir, "chained.iso")
	if err := os.WriteFile(isoPath, iso, 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	extents, err := findBlurayM2TSInUDF(f)
	if err != nil {
		t.Fatalf("findBlurayM2TSInUDF() error = %v", err)
	}

	if len(extents) != 1 {
		t.Fatalf("expected 1 M2TS file, got %d", len(extents))
	}

	e := extents[0]
	if e.Name != "00000.M2TS" {
		t.Errorf("expected name 00000.M2TS, got %q", e.Name)
	}
	expectedOffset := int64(m2tsStartSector) * int64(sector)
	if e.Offset != expectedOffset {
		t.Errorf("expected offset %d, got %d", expectedOffset, e.Offset)
	}
	if e.Size != int64(len(m2tsData)) {
		t.Errorf("expected size %d, got %d", len(m2tsData), e.Size)
	}
}

func TestResolveAllExtents_AllocExtentChaining_LongAD(t *testing.T) {
	// Test type-3 allocation extent chaining with long_ad descriptors.
	// This is the code path that was broken in #176: large M2TS files on
	// Blu-ray ISOs use long_ad with continuation blocks.
	const sector = 2048
	const partStart = 257

	m2tsData := buildBasicM2TSData()
	m2tsStartSector := 266
	m2tsSectors := (len(m2tsData) + sector - 1) / sector
	totalSectors := m2tsStartSector + m2tsSectors
	if totalSectors < 267 {
		totalSectors = 267
	}

	iso := make([]byte, totalSectors*sector)

	writeVRSDescriptor(iso[16*sector:], "BEA01")
	writeVRSDescriptor(iso[17*sector:], "NSR03")
	writeVRSDescriptor(iso[18*sector:], "TEA01")
	writeUDFPartitionDesc(iso[32*sector:], 32, 0, uint32(partStart))
	writeUDFLogicalVolumeDesc(iso[33*sector:], 33, uint32(sector), 0, 0)
	writeUDFTag(iso[34*sector:], 8, 34)
	writeUDFAVDP(iso[256*sector:], 32, 3*sector)
	writeUDFFSD(iso[257*sector:], 0, 1, 0)

	writeUDFFileEntry(iso[258*sector:], 1, 4, uint64(sector), 0, 2, uint32(sector))
	writeRootDirFIDs(iso[259*sector:], 2, 3, 0)
	writeUDFFileEntry(iso[260*sector:], 3, 4, uint64(sector), 0, 4, uint32(sector))
	writeBDMVDirFIDs(iso[261*sector:], 4, 5, 0)
	writeUDFFileEntry(iso[262*sector:], 5, 4, uint64(sector), 0, 6, uint32(sector))
	writeSTREAMDirFIDs(iso[263*sector:], 6, 7, 0)

	// M2TS File Entry at sector 264 (LB 7) with allocType=1 (long_ad).
	// Contains a type-3 long_ad pointing to a continuation block at LB 8.
	fe := iso[264*sector:]
	writeUDFTag(fe, udfTagFileEntry, 7)
	fe[27] = 5                                  // file type = regular file
	binary.LittleEndian.PutUint16(fe[34:36], 1) // alloc type = long_ad
	binary.LittleEndian.PutUint64(fe[56:64], uint64(len(m2tsData)))
	binary.LittleEndian.PutUint32(fe[168:172], 0)  // L_EA
	binary.LittleEndian.PutUint32(fe[172:176], 16) // L_AD = 16 (one long_ad)
	// Type-3 long_ad: upper 2 bits = 3, location = LB 8, partRef = 0
	binary.LittleEndian.PutUint32(fe[176:180], 0xC0000000|uint32(sector))
	binary.LittleEndian.PutUint32(fe[180:184], 8) // location = LB 8
	binary.LittleEndian.PutUint16(fe[184:186], 0) // partRef = 0
	recomputeTagChecksum(fe)

	// Allocation Extent Descriptor (tag 258) at sector 265 (LB 8)
	aed := iso[265*sector:]
	writeUDFTag(aed, 258, 8)
	binary.LittleEndian.PutUint32(aed[16:20], 0)  // previous alloc extent location
	binary.LittleEndian.PutUint32(aed[20:24], 16) // L_AD = 16 (one long_ad)
	// Data long_ad: type 0, M2TS data at LB 9, partRef 0
	m2tsLB := uint32(m2tsStartSector - partStart)
	binary.LittleEndian.PutUint32(aed[24:28], uint32(len(m2tsData)))
	binary.LittleEndian.PutUint32(aed[28:32], m2tsLB)
	binary.LittleEndian.PutUint16(aed[32:34], 0) // partRef = 0
	recomputeTagChecksum(aed)

	copy(iso[m2tsStartSector*sector:], m2tsData)

	dir := t.TempDir()
	isoPath := filepath.Join(dir, "chained_long.iso")
	if err := os.WriteFile(isoPath, iso, 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	extents, err := findBlurayM2TSInUDF(f)
	if err != nil {
		t.Fatalf("findBlurayM2TSInUDF() error = %v", err)
	}

	if len(extents) != 1 {
		t.Fatalf("expected 1 M2TS file, got %d", len(extents))
	}

	e := extents[0]
	if e.Name != "00000.M2TS" {
		t.Errorf("expected name 00000.M2TS, got %q", e.Name)
	}
	if e.Offset != int64(m2tsStartSector)*int64(sector) {
		t.Errorf("expected offset %d, got %d", int64(m2tsStartSector)*int64(sector), e.Offset)
	}
	if e.Size != int64(len(m2tsData)) {
		t.Errorf("expected size %d, got %d", len(m2tsData), e.Size)
	}
}
