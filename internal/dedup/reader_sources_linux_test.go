package dedup

import (
	"os"
	"strings"
	"testing"
)

func TestLoadSourceFiles_MapsSharedPathOnce(t *testing.T) {
	dedupPath, srcDir, _ := createSharedSourceDedup(t)
	mappings := func() int {
		t.Helper()
		maps, err := os.ReadFile("/proc/self/maps")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(maps), srcDir+"/disc.iso\n")
	}

	r, err := NewReader(dedupPath, srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.LoadSourceFiles(); err != nil {
		t.Fatal(err)
	}
	if got := mappings(); got != 1 {
		t.Errorf("source mapped %d times while open, want 1", got)
	}
	r.Close()
	if got := mappings(); got != 0 {
		t.Errorf("source mapped %d times after Close, want 0", got)
	}
}
