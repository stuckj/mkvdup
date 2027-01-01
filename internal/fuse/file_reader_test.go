package fuse

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
)

// trackedFactory creates readers that report how they are used. Every byte a
// reader returns is the first letter of its dedup path.
type trackedFactory struct {
	t       *testing.T
	initErr error
	opened  atomic.Int32
	live    atomic.Int32
	// onInit, if set, runs while a reader is being opened.
	onInit func(dedupPath string)
}

type trackedReader struct {
	mockReader
	f         *trackedFactory
	dedupPath string
	closes    atomic.Int32
}

func (f *trackedFactory) NewReaderLazy(dedupPath, sourceDir string) (ReaderInitializer, error) {
	f.opened.Add(1)
	f.live.Add(1)
	return &trackedReader{f: f, dedupPath: dedupPath, mockReader: mockReader{originalSize: 100, initErr: f.initErr}}, nil
}

func (r *trackedReader) InitializeForReading(sourceDir string) error {
	if r.f.onInit != nil {
		r.f.onInit(r.dedupPath)
	}
	return r.initErr
}

func (r *trackedReader) ReadAt(p []byte, off int64) (int, error) {
	// Checked before and after: a close during the read would have unmapped
	// the memory being copied from.
	before := r.closes.Load()
	for i := range p {
		p[i] = r.dedupPath[0]
	}
	if before != 0 || r.closes.Load() != 0 {
		r.f.t.Error("reader closed while it was read")
	}
	return len(p), nil
}

func (r *trackedReader) Close() error {
	if r.closes.Add(1) != 1 {
		r.f.t.Error("reader closed twice")
	}
	r.f.live.Add(-1)
	return nil
}

func (f *trackedFactory) check(opened, live int32) {
	f.t.Helper()
	if got := f.opened.Load(); got != opened {
		f.t.Errorf("%d readers opened so far, want %d", got, opened)
	}
	if got := f.live.Load(); got != live {
		f.t.Errorf("%d readers open, want %d", got, live)
	}
}

func newTrackedNode(f *trackedFactory) *MKVFSNode {
	file := &MKVFile{Name: "SHOWNAME/rip.mkv", DedupPath: "a.mkvdup", SourceDir: "/src", Size: 100, readerFactory: f}
	return &MKVFSNode{file: file, path: file.Name}
}

func mustOpen(t *testing.T, n *MKVFSNode) fs.FileReleaser {
	t.Helper()
	fh, _, errno := n.Open(context.Background(), syscall.O_RDONLY)
	if errno != 0 {
		t.Fatalf("Open: %v", errno)
	}
	// go-fuse reports no release for an open that returned a nil handle.
	h, ok := fh.(fs.FileReleaser)
	if !ok {
		t.Fatalf("Open returned handle %v, want a fs.FileReleaser", fh)
	}
	return h
}

func mustRead(t *testing.T, n *MKVFSNode, want byte) {
	t.Helper()
	buf := make([]byte, 10)
	if _, errno := n.Read(context.Background(), nil, buf, 0); errno != 0 {
		t.Fatalf("Read: %v", errno)
	}
	if !bytes.Equal(buf, bytes.Repeat([]byte{want}, 10)) {
		t.Errorf("read %q, want all %q", buf, want)
	}
}

func TestRelease_ClosesReaderWithLastHandle(t *testing.T) {
	ctx := context.Background()
	f := &trackedFactory{t: t}
	n := newTrackedNode(f)

	h1, h2 := mustOpen(t, n), mustOpen(t, n)
	f.check(1, 1)
	h1.Release(ctx)
	h1.Release(ctx) // must not count for h2
	f.check(1, 1)
	mustRead(t, n, 'a')
	h2.Release(ctx)
	f.check(1, 0)

	h3 := mustOpen(t, n)
	mustRead(t, n, 'a')
	f.check(2, 1)
	h3.Release(ctx)
	f.check(2, 0)
}

func TestRelease_AfterReaderAlreadyClosed(t *testing.T) {
	ctx := context.Background()
	for name, closeReader := range map[string]func(*MKVFile){
		"disable and enable": func(file *MKVFile) { file.Disable(); file.Enable() },
		"close":              func(file *MKVFile) { file.Close() },
		"reload": func(file *MKVFile) {
			file.mu.Lock()
			defer file.mu.Unlock()
			file.updateFrom(&MKVFile{Name: file.Name, DedupPath: "b.mkvdup", SourceDir: "/src", Size: 100, readerFactory: file.readerFactory})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &trackedFactory{t: t}
			n := newTrackedNode(f)
			h1 := mustOpen(t, n)
			closeReader(n.file)
			f.check(1, 0)

			// The old handle still counts: the new reader stays until both go.
			h2 := mustOpen(t, n)
			f.check(2, 1)
			h1.Release(ctx)
			f.check(2, 1)
			mustRead(t, n, n.file.DedupPath[0])
			h2.Release(ctx)
			f.check(2, 0)
		})
	}
}

func TestOpen_FailureLoggedAndNotCounted(t *testing.T) {
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(old)

	f := &trackedFactory{t: t, initErr: errors.New("mmap: cannot allocate memory")}
	n := newTrackedNode(f) // not verbose
	failOpen := func(reason string) {
		t.Helper()
		logged.Reset()
		if fh, _, errno := n.Open(context.Background(), syscall.O_RDONLY); errno != syscall.EIO || fh != nil {
			t.Errorf("Open = %v, %v; want no handle and EIO", fh, errno)
		}
		if got := logged.String(); !strings.Contains(got, n.file.Name) || !strings.Contains(got, reason) {
			t.Errorf("logged %q, want the file's name and %q", got, reason)
		}
	}

	failOpen("cannot allocate memory")
	f.check(1, 0)
	n.file.Disable()
	failOpen("file disabled")
	f.check(1, 0)

	n.file.Enable()
	f.initErr = nil
	h := mustOpen(t, n)
	f.check(2, 1)
	h.Release(context.Background())
	f.check(2, 0)
}

func TestOpen_FileChangesWhileOpening(t *testing.T) {
	ctx := context.Background()
	opening, resume := make(chan struct{}), make(chan struct{})
	f := &trackedFactory{t: t}
	f.onInit = func(dedupPath string) {
		if dedupPath == "a.mkvdup" {
			opening <- struct{}{}
			<-resume
		}
	}
	type result struct {
		fh    fs.FileHandle
		errno syscall.Errno
	}
	// openDuring runs change while an open is waiting for its storage.
	openDuring := func(n *MKVFSNode, change func()) result {
		t.Helper()
		done := make(chan result)
		go func() {
			fh, _, errno := n.Open(ctx, syscall.O_RDONLY)
			done <- result{fh, errno}
		}()
		<-opening
		changed := make(chan struct{})
		go func() { change(); close(changed) }()
		select {
		case <-changed:
		case <-time.After(10 * time.Second):
			t.Error("blocked by an open that waits for its storage")
		}
		close(resume)
		<-changed
		return <-done
	}

	n := newTrackedNode(f)
	if r := openDuring(n, n.file.Disable); r.errno != syscall.EIO {
		t.Errorf("Open of a file disabled meanwhile: errno %v, want EIO", r.errno)
	}
	f.check(1, 0)

	resume = make(chan struct{})
	n = newTrackedNode(f)
	r := openDuring(n, func() {
		n.file.mu.Lock()
		defer n.file.mu.Unlock()
		n.file.updateFrom(&MKVFile{Name: n.file.Name, DedupPath: "b.mkvdup", SourceDir: "/src", Size: 100, readerFactory: f})
	})
	if r.errno != 0 {
		t.Fatalf("Open of a file reloaded meanwhile: %v", r.errno)
	}
	mustRead(t, n, 'b')
	r.fh.(fs.FileReleaser).Release(ctx)
	f.check(3, 0)

	// Enabled again before the open finishes: the reader opened before the
	// source changed must not be kept.
	resume = make(chan struct{})
	n = newTrackedNode(f)
	r = openDuring(n, func() {
		n.file.Disable()
		n.file.Enable()
		f.onInit = nil
	})
	if r.errno != 0 {
		t.Fatalf("Open of a file disabled and enabled meanwhile: %v", r.errno)
	}
	f.check(5, 1)
	r.fh.(fs.FileReleaser).Release(ctx)
	f.check(5, 0)
}

// TestOpenReadRelease_Concurrent needs -race to check the locking fully.
func TestOpenReadRelease_Concurrent(t *testing.T) {
	old := log.Writer()
	log.SetOutput(&bytes.Buffer{}) // opens of the disabled file are logged
	defer log.SetOutput(old)

	ctx := context.Background()
	f := &trackedFactory{t: t}
	n := newTrackedNode(f)

	stop := make(chan struct{})
	var changer sync.WaitGroup
	changer.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			n.file.Disable()
			n.file.mu.Lock()
			n.file.updateFrom(&MKVFile{Name: n.file.Name, DedupPath: string(rune('a'+i%2)) + ".mkvdup", SourceDir: "/src", Size: 100, readerFactory: f})
			n.file.mu.Unlock()
			time.Sleep(50 * time.Microsecond)
		}
	})

	var reads atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			buf := make([]byte, 64)
			for range 2000 {
				fh, _, errno := n.Open(ctx, syscall.O_RDONLY)
				if errno != 0 {
					continue
				}
				for range 3 {
					// Fails if the reader was closed by a reload or disable.
					if _, errno := n.Read(ctx, fh, buf, 0); errno == 0 {
						reads.Add(1)
					}
				}
				fh.(fs.FileReleaser).Release(ctx)
			}
		})
	}
	wg.Wait()
	close(stop)
	changer.Wait()

	if reads.Load() == 0 {
		t.Error("no read succeeded")
	}
	if got := f.live.Load(); got != 0 {
		t.Errorf("%d readers open after the last release, want 0", got)
	}
	if n.file.handles != 0 {
		t.Errorf("%d handles counted after the last release, want 0", n.file.handles)
	}
}
