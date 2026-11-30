//go:build integration

package source

import (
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

// The VOB files of a real disc, each parsed on its own as from a VIDEO_TS
// folder, yield the same packets mkvdup parses from the whole ISO, except
// where the whole-ISO parse reads bytes of a neighbouring IFO or BUP file as
// a packet that runs into a VOB and so loses that VOB's first packets. Each
// VOB is parsed from a slice of the ISO, so no copy is needed.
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
	wholePkts := whole.Packets()

	parts := make([]*MPEGPSParser, len(vobs))
	var compared, lost int64
	for i, v := range vobs {
		parts[i] = NewMPEGPSParser(iso[v.Offset : v.Offset+v.Size])
		if err := parts[i].Parse(); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		partPkts := parts[i].Packets()

		lo := sort.Search(len(wholePkts), func(k int) bool { return wholePkts[k].Offset >= v.Offset })
		hi := sort.Search(len(wholePkts), func(k int) bool { return wholePkts[k].Offset >= v.Offset+v.Size })
		inVOB := wholePkts[lo:hi]

		// Align on the first whole-ISO packet that is also a packet of the VOB.
		w, p := 0, -1
		for ; w < len(inVOB) && p < 0; w++ {
			off := inVOB[w].Offset - v.Offset
			if k := sort.Search(len(partPkts), func(k int) bool { return partPkts[k].Offset >= off }); k < len(partPkts) && partPkts[k].Offset == off {
				p = k
			}
		}
		w--
		if p < 0 {
			t.Fatalf("%s: no packet in common with the whole-ISO parse", v.Name)
		}
		if w > 0 || p > 0 {
			skipped := partPkts[p].Offset
			t.Logf("%s: whole-ISO parse missed the first %d bytes (%d packets) of the VOB; %d spurious packets inside it",
				v.Name, skipped, p, w)
			if skipped > 64*1024 {
				t.Errorf("%s: whole-ISO parse lost %d bytes, more than junk running into the VOB explains", v.Name, skipped)
			}
			lost += skipped
		}

		rest, want := inVOB[w:], partPkts[p:]
		if len(rest) != len(want) {
			t.Fatalf("%s: %d whole-ISO packets after alignment, %d in the VOB", v.Name, len(rest), len(want))
		}
		for k := range want {
			a, b := rest[k], want[k]
			if a.Offset-v.Offset != b.Offset || a.StreamID != b.StreamID || a.PayloadOffset-v.Offset != b.PayloadOffset || a.PayloadSize != b.PayloadSize {
				t.Fatalf("%s: packet %d differs: whole-ISO %+v, VOB %+v", v.Name, p+k, a, b)
			}
			compared += int64(b.PayloadSize)
		}
	}
	t.Logf("%d VOBs: %d payload bytes identical; whole-ISO parse lost %d bytes to junk", len(vobs), compared, lost)

	set := newVOBSet(parts)
	var video int64
	for _, p := range parts {
		video += p.TotalESSize(true)
	}
	if set.TotalESSize(true) != video || video == 0 {
		t.Fatalf("VOB set video ES %d, parts %d", set.TotalESSize(true), video)
	}
}
