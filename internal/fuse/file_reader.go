package fuse

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
)

// errFileDisabled is returned by openHandle for a file whose source changed.
var errFileDisabled = errors.New("source file changed, file disabled")

// mkvFileHandle is one open of a virtual file. It exists so that go-fuse
// reports the release: for an open that returned a nil handle it does not.
type mkvFileHandle struct {
	file *MKVFile
	once sync.Once
}

var _ fs.FileReleaser = (*mkvFileHandle)(nil)

// Release implements fs.FileReleaser. The kernel sends it once nothing uses
// the open file any more, without making close(2) wait for it.
func (h *mkvFileHandle) Release(ctx context.Context) syscall.Errno {
	h.once.Do(h.file.releaseHandle)
	return 0
}

// openHandle opens the file's reader unless it is open already, and counts one
// more handle using it. Every successful call must be matched by one Release.
func (f *MKVFile) openHandle() (*mkvFileHandle, error) {
	// Opening can block for as long as the storage does, so it runs under
	// openMu only: stats, listings and Disable need mu.
	f.openMu.Lock()
	defer f.openMu.Unlock()

	for {
		f.mu.Lock()
		if f.disabled {
			f.mu.Unlock()
			return nil, errFileDisabled
		}
		if f.reader != nil {
			f.handles++
			f.mu.Unlock()
			return &mkvFileHandle{file: f}, nil
		}
		gen, factory, dedupPath, sourceDir := f.readerGen, f.readerFactory, f.DedupPath, f.SourceDir
		f.mu.Unlock()

		reader, err := openReader(factory, dedupPath, sourceDir)
		if err != nil {
			return nil, err
		}

		f.mu.Lock()
		if f.readerGen == gen {
			f.reader = reader
			f.handles++
			f.mu.Unlock()
			return &mkvFileHandle{file: f}, nil
		}
		f.mu.Unlock()
		// Disabled or reloaded in the meantime: this reader may be out of date.
		reader.Close()
	}
}

// releaseHandle drops one handle and closes the reader with the last one.
func (f *MKVFile) releaseHandle() {
	// Taking the write lock waits for reads in flight, so nothing can be using
	// the reader's mappings once it is detached.
	f.mu.Lock()
	f.handles--
	var reader DedupReader
	if f.handles == 0 {
		reader, f.reader = f.reader, nil
	}
	f.mu.Unlock()

	if reader != nil {
		reader.Close()
	}
}

// openReader opens a dedup file and its source files for reading.
func openReader(factory ReaderFactory, dedupPath, sourceDir string) (DedupReader, error) {
	// Open dedup file with lazy loading using the factory
	reader, err := factory.NewReaderLazy(dedupPath, sourceDir)
	if err != nil {
		return nil, fmt.Errorf("open dedup file: %w", err)
	}

	// Initialize the reader for reading (handles ES vs raw internally)
	if err := reader.InitializeForReading(sourceDir); err != nil {
		reader.Close()
		return nil, fmt.Errorf("initialize reader: %w", err)
	}
	return reader, nil
}
