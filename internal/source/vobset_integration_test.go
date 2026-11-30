//go:build integration

package source

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stuckj/mkvdup/internal/mmap"
	"github.com/stuckj/mkvdup/testdata"
)

// isoVOBs lists the VOB files under VIDEO_TS in a DVD ISO, in name order.
func isoVOBs(t *testing.T, f *os.File) []isoFileExtent {
	t.Helper()
	var vobs []isoFileExtent
	if rootLBA, rootLen, err := readISOPVDRoot(f); err == nil {
		if root, err := readISODirectory(f, rootLBA, rootLen); err == nil {
			if vts, err := findISOEntry(root, "VIDEO_TS"); err == nil {
				entries, err := readISODirectory(f, uint32(vts.Offset/isoSectorSize), uint32(vts.Size))
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if !e.IsDir && strings.HasSuffix(e.Name, ".VOB") && e.Size > 0 {
						vobs = append(vobs, e)
					}
				}
			}
		}
	}
	if len(vobs) == 0 {
		ctx, err := newUDFContext(f)
		if err != nil {
			t.Fatalf("no ISO9660 VIDEO_TS and no UDF: %v", err)
		}
		rootFIDs, err := ctx.readDirectoryFromFE(ctx.rootFE)
		if err != nil {
			t.Fatal(err)
		}
		vtsFE, err := ctx.lookupDir(rootFIDs, "VIDEO_TS")
		if err != nil {
			t.Fatal(err)
		}
		fids, err := ctx.readDirectoryFromFE(vtsFE)
		if err != nil {
			t.Fatal(err)
		}
		for _, fid := range fids {
			name := strings.ToUpper(fid.Name)
			if fid.IsDir || fid.IsParent || !strings.HasSuffix(name, ".VOB") {
				continue
			}
			fe, err := ctx.readFileEntryAt(fid.ICBLocation)
			if err != nil || fe.InfoLength == 0 {
				continue
			}
			extents, err := ctx.resolveAllExtents(fe)
			if err != nil || !extentsContiguous(extents) {
				t.Fatalf("%s: extents %v, %v", name, extents, err)
			}
			vobs = append(vobs, isoFileExtent{Name: name, Offset: extents[0].ISOOffset, Size: int64(fe.InfoLength)})
		}
	}
	sort.Slice(vobs, func(i, j int) bool { return vobs[i].Name < vobs[j].Name })
	return vobs
}

// rangesWithin returns the parts of ranges whose payload lies in one of
// the regions, in stream order.
func rangesWithin(ranges []PESPayloadRange, lo, hi int64) []PESPayloadRange {
	var out []PESPayloadRange
	for _, r := range ranges {
		if r.FileOffset >= lo && r.FileOffset+int64(r.Size) <= hi {
			out = append(out, r)
		}
	}
	return out
}

// The streams of a real disc's VOB files, parsed one file at a time and
// joined by vobSet, are byte-identical to the streams mkvdup reads from the
// whole ISO. Each VOB is parsed from a slice of the ISO, so no copy is needed.
func TestVOBSet_RealDiscMatchesISO(t *testing.T) {
	paths := testdata.SkipIfNotAvailable(t)
	f, err := os.Open(paths.ISOFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	vobs := isoVOBs(t, f)
	if len(vobs) < 2 {
		t.Fatalf("found %d VOBs", len(vobs))
	}

	m, err := mmap.Open(paths.ISOFile)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	iso := m.Data()

	whole := NewMPEGPSParser(iso)
	if err := whole.Parse(); err != nil {
		t.Fatal(err)
	}
	parts := make([]*MPEGPSParser, len(vobs))
	for i, v := range vobs {
		parts[i] = NewMPEGPSParser(iso[v.Offset : v.Offset+v.Size])
		if err := parts[i].Parse(); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
	}
	set := newVOBSet(parts)

	// compare checks one stream of each VOB against the whole-ISO stream
	// within that VOB's extent.
	compare := func(name string, wholeRanges []PESPayloadRange, setSize int64, read func(off int64, n int) ([]byte, error)) {
		var setOff int64
		for i, v := range vobs {
			for _, r := range rangesWithin(wholeRanges, v.Offset, v.Offset+v.Size) {
				got, err := read(setOff, r.Size)
				if err != nil {
					t.Fatalf("%s: %s at set offset %d: %v", name, v.Name, setOff, err)
				}
				if !bytes.Equal(got, iso[r.FileOffset:r.FileOffset+int64(r.Size)]) {
					t.Fatalf("%s: %s differs at set offset %d (part %d)", name, v.Name, setOff, i)
				}
				setOff += int64(r.Size)
			}
		}
		if setOff != setSize {
			t.Fatalf("%s: VOB set holds %d bytes, ISO VOB extents %d", name, setSize, setOff)
		}
		t.Logf("%s: %d bytes identical across %d VOBs", name, setOff, len(vobs))
	}
	compare("video", whole.FilteredVideoRanges(), set.TotalESSize(true), func(off int64, n int) ([]byte, error) {
		return set.readRaw(true, 0, off, n)
	})
	if set.TotalESSize(true) == 0 {
		t.Fatal("no video in VOB set")
	}
	for _, id := range whole.AudioSubStreams() {
		compare(fmt.Sprintf("audio 0x%02X", id), whole.FilteredAudioRanges(id), set.AudioSubStreamESSize(id), func(off int64, n int) ([]byte, error) {
			return set.readRaw(false, id, off, n)
		})
	}
}
