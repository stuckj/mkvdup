package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuckj/mkvdup/internal/dedup"
)

// The example from issue #267: a config and its expanded form must both
// validate with the same 3 entries.
func TestValidateConfigs_ExpandedConfigWithGlobCharacters(t *testing.T) {
	dir := t.TempDir()
	oldQuiet := quiet
	quiet = true
	defer func() { quiet = oldQuiet }()

	sourceDir := filepath.Join(dir, "source")
	dedupPath := filepath.Join(dir, "a.mkvdup")
	createTestDedupFile(t, dedupPath, sourceDir)
	for _, stem := range []string{"Plain", "Film {edition-Extended}", "Film [2001]"} {
		writeTestYAML(t, filepath.Join(dir, "rips", stem+".mkvdup.yaml"),
			fmt.Sprintf("name: %q\ndedup_file: %q\nsource_dir: %q\n", stem+".mkv", dedupPath, sourceDir))
	}
	in := filepath.Join(dir, "in.yaml")
	writeTestYAML(t, in, fmt.Sprintf("includes:\n  - \"%s/rips/*.mkvdup.yaml\"\n", dir))

	out := filepath.Join(dir, "out.yaml")
	if err := expandConfigCmd(in, out, false); err != nil {
		t.Fatalf("expandConfigCmd: %v", err)
	}
	for _, path := range []string{in, out} {
		var code int
		output := captureStdout(t, func() { code = validateConfigs([]string{path}, false, false, true) })
		if code != 0 || !strings.Contains(output, "Summary: 3 entries, 3 valid") {
			t.Errorf("validate %s: exit code %d, want 0 and 3 entries:\n%s", filepath.Base(path), code, output)
		}
	}

	// Expanding the output again changes nothing but the header.
	again := filepath.Join(dir, "again.yaml")
	if err := expandConfigCmd(out, again, false); err != nil {
		t.Fatalf("expandConfigCmd on its own output: %v", err)
	}
	first, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(again)
	if err != nil {
		t.Fatal(err)
	}
	if yamlContent(string(first)) != yamlContent(string(second)) {
		t.Errorf("expanding again changed the output:\n%s\nwant:\n%s", second, first)
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// A daemon child's stderr is /dev/null, so warnings logged while it reads the
// config must go to syslog, and to --log-file if set.
func TestMountFuse_DaemonLogsIncludeWarning(t *testing.T) {
	for _, withLogFile := range []bool{false, true} {
		t.Run(fmt.Sprintf("logFile=%v", withLogFile), func(t *testing.T) {
			dir := t.TempDir()
			var syslogged bytes.Buffer
			oldOpen, oldLogFile, oldWriter, oldFlags := openSyslog, logFile, log.Writer(), log.Flags()
			defer func() {
				openSyslog, logFile = oldOpen, oldLogFile
				log.SetOutput(oldWriter)
				log.SetFlags(oldFlags)
			}()
			openSyslog = func() (io.WriteCloser, error) { return nopWriteCloser{&syslogged}, nil }
			log.SetOutput(io.Discard)
			logFile = nil
			logPath := filepath.Join(dir, "log.txt")
			if withLogFile {
				f, err := os.Create(logPath)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				logFile = f
			}
			t.Setenv("MKVDUP_DAEMON_CHILD", "1")

			// The second config does not exist, so mountFuse returns before it
			// mounts anything.
			in := filepath.Join(dir, "in.yaml")
			writeTestYAML(t, in, "includes:\n  - none/*.yaml\n")
			err := mountFuse(filepath.Join(dir, "mnt"), []string{in, filepath.Join(dir, "missing.yaml")},
				MountOptions{PermissionsFile: filepath.Join(dir, "permissions.yaml")})
			if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
				t.Fatalf("mountFuse error = %v, want one about missing.yaml", err)
			}

			const want = "includes entry 'none/*.yaml'"
			if !strings.Contains(syslogged.String(), want) {
				t.Errorf("syslog got %q, want it to contain %q", syslogged.String(), want)
			}
			if withLogFile {
				data, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), want) {
					t.Errorf("log file got %q, want it to contain %q", data, want)
				}
			}
		})
	}
}

// Relocating can add directory names to a relative include pattern. They must
// be escaped, or the pattern no longer finds the same files.
func TestRelocateDedup_IncludesThroughGlobNamedDirs(t *testing.T) {
	for _, name := range []string{"Clip {edition-Extended}", "Clip [2001]", `Clip\{x}`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			oldQuiet := quiet
			quiet = true
			defer func() { quiet = oldQuiet }()

			srcDir := filepath.Join(dir, name)
			dedupPath := filepath.Join(srcDir, "a.mkvdup")
			if err := os.MkdirAll(srcDir, 0755); err != nil {
				t.Fatal(err)
			}
			createTestDedupFile(t, dedupPath, filepath.Join(dir, "source"))
			writeTestYAML(t, dedupPath+".yaml", `name: "a.mkv"
dedup_file: "a.mkvdup"
source_dir: "../source"
includes:
  - "extras/*.mkvdup.yaml"
`)
			writeTestYAML(t, filepath.Join(srcDir, "extras", "b.mkvdup.yaml"), `name: "b.mkv"
dedup_file: "/data/b.mkvdup"
source_dir: "/data/source"
`)

			newPath := filepath.Join(dir, "new {x}", "a.mkvdup")
			if err := relocateDedup(dedupPath, newPath, false, false); err != nil {
				t.Fatalf("relocateDedup: %v", err)
			}
			configs, _, _, err := dedup.ResolveConfigs([]string{newPath + ".yaml"})
			if err != nil {
				t.Fatalf("ResolveConfigs: %v", err)
			}
			if len(configs) != 2 {
				sidecar, _ := os.ReadFile(newPath + ".yaml")
				t.Errorf("relocated sidecar resolves to %d entries, want 2:\n%s", len(configs), sidecar)
			}
		})
	}
}
