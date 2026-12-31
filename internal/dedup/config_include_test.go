package dedup

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// captureLog returns what f writes to the default logger.
func captureLog(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	f()
	return buf.String()
}

// writeMapping writes a config with one mapping named after its path.
func writeMapping(t *testing.T, path string) {
	t.Helper()
	data, err := yaml.Marshal(Config{Name: path, DedupFile: "/data/a.mkvdup", SourceDir: "/data/source"})
	if err != nil {
		t.Fatal(err)
	}
	writeYAML(t, path, string(data))
}

func writeIncludes(t *testing.T, path string, includes ...string) {
	t.Helper()
	data, err := yaml.Marshal(configFile{Includes: includes})
	if err != nil {
		t.Fatal(err)
	}
	writeYAML(t, path, string(data))
}

func mustResolve(t *testing.T, path string) []Config {
	t.Helper()
	configs, _, _, err := ResolveConfigs([]string{path})
	if err != nil {
		t.Fatalf("ResolveConfigs(%s): %v", path, err)
	}
	return configs
}

// globNames are file name stems with glob characters. Each one starts with
// "Clip" and none of them has an X right after that, so "Clip[!X]*" matches
// them all but not the "ClipX..." decoys.
var globNames = []string{
	"Clip{edition-Extended}",
	"Clip{X,Y}End",
	"Clip{End",
	"Clip}End",
	"Clip[X]End",
	"Clip[End",
	"Clip]End",
	"Clip*End",
	"Clip**End",
	"Clip?End",
	`Clip\End`,
	`Clip\\End`,
	`Clip\{X}End`,
	`Clip\[X]End`,
	`Clip\*End`,
	`Clip\?End`,
	`Clip\`,
	"Clip: #1 'a' \"b\" {c}",
}

func TestExpandConfigFile_GlobCharacters(t *testing.T) {
	// Created here and not in the subtests: t.TempDir puts the test name, with
	// its glob characters, in the path. Resolved, because expand-config writes
	// symlink-free paths.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, stem := range globNames {
		// The characters can be in the file name or in a directory name.
		for kind, rel := range map[string]string{
			"file": stem + ".mkvdup.yaml",
			"dir":  filepath.Join(stem, "a.mkvdup.yaml"),
		} {
			t.Run(kind+"/"+stem, func(t *testing.T) {
				dir := filepath.Join(base, fmt.Sprintf("%s%d", kind, i))
				target := filepath.Join(dir, "rips", rel)
				writeMapping(t, target)
				// Files an unescaped pattern would match instead or as well.
				for _, decoy := range []string{"ClipXEnd", "ClipXYZEnd", `ClipX\End`} {
					writeMapping(t, filepath.Join(dir, "rips", strings.Replace(rel, stem, decoy, 1)))
				}

				pattern := filepath.Join(dir, "rips", "Clip[!X]*.mkvdup.yaml")
				if kind == "dir" {
					pattern = filepath.Join(dir, "rips", "Clip[!X]*", "*.mkvdup.yaml")
				}
				in := filepath.Join(dir, "in.yaml")
				writeIncludes(t, in, pattern)

				want := mustResolve(t, in)
				if len(want) != 1 || want[0].Name != target {
					t.Fatalf("original config resolves to %v, want only %s", want, target)
				}

				expanded, err := ExpandConfigFile(in)
				if err != nil {
					t.Fatalf("ExpandConfigFile: %v", err)
				}
				out := filepath.Join(dir, "out.yaml")
				writeYAML(t, out, string(expanded))
				if got := mustResolve(t, out); !reflect.DeepEqual(got, want) {
					t.Errorf("expanded config resolves to %v, want %v\n%s", got, want, expanded)
				}

				again, err := ExpandConfigFile(out)
				if err != nil {
					t.Fatalf("ExpandConfigFile on its own output: %v", err)
				}
				if !bytes.Equal(again, expanded) {
					t.Errorf("expanding again changed the output:\n%s\nwant:\n%s", again, expanded)
				}
			})
		}
	}
}

// Expanding must keep the include order, and so the mapping order, stable for
// names whose escaped form sorts differently from the name itself.
func TestExpandConfigFile_OrderIsStable(t *testing.T) {
	dir := t.TempDir()
	for _, stem := range append([]string{"ClipXEnd", "Clip End", "Clip~End"}, globNames...) {
		writeMapping(t, filepath.Join(dir, "rips", stem+".mkvdup.yaml"))
	}
	in := filepath.Join(dir, "in.yaml")
	writeIncludes(t, in, filepath.Join(dir, "rips", "*.mkvdup.yaml"))

	expanded, err := ExpandConfigFile(in)
	if err != nil {
		t.Fatalf("ExpandConfigFile: %v", err)
	}
	out := filepath.Join(dir, "out.yaml")
	writeYAML(t, out, string(expanded))
	if got, want := mustResolve(t, out), mustResolve(t, in); !reflect.DeepEqual(got, want) {
		t.Errorf("expanded config resolves to %v, want %v", got, want)
	}
	again, err := ExpandConfigFile(out)
	if err != nil {
		t.Fatalf("ExpandConfigFile on its own output: %v", err)
	}
	if !bytes.Equal(again, expanded) {
		t.Errorf("expanding again changed the output:\n%s\nwant:\n%s", again, expanded)
	}
}

// A relative pattern is joined to the config's own directory, whose name must
// be taken literally.
func TestResolveConfigs_RelativeIncludeInGlobNamedDir(t *testing.T) {
	for _, name := range globNames {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			writeMapping(t, filepath.Join(dir, "sub", "deep", "a.mkvdup.yaml"))
			in := filepath.Join(dir, "in.yaml")
			for _, pattern := range []string{"sub/deep/a.mkvdup.yaml", "sub/*/*.mkvdup.yaml", "**/*.mkvdup.yaml"} {
				writeIncludes(t, in, pattern)
				if got := mustResolve(t, in); len(got) != 1 {
					t.Errorf("include %s resolves to %v, want 1 entry", pattern, got)
				}
				expanded, err := ExpandConfigFile(in)
				if err != nil {
					t.Fatalf("ExpandConfigFile: %v", err)
				}
				if !strings.Contains(string(expanded), "a.mkvdup.yaml") {
					t.Errorf("include %s is missing from the expanded config:\n%s", pattern, expanded)
				}
			}
		})
	}
}

func TestIncludes_NoMatchWarns(t *testing.T) {
	dir := t.TempDir()
	writeMapping(t, filepath.Join(dir, "rips", "a.mkvdup.yaml"))
	writeMapping(t, filepath.Join(dir, "rips", "b.mkvdup.yaml"))
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "in.yaml")
	writeIncludes(t, in, "rips/a.mkvdup.yaml", "empty/*.mkvdup.yaml", `rips/Gone \{x\}.mkvdup.yaml`, "rips/b.mkvdup.yaml")

	realIn, err := filepath.EvalSymlinks(in)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	for _, entry := range []string{"empty/*.mkvdup.yaml", `rips/Gone \{x\}.mkvdup.yaml`} {
		want += fmt.Sprintf("warning: includes entry '%s' in %s matches no files\n", entry, realIn)
	}
	oldFlags := log.Flags()
	log.SetFlags(0)
	defer log.SetFlags(oldFlags)

	var configs []Config
	if got := captureLog(t, func() { configs = mustResolve(t, in) }); got != want {
		t.Errorf("ResolveConfigs logged:\n%s\nwant:\n%s", got, want)
	}
	if len(configs) != 2 {
		t.Errorf("got %d entries, want the 2 that exist: %v", len(configs), configs)
	}

	var expanded []byte
	if got := captureLog(t, func() { expanded, err = ExpandConfigFile(in) }); got != want {
		t.Errorf("ExpandConfigFile logged:\n%s\nwant:\n%s", got, want)
	}
	if err != nil {
		t.Fatalf("ExpandConfigFile: %v", err)
	}
	if n := strings.Count(string(expanded), ".mkvdup.yaml"); n != 2 {
		t.Errorf("expanded config has %d includes, want 2:\n%s", n, expanded)
	}
}
