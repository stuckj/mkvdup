package main

import (
	"fmt"
	"io"
	"log"
	"log/syslog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stuckj/mkvdup/internal/daemon"
	"github.com/stuckj/mkvdup/internal/dedup"
	mkvfuse "github.com/stuckj/mkvdup/internal/fuse"
)

// defaultConfigPath is the default config file location.
const defaultConfigPath = "/etc/mkvdup.conf"

// expandConfigDir expands a directory path to a list of .yaml/.yml files it contains.
func expandConfigDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read config directory %s: %w", dir, err)
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() && (filepath.Ext(entry.Name()) == ".yaml" || filepath.Ext(entry.Name()) == ".yml") {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no YAML files (.yaml, .yml) found in %s", dir)
	}
	return paths, nil
}

// openSyslog opens the daemon's syslog connection. A variable so tests can
// capture what the daemon logs.
var openSyslog = func() (io.WriteCloser, error) {
	return syslog.New(syslog.LOG_INFO|syslog.LOG_DAEMON, "mkvdup")
}

// mountFuse mounts a FUSE filesystem exposing dedup files as MKV files.
func mountFuse(mountpoint string, configPaths []string, opts MountOptions) error {
	// Daemonize unless --foreground is set or we're already a daemon child
	if !opts.Foreground && !daemon.IsChild() {
		return daemon.Daemonize(opts.PidFile, opts.DaemonTimeout)
	}

	// Write PID file in foreground mode (daemon mode writes it in Daemonize)
	if opts.Foreground && opts.PidFile != "" {
		if err := daemon.WritePidFile(opts.PidFile, os.Getpid()); err != nil {
			return fmt.Errorf("write pid file: %w", err)
		}
	}

	// Clean up PID file on exit (for both foreground and daemon child modes)
	if opts.PidFile != "" && (opts.Foreground || daemon.IsChild()) {
		defer func() {
			_ = daemon.RemovePidFile(opts.PidFile)
		}()
	}

	// If no config paths provided, use default
	if len(configPaths) == 0 {
		if _, err := os.Stat(defaultConfigPath); err == nil {
			configPaths = []string{defaultConfigPath}
		} else {
			if daemon.IsChild() {
				daemon.NotifyError(fmt.Errorf("no config files specified and %s not found", defaultConfigPath))
			}
			return fmt.Errorf("no config files specified and %s not found", defaultConfigPath)
		}
	}

	// Store the config-dir path for SIGHUP re-expansion
	var configDirPath string
	if opts.ConfigDir {
		configDirPath = configPaths[0]
	}

	// If configDir is set, expand directory to list of .yaml files
	if opts.ConfigDir {
		if len(configPaths) != 1 {
			err := fmt.Errorf("--config-dir requires exactly one directory path, got %d", len(configPaths))
			if daemon.IsChild() {
				daemon.NotifyError(err)
			}
			return err
		}
		expanded, err := expandConfigDir(configPaths[0])
		if err != nil {
			if daemon.IsChild() {
				daemon.NotifyError(err)
			}
			return err
		}
		configPaths = expanded
	}

	// In daemon mode, redirect log output to syslog before anything logs: the
	// child's stderr is /dev/null from the start, so warnings about the config
	// would otherwise be lost. --log-file still gets a copy.
	if daemon.IsChild() {
		if w, err := openSyslog(); err == nil {
			defer w.Close()
			if logFile != nil {
				log.SetOutput(io.MultiWriter(w, logFile))
			} else {
				log.SetOutput(w)
				log.SetFlags(0) // syslog adds its own timestamp
			}
		}
	}

	// Set up permission store
	defaults := mkvfuse.Defaults{
		FileUID:  opts.DefaultUID,
		FileGID:  opts.DefaultGID,
		FileMode: opts.DefaultFileMode,
		DirUID:   opts.DefaultUID,
		DirGID:   opts.DefaultGID,
		DirMode:  opts.DefaultDirMode,
	}
	// Resolved before fs.Mount so the mountpoint is still an ordinary
	// directory: the per-mount filename is derived from its canonical path, and
	// resolving symlinks through a live FUSE mount would ask this filesystem
	// about itself.
	permPath := mkvfuse.ResolvePermissionsPath(opts.PermissionsFile, mountpoint)
	permStore := mkvfuse.NewPermissionStore(permPath, defaults, verbose)
	// Stamps this mount's identity into the file, and lets the store notice if
	// an explicit --permissions-file points it at another mount's file.
	permStore.SetMountIdentity(mountpoint)
	// Writes are debounced, so a failure to persist surfaces on a later
	// operation rather than the one that caused it. Check up front that the
	// state directory is usable, so the common misconfiguration fails loudly
	// here instead of quietly in the log much later.
	if err := permStore.EnsureWritable(); err != nil {
		if daemon.IsChild() {
			daemon.NotifyError(err)
		}
		return err
	}
	if err := permStore.Load(); err != nil {
		if daemon.IsChild() {
			daemon.NotifyError(fmt.Errorf("load permissions: %w", err))
		}
		return fmt.Errorf("load permissions: %w", err)
	}

	// Resolve configs (expands includes, globs, virtual_files) and extract
	// on_error_command (first-wins across all config files).
	configs, errorCmdConfig, loadedConfigPaths, err := dedup.ResolveConfigs(configPaths)
	if err != nil {
		err = fmt.Errorf("resolve configs: %w", err)
		if daemon.IsChild() {
			daemon.NotifyError(err)
		}
		return err
	}
	opts.OnErrorCommand = errorCmdConfig

	// Create the root filesystem
	root, err := mkvfuse.NewMKVFSFromConfigs(configs, verbose, &mkvfuse.DefaultReaderFactory{ReadTimeout: opts.SourceReadTimeout}, permStore)
	if err != nil {
		err = fmt.Errorf("create filesystem: %w", err)
		if daemon.IsChild() {
			daemon.NotifyError(err)
		}
		return err
	}

	// Mount the filesystem
	fuseOpts := &fs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther: opts.AllowOther,
			Name:       "mkvdup",
			FsName:     "mkvdup",
			MaxWrite:   1 << 20, // 1MB max read/write; go-fuse sets max_read = MaxWrite
			// Enable kernel permission checks for standard Unix semantics.
			// This properly handles supplementary groups and matches behavior
			// of real filesystems (ext4, XFS, btrfs, etc.).
			Options: []string{"default_permissions"},
		},
	}

	server, err := fs.Mount(mountpoint, root, fuseOpts)
	if err != nil {
		err = fmt.Errorf("mount: %w", err)
		if daemon.IsChild() {
			daemon.NotifyError(err)
		}
		return err
	}

	// Wait for mount to be ready
	server.WaitMount()

	// Enable FUSE kernel notifications (NotifyDelete, NotifyEntry, etc.)
	// now that the go-fuse bridge is initialized.
	root.SetMounted()

	// Set up source file watcher (monitors source files for changes)
	var sourceWatcher *mkvfuse.SourceWatcher
	if !opts.NoSourceWatch {
		// Closure over log.Printf: syslog setup above redirects the default
		// logger's output, so the watcher automatically picks it up.
		watchLogFn := func(format string, args ...interface{}) {
			log.Printf(format, args...)
		}
		var err error
		sourceWatcher, err = mkvfuse.NewSourceWatcher(opts.OnSourceChange, opts.SourceWatchPollInterval, opts.OnErrorCommand, watchLogFn)
		if err != nil {
			log.Printf("source-watch: warning: failed to create watcher: %v", err)
		} else {
			// Let the watcher invalidate a file's cached kernel attributes when
			// its dedup file's mtime changes, so the new derived mtime is seen
			// immediately.
			sourceWatcher.SetAttrInvalidator(root.InvalidateFileAttr)
			sourceWatcher.Update(root.Files(), &mkvfuse.DefaultReaderFactory{ReadTimeout: opts.SourceReadTimeout})
			sourceWatcher.Start()
		}
	}

	// Declare configWatcher before doReload so the closure can reference it.
	// Initialized below after doReload is defined.
	var configWatcher *mkvfuse.ConfigWatcher

	// doReload performs a config reload. Called by the SIGHUP handler and
	// the config file watcher callback. Serialized by reloadMu to prevent
	// concurrent reloads from racing on root.Reload() and watcher updates.
	// Uses log.Printf which is redirected to syslog in daemon mode (see
	// log.SetOutput above).
	var reloadMu sync.Mutex
	doReload := func() {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		log.Printf("reloading config...")

		// Re-expand config-dir if applicable
		var reloadPaths []string
		if configDirPath != "" {
			expanded, err := expandConfigDir(configDirPath)
			if err != nil {
				log.Printf("reload failed: expand config dir: %v", err)
				return
			}
			reloadPaths = expanded
		} else {
			reloadPaths = configPaths
		}

		// Resolve configs (expands includes, globs, virtual_files)
		configs, _, newConfigPaths, err := dedup.ResolveConfigs(reloadPaths)
		if err != nil {
			log.Printf("reload failed: resolve configs: %v", err)
			return
		}

		// Reload the filesystem
		if err := root.Reload(configs, func(format string, args ...interface{}) {
			log.Printf(format, args...)
		}); err != nil {
			log.Printf("reload failed: %v", err)
			return
		}

		// Update source watcher with new file set
		if sourceWatcher != nil {
			sourceWatcher.Update(root.Files(), &mkvfuse.DefaultReaderFactory{ReadTimeout: opts.SourceReadTimeout})
		}

		// Update config watcher with new config file set
		if configWatcher != nil {
			configWatcher.Update(newConfigPaths)
		}

		log.Printf("config reloaded successfully")
	}

	// Set up config file watcher (monitors config files for changes)
	if !opts.NoConfigWatch {
		watchLogFn := func(format string, args ...interface{}) {
			log.Printf(format, args...)
		}
		var err error
		configWatcher, err = mkvfuse.NewConfigWatcher(opts.OnConfigChange, opts.SourceWatchPollInterval, doReload, watchLogFn)
		if err != nil {
			log.Printf("config-watch: warning: failed to create watcher: %v", err)
		} else {
			configWatcher.Update(loadedConfigPaths)
			configWatcher.Start()
		}
	}

	// If we're a daemon child, signal success and detach from terminal
	if daemon.IsChild() {
		if err := daemon.NotifyReady(); err != nil {
			// Parent may have timed out; log and continue since mount succeeded
			printWarn("warning: failed to notify parent: %v\n", err)
		}
		daemon.Detach()
	} else {
		// Running in foreground mode - print info
		fmt.Printf("Mounted at %s\n", mountpoint)
		fmt.Printf("Files:\n")
		for _, configPath := range configPaths {
			config, _ := dedup.ReadConfig(configPath)
			if config != nil {
				fmt.Printf("  %s\n", config.Name)
			}
		}
		fmt.Println()
		fmt.Println("Press Ctrl+C to unmount")
	}

	// Handle signals for graceful shutdown and config reload
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	go func() {
		for sig := range sigChan {
			switch sig {
			case syscall.SIGHUP:
				doReload()

			case syscall.SIGINT, syscall.SIGTERM:
				if !daemon.IsChild() {
					fmt.Println("\nUnmounting...")
				}
				// Permission writes are debounced, so a change made moments
				// before shutdown may not have reached disk yet.
				if err := permStore.Flush(); err != nil {
					log.Printf("Warning: failed to save pending permission changes: %v", err)
				}
				server.Unmount()
				return
			}
		}
	}()

	// Serve until unmounted
	server.Wait()

	// Stop the debounce timer and write out anything still pending. Covers exits
	// that do not come through the signal handler, such as an external umount.
	if err := permStore.Close(); err != nil {
		log.Printf("Warning: failed to save pending permission changes: %v", err)
	}

	// Stop watchers
	if configWatcher != nil {
		configWatcher.Stop()
	}
	if sourceWatcher != nil {
		sourceWatcher.Stop()
	}

	if !daemon.IsChild() {
		fmt.Println("Unmounted")
	}

	return nil
}

// reloadDaemon validates config files and sends SIGHUP to the running daemon.
func reloadDaemon(pid int, configPaths []string, configDir bool) error {
	// Verify the process exists (on Unix, FindProcess always succeeds;
	// send signal 0 to check if process is actually running)
	process, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}
	if err := process.Signal(syscall.Signal(0)); err != nil {
		return fmt.Errorf("daemon process %d is not running: %w", pid, err)
	}

	// Validate config if paths provided
	if len(configPaths) > 0 {
		resolved, err := resolveConfigPaths(configPaths, configDir)
		if err != nil {
			return fmt.Errorf("resolve config paths: %w", err)
		}

		fmt.Println("Validating configuration...")
		allEntries, _, hasErrors := validateConfigEntries(resolved)
		nameErrors, _ := checkNameConflicts(allEntries)
		if hasErrors || nameErrors {
			return fmt.Errorf("config validation failed, not sending reload signal")
		}
		fmt.Println("Configuration valid.")
		fmt.Println()
	}

	// Send SIGHUP to the daemon
	fmt.Printf("Sending SIGHUP to daemon (pid %d)...\n", pid)
	if err := process.Signal(syscall.SIGHUP); err != nil {
		return fmt.Errorf("send SIGHUP to process %d: %w", pid, err)
	}

	fmt.Println("Reload signal sent successfully.")
	return nil
}

// resolveConfigPaths expands --config-dir and applies defaults to get the final
// list of config file paths to validate.
func resolveConfigPaths(configPaths []string, configDir bool) ([]string, error) {
	if configDir {
		if len(configPaths) != 1 {
			return nil, fmt.Errorf("--config-dir requires exactly one directory path, got %d", len(configPaths))
		}
		return expandConfigDir(configPaths[0])
	}

	if len(configPaths) == 0 {
		return nil, fmt.Errorf("no config files specified\nRun 'mkvdup validate --help' for usage")
	}

	return configPaths, nil
}
