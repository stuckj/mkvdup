package main

import (
	"fmt"
	"os"
)

func printUsage() {
	fmt.Print(`mkvdup - MKV deduplication tool using FUSE

Usage: mkvdup [options] <command> [args...]

Commands:
  create        Create dedup file from MKV + source directory
  batch-create  Create multiple dedup files from one source
  probe         Quick test if MKV matches source(s)
  mount         Mount dedup files as FUSE filesystem
  info          Show dedup file information
  verify        Verify dedup file against original MKV
  extract       Rebuild original MKV from dedup + source
  check         Check dedup + source file integrity
  stats         Show space savings and file statistics
  validate      Validate configuration files
  reload        Reload running daemon's configuration
  expand-config Expand wildcard config to explicit file list
  relocate      Move dedup file + sidecar, updating paths

Analysis commands:
  deltadiag    Analyze unmatched regions by stream type

Debug commands:
  parse-mkv    Parse MKV and show packet info
  index-source Index source directory
  match        Match MKV packets to source

Options:
  -v, --verbose      Enable verbose output
  -q, --quiet        Suppress informational progress output
  --no-progress      Disable progress bars (still show status messages)
  --log-file PATH    Duplicate output to a log file (non-TTY style)
  --log-verbose      Enable verbose output in log file only
  --json             Write the result as JSON to stdout (stats, info,
                     batch-create, verify, check); other output goes to stderr
  -h, --help         Show help
  --version          Show version
`)
	fmt.Print(debugOptionsHelp())
	fmt.Print(`Run 'mkvdup <command> --help' for more information on a command.
See 'man mkvdup' for detailed documentation.
`)
}

func printCommandUsage(cmd string) {
	switch cmd {
	case "create":
		printCreateUsage()
	case "batch-create":
		printBatchCreateUsage()
	case "probe":
		printProbeUsage()
	case "mount":
		printMountUsage()
	case "info":
		printInfoUsage()
	case "verify":
		printVerifyUsage()
	case "extract":
		printExtractUsage()
	case "check":
		printCheckUsage()
	case "stats":
		printStatsUsage()
	case "validate":
		printValidateUsage()
	case "reload":
		printReloadUsage()
	case "expand-config":
		printExpandConfigUsage()
	case "relocate":
		printRelocateUsage()
	case "deltadiag":
		printDeltadiagUsage()
	case "parse-mkv":
		printParseMKVUsage()
	case "index-source":
		printIndexSourceUsage()
	case "match":
		printMatchUsage()
	default:
		printUsage()
	}
}

func printCreateUsage() {
	fmt.Print(`Usage: mkvdup create [options] <mkv-file> <source-dir> <output> [name]

Create a dedup file from an MKV and its source media.

Arguments:
    <mkv-file>    Path to the MKV file to deduplicate
    <source-dir>  Directory containing source media (ISO files, or a BDMV or
                  VIDEO_TS folder)
    <output>      Output .mkvdup file path
    [name]        Display name in FUSE mount (default: basename of mkv-file;
                  .mkv extension auto-added if missing)

Options:
    -v, --verbose       Enable verbose/debug output
    --log-file PATH     Duplicate output to a log file (non-TTY style)
    --log-verbose       Enable verbose output in log file only
    --warn-threshold N  Minimum space savings percentage to avoid warning (default: 75)
    --non-interactive   Don't prompt on codec mismatch (show warning and continue)

Before matching, codecs in the MKV are compared against the source media.
If a mismatch is detected (e.g., MKV has H.264 but source is MPEG-2), you
will be prompted to continue. Use --non-interactive for scripted usage.

After writing, the dedup file is verified against the original MKV. If
verification fails, the output is renamed to <output>.failed and the
command exits with code 1.

Examples:
    mkvdup create movie.mkv /media/dvd-backups movie.mkvdup
    mkvdup create movie.mkv /media/dvd-backups movie.mkvdup "My Movie"
    mkvdup create --warn-threshold 50 movie.mkv /media/dvd-backups movie.mkvdup
    mkvdup create --non-interactive movie.mkv /media/dvd-backups movie.mkvdup
`)
}

func printBatchCreateUsage() {
	fmt.Print(`Usage: mkvdup batch-create [options] <manifest.yaml>

Create multiple dedup files from a YAML manifest. Files sharing the same
source directory are grouped and the source is indexed once per group.

Codec compatibility is checked for each file. If a mismatch is detected,
a warning is printed but processing continues (non-interactive mode).
Use --skip-codec-mismatch to skip mismatched files instead.

Arguments:
    <manifest.yaml>  YAML manifest file specifying source(s) and MKV files

Options:
    -v, --verbose          Enable verbose/debug output
    --log-file PATH        Duplicate output to a log file (non-TTY style)
    --log-verbose          Enable verbose output in log file only
    --warn-threshold N     Minimum space savings percentage to avoid warning (default: 75)
    --skip-codec-mismatch  Skip MKVs with codec mismatch instead of processing them
    --json                 Write per-file results as JSON to stdout
    --report-json FILE     Write the same JSON to FILE, keeping normal output

Manifest format:
    source_dir: /media/dvd-backups/disc1   # default for all files (optional)
    files:
      - mkv: episode1.mkv
        output: episode1.mkvdup
        name: "Show/S01/Episode 1"         # optional (.mkv auto-added)
      - mkv: episode2.mkv
        output: episode2.mkvdup
      - mkv: movie.mkv
        output: movie.mkvdup
        source_dir: /media/dvd-backups/disc2  # per-file override

Fields:
    source_dir          Default source directory (optional if all files specify their own)
    files               List of MKV files to process (required, at least one)
    files[].mkv         Path to MKV file (required)
    files[].output      Output .mkvdup file (required)
    files[].source_dir  Source directory for this file (overrides top-level default)
    files[].name        Display name in FUSE mount (default: basename of mkv;
                        .mkv extension auto-added if missing)

Relative paths are resolved against the manifest file's directory.

Partial failure handling:
    If one file fails, processing continues for the remaining files.
    A file whose output directory is missing or not writable fails before
    its source is indexed.
    If verification fails for a file, the output is renamed to <output>.failed
    and shown as FAIL in the summary.
    Exit code is 0 if any file succeeded (including cached outputs from
    prior runs), or if all files were skipped.
    Exit code is 1 only if all processed files failed.

JSON results (--json, --report-json):
    Each file has a status: ok, cached (the output already existed, so
    nothing was done for this MKV), failed, verify-failed or
    skipped-codec-mismatch, plus sizes, savings and phase timings. Totals
    count files by status. See docs/CLI.md for the full schema.

Examples:
    mkvdup batch-create episodes.yaml
    mkvdup batch-create --warn-threshold 50 episodes.yaml
    mkvdup batch-create --skip-codec-mismatch episodes.yaml
    mkvdup batch-create --report-json results.json episodes.yaml
`)
}

func printProbeUsage() {
	fmt.Print(`Usage: mkvdup probe <mkv-file>... -- <source-dir>...

Quick test to check if MKV file(s) match one or more source directories.
When multiple MKVs are provided, each source is indexed only once.

Arguments:
    <mkv-file>    One or more MKV files to test (before --)
    --            Separator between MKV files and source directories
    <source-dir>  One or more directories to test against (after --)

For backward compatibility, a single MKV without -- is also supported:
    mkvdup probe movie.mkv /media/disc1 /media/disc2

A source that cannot be indexed, or an MKV that cannot be read, is reported
as ERROR; the rest is still probed, and the exit code is 1.

Examples:
    mkvdup probe movie.mkv /media/disc1 /media/disc2
    mkvdup probe ep1.mkv ep2.mkv ep3.mkv -- /media/disc1 /media/disc2
`)
}

func printMountUsage() {
	os.Stdout.WriteString(`Usage: mkvdup mount [options] <mountpoint> [config.yaml...]

Mount dedup files as a FUSE filesystem.

Arguments:
    <mountpoint>   Directory to mount the filesystem
    [config.yaml]  YAML config files (default: /etc/mkvdup.conf)

Options:
    --allow-other          Allow other users to access the mount
    --foreground           Run in foreground (for debugging or systemd)
    --config-dir           Treat config argument as directory of YAML files (.yaml, .yml)
    --pid-file PATH        Write daemon PID to file
    --daemon-timeout DUR   Timeout waiting for daemon startup (default: 30s)

Permission Options:
    --default-uid UID          Default UID for files and directories (default: calling user's UID)
    --default-gid GID          Default GID for files and directories (default: calling user's GID)
    --default-file-mode MODE   Default mode for files (octal, default: 0444)
    --default-dir-mode MODE    Default mode for directories (octal, default: 0555)
    --permissions-file PATH    Path to permissions file (overrides default locations)

Source Watch Options:
    --no-source-watch                    Disable source file monitoring (enabled by default)
    --on-source-change ACTION            Action on source change: warn, disable, checksum (default)
                                         warn     - log a warning
                                         disable  - disable affected virtual files (reads return EIO)
                                         checksum - size change: disable immediately
                                                    timestamp-only: verify checksum in background,
                                                    disable on mismatch, re-enable on pass
    --source-watch-poll-interval DUR     Poll interval for source file changes (default: 60s)
    --source-read-timeout DUR            Read timeout for network FS sources (default: 30s)

Config Watch Options:
    --no-config-watch                    Disable config file monitoring (enabled by default)
    --on-config-change ACTION            Action on config change: reload (default), warn
                                         reload - automatically reload configuration
                                         warn   - log a warning only

Error Notification (configured in YAML config, not CLI):
    on_error_command:
      command: ["/path/to/script", "%source%", "%event%", "%files%"]
      timeout: 30s          # command timeout (default: 30s)
      batch_interval: 5s    # debounce window for batching events (default: 5s)
    Placeholders: %source% (path), %files% (affected files), %event% (error type)
    String form (sh -c) auto-escapes placeholders; do not add your own quotes.
    See docs/FUSE.md for details.

By default, mkvdup daemonizes after the mount is ready and returns.
Use --foreground to keep it attached to the terminal.

Each mount gets its own permissions file, named after its mountpoint:
  --permissions-file PATH, if given, otherwise
  /var/lib/mkvdup/permissions.d/<mountpoint>.yaml          (root)
  ~/.local/state/mkvdup/permissions.d/<mountpoint>.yaml    (non-root)
e.g. /mnt/videos -> mnt-videos.yaml. Override keys are paths relative to
the mount root, so per-mount files keep two mounts from colliding.

On first use the file is seeded from the shared permissions file used by
earlier versions (/etc/mkvdup/permissions.yaml or
~/.config/mkvdup/permissions.yaml), taking only the entries belonging to
this mount. The old file is left untouched.

Examples:
    mkvdup mount /mnt/videos movie.mkvdup.yaml
    mkvdup mount /mnt/videos *.yaml
    mkvdup mount --allow-other /mnt/videos
    mkvdup mount --config-dir /mnt/videos /etc/mkvdup.d/
    mkvdup mount --foreground /mnt/videos config.yaml
    mkvdup mount --default-uid 1000 --default-gid 1000 /mnt/videos config.yaml
    mkvdup mount --source-watch-poll-interval 10s /mnt/videos config.yaml
    mkvdup mount --source-read-timeout 1m /mnt/videos config.yaml
`)
}

func printInfoUsage() {
	fmt.Print(`Usage: mkvdup info [options] <dedup-file>

Show information about a dedup file.

Arguments:
    <dedup-file>  Path to the .mkvdup file

Options:
    --hide-unused-files  Hide source files not referenced by any index entry
    --json               Write the information as JSON to stdout

Examples:
    mkvdup info movie.mkvdup
    mkvdup info --hide-unused-files movie.mkvdup
    mkvdup info --json movie.mkvdup
`)
}

func printVerifyUsage() {
	fmt.Print(`Usage: mkvdup verify <dedup-file> <source-dir> <original-mkv>

Verify that a dedup file correctly reconstructs the original MKV.

Arguments:
    <dedup-file>    Path to the .mkvdup file
    <source-dir>    Directory containing the source media
    <original-mkv>  Path to the original MKV for comparison

Options:
    --json  Write the result as JSON to stdout (status, error, mismatch offset)

Examples:
    mkvdup verify movie.mkvdup /media/dvd-backups original.mkv
    mkvdup verify --json movie.mkvdup /media/dvd-backups original.mkv
`)
}

func printExtractUsage() {
	fmt.Print(`Usage: mkvdup extract <dedup-file> <source-dir> <output-mkv>

Rebuild the original MKV from a dedup file and source media.

Arguments:
    <dedup-file>    Path to the .mkvdup file
    <source-dir>    Directory containing the source media
    <output-mkv>    Path for the reconstructed MKV file

Examples:
    mkvdup extract movie.mkvdup /media/dvd-backups restored-movie.mkv
`)
}

func printCheckUsage() {
	fmt.Print(`Usage: mkvdup check <dedup-file> <source-dir> [options]

Check integrity of a dedup file and its source files.

Arguments:
    <dedup-file>  Path to the .mkvdup file
    <source-dir>  Directory containing the source media

Options:
    --source-checksums  Verify source file checksums (slow, reads entire files)
    --json              Write the result per source file as JSON to stdout

Checks performed:
    - Dedup file header validity (magic, version, structure)
    - Index and delta checksum verification
    - Source file existence and size
    With --source-checksums:
    - Source file checksum verification (reads each file once, in full)

Examples:
    mkvdup check movie.mkvdup /media/dvd-backups
    mkvdup check --source-checksums movie.mkvdup /media/dvd-backups
`)
}

func printStatsUsage() {
	fmt.Print(`Usage: mkvdup stats [options] <config.yaml...>

Show space savings and file statistics for mkvdup-managed files.

Arguments:
    <config.yaml>  YAML config files (same format as mount/validate)

Options:
    --config-dir   Treat config argument as directory of YAML files (.yaml, .yml)
    --json         Write the statistics as JSON to stdout

Output includes per-file statistics (original size, dedup file size, space
savings, source type) and a rollup summary when multiple files are present.

Examples:
    mkvdup stats config.yaml
    mkvdup stats --config-dir /etc/mkvdup.d/
    mkvdup stats movie1.yaml movie2.yaml
    mkvdup stats --json --config-dir /etc/mkvdup.d/
`)
}

func printValidateUsage() {
	fmt.Print(`Usage: mkvdup validate [options] <config.yaml...>

Validate configuration files for correctness before mounting.

Arguments:
    <config.yaml>  YAML config files to validate

Options:
    --config-dir   Treat config argument as directory of YAML files (.yaml, .yml)
    --deep         Verify dedup file headers and internal checksums
    --strict       Treat warnings as errors (exit 1 on warnings)

Validations performed:
    - YAML syntax and required fields (name, dedup_file, source_dir)
    - Include cycle detection
    - Includes entries that match no files (logged; not counted by --strict)
    - Dedup file existence and header validity
    - Source directory existence
    - Duplicate virtual file names (warning)
    - File/directory path conflicts (warning)
    - Invalid path names (empty, contains "..")
    With --deep:
    - Dedup file internal checksum verification

Exit codes:
    0  All configs valid (warnings may be present)
    1  Errors found (or warnings with --strict)

Examples:
    mkvdup validate config.yaml
    mkvdup validate *.yaml
    mkvdup validate --config-dir /etc/mkvdup.d/
    mkvdup validate --deep --strict /etc/mkvdup.conf
`)
}

func printReloadUsage() {
	fmt.Print(`Usage: mkvdup reload {--pid-file PATH | --pid PID} [options] [config.yaml...]

Reload a running daemon's configuration by validating the config
and sending SIGHUP to the daemon process.

The config is validated BEFORE sending the signal. If validation
fails, the signal is not sent and the error is reported.

If no config files are specified, the signal is sent without
pre-validation (the daemon validates internally on SIGHUP).

Arguments:
    [config.yaml]  Config files to validate (same as mount's config args)

Required (one of):
    --pid-file PATH    PID file of running daemon (must match mount's --pid-file)
    --pid PID          PID of the running daemon (e.g., for foreground mode)

Options:
    --config-dir       Treat config argument as directory of YAML files

Examples:
    mkvdup reload --pid-file /run/mkvdup.pid config.yaml
    mkvdup reload --pid-file /run/mkvdup.pid --config-dir /etc/mkvdup.d/
    mkvdup reload --pid-file /run/mkvdup.pid
    mkvdup reload --pid $(pidof mkvdup)
`)
}

func printExpandConfigUsage() {
	os.Stdout.WriteString(`Usage: mkvdup expand-config [options] <config-file>

Expand a mount config's include globs into explicit file paths.

Reads a standard mount config file (the same format accepted by mount,
validate, and reload), resolves its includes glob patterns to explicit
paths, and writes an expanded config. All other settings (on_error_command,
virtual_files, top-level mappings) are preserved unchanged. The included
files themselves are not modified and can still contain their own globs.

Arguments:
    <config-file>  Config file to expand (same format as mount)

Options:
    --output PATH    Write expanded config to PATH (default: stdout)
    --dry-run        Preview expanded output without writing

Example input (standard mount config):
    includes:
      - "/data/isos/dvds/**/*.mkvdup.yaml"
    on_error_command:
      command: ["curl", "-d", "%source%", "https://ntfy.sh/mkvdup"]

Output (globs resolved, all other settings preserved):
    # Auto-generated by: mkvdup expand-config
    # Source: /path/to/mount-config.yaml
    # Generated: 2026-03-24T12:00:00Z
    includes:
      - "/data/isos/dvds/movie1/movie1.mkvdup.yaml"
      - "/data/isos/dvds/movie2/movie2.mkvdup.yaml"
    on_error_command:
      command: ["curl", "-d", "%source%", "https://ntfy.sh/mkvdup"]

The output is a drop-in replacement for the original config, usable
directly with mount:
    mkvdup mount /mnt/videos expanded-config.yaml

If the --output file already exists and the content is unchanged,
the file is not rewritten (avoiding unnecessary reloads).

Glob characters in a matched path ({ } [ ] * ? \) are escaped, so each
entry matches exactly its own file. An includes entry that matches no
files is left out, with a warning.

Recommended workflow:
    1. Keep a mount config with include globs as the source of truth
    2. Run 'mkvdup expand-config config.yaml --output expanded.yaml'
    3. Point the FUSE mount at expanded.yaml
    4. When new .mkvdup.yaml files are added, re-run expand-config
    5. Reload the mount: mkvdup reload --pid-file /run/mkvdup.pid

Examples:
    mkvdup expand-config mount-config.yaml
    mkvdup expand-config mount-config.yaml --output expanded.yaml
    mkvdup expand-config --dry-run mount-config.yaml
`)
}

func printRelocateUsage() {
	fmt.Print(`Usage: mkvdup relocate [options] <source.mkvdup> <destination>

Move an .mkvdup file and its .mkvdup.yaml sidecar to a new location,
updating relative paths in the sidecar so they resolve to the same
absolute locations from the new position.

Arguments:
    <source.mkvdup>  Path to the .mkvdup file to move
    <destination>    Destination path (file or directory)

Options:
    --dry-run  Preview changes without moving files
    --force    Overwrite destination if it already exists

If <destination> is an existing directory, the file is moved into that
directory with its original filename. Otherwise, <destination> is used
as the new file path.

The .mkvdup.yaml sidecar (if present) is moved alongside the .mkvdup
file. The dedup_file path is updated to reference the new .mkvdup
location. The source_dir path is recalculated so it resolves to the
same absolute location from the new position (absolute source_dir
paths are preserved unchanged).

Before moving, the command validates that source directories referenced
by the sidecar would remain reachable from the new location. If not,
the move is refused.

Examples:
    mkvdup relocate movie.mkvdup /new/location/movie.mkvdup
    mkvdup relocate movie.mkvdup /new/location/
    mkvdup relocate --dry-run movie.mkvdup /new/location/
    mkvdup relocate --force movie.mkvdup /new/location/movie.mkvdup
`)
}

func printDeltadiagUsage() {
	fmt.Print(`Usage: mkvdup deltadiag <dedup-file> <mkv-file>

Analyze unmatched (delta) regions in a dedup file by cross-referencing
with the original MKV to determine what stream type each delta region
belongs to (video, audio, or container overhead).

For video delta, further classifies by H.264 NAL type (IDR/non-IDR slices,
SEI, SPS, PPS, etc.) and shows size breakdown.

Works with dedup file versions 3 through 8 (DVD, Blu-ray, and newer).

Arguments:
    <dedup-file>  Path to the .mkvdup file
    <mkv-file>    Path to the original MKV file

Examples:
    mkvdup deltadiag movie.mkvdup movie.mkv
`)
}

func printParseMKVUsage() {
	fmt.Print(`Usage: mkvdup parse-mkv <mkv-file>

Parse an MKV file and display packet information (debugging).

Arguments:
    <mkv-file>  Path to the MKV file to parse

Examples:
    mkvdup parse-mkv movie.mkv
`)
}

func printIndexSourceUsage() {
	fmt.Print(`Usage: mkvdup index-source <source-dir>

Index a source directory and display statistics (debugging).

Arguments:
    <source-dir>  Directory containing source media (ISO files, or a BDMV or
                  VIDEO_TS folder)

Examples:
    mkvdup index-source /media/dvd-backups
`)
}

func printMatchUsage() {
	fmt.Print(`Usage: mkvdup match <mkv-file> <source-dir>

Match MKV packets to source and show detailed results (debugging).

Arguments:
    <mkv-file>    Path to the MKV file
    <source-dir>  Directory containing source media

Examples:
    mkvdup match movie.mkv /media/dvd-backups
`)
}
