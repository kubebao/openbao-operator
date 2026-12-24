package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kubebao/openbao-operator/internal/port/blobstore"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	backupProgressInterval = 30 * time.Second
	// Bound the log of a backup that stalls. Phase changes are still logged after the last report.
	backupProgressMaxReports = 120
)

// backupProgress logs when each backup phase starts and ends, and repeats the phases
// that are still running. Lines contain only fixed names, durations and byte counts.
type backupProgress struct {
	mu            sync.Mutex
	out           io.Writer
	running       []*backupPhase
	lastCompleted string
}

type backupPhase struct {
	name     string
	started  time.Time
	transfer *backupTransfer
}

// backupTransfer observes one end of the local pipe between the snapshot and the upload.
// bytes counts what the pipe passed at this end. A client can still buffer those bytes, so
// they are not proof of what a backend sent or stored. pending is set during a pipe call:
// the phase then waits for its peer. Otherwise it runs in its client, which can be waiting
// for the backend or the network, or working locally. Neither state proves a backend fault.
type backupTransfer struct {
	bytes   atomic.Int64
	pending atomic.Bool
	backend string
	peer    string
}

func newBackupProgress(out io.Writer) *backupProgress {
	return &backupProgress{out: out, lastCompleted: "none"}
}

// report logs the running phases until the returned function is called.
func (p *backupProgress) report() (stop func()) {
	done := make(chan struct{})
	var worker sync.WaitGroup
	worker.Go(func() {
		ticker := time.NewTicker(backupProgressInterval)
		defer ticker.Stop()
		for range backupProgressMaxReports {
			select {
			case <-done:
				return
			case <-ticker.C:
				p.logRunning()
			}
		}
	})
	return func() {
		close(done)
		worker.Wait()
	}
}

func (p *backupProgress) logRunning() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, phase := range p.running {
		p.log(phase, "running", " last_completed="+p.lastCompleted)
	}
}

func (p *backupProgress) start(name string, transfer *backupTransfer) (finish func(error)) {
	phase := &backupPhase{name: name, started: time.Now(), transfer: transfer}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = append(p.running, phase)
	p.log(phase, "started", "")
	return func(err error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.running = slices.DeleteFunc(p.running, func(other *backupPhase) bool { return other == phase })
		if err != nil {
			// The error can name addresses and objects. The executor reports it on exit.
			p.log(phase, "failed", "")
			return
		}
		p.lastCompleted = name
		p.log(phase, "completed", "")
	}
}

func (p *backupProgress) log(phase *backupPhase, status, suffix string) {
	var line strings.Builder
	fmt.Fprintf(&line, "backup progress: phase=%s status=%s", phase.name, status)
	if status != "started" {
		fmt.Fprintf(&line, " elapsed=%s", time.Since(phase.started).Round(time.Millisecond))
		if t := phase.transfer; t != nil {
			fmt.Fprintf(&line, " bytes=%d", t.bytes.Load())
			if status == "running" {
				waitingFor := t.backend
				if t.pending.Load() {
					waitingFor = t.peer
				}
				fmt.Fprintf(&line, " waiting_for=%s", waitingFor)
			}
		}
	}
	_, _ = fmt.Fprintln(p.out, line.String()+suffix)
}

func observePhase[T any](p *backupProgress, name string, action func() (T, error)) (T, error) {
	finish := p.start(name, nil)
	result, err := action()
	finish(err)
	return result, err
}

func (t *backupTransfer) count(call func([]byte) (int, error), data []byte) (int, error) {
	t.pending.Store(true)
	n, err := call(data)
	t.pending.Store(false)
	t.bytes.Add(int64(n))
	return n, err
}

type snapshotProgressWriter struct {
	io.Writer
	*backupTransfer
}

func (w snapshotProgressWriter) Write(data []byte) (int, error) { return w.count(w.Writer.Write, data) }

type uploadProgressReader struct {
	io.Reader
	*backupTransfer
}

func (r uploadProgressReader) Read(data []byte) (int, error) { return r.count(r.Reader.Read, data) }

// observedSnapshotSource and observedBackupStore record the calls that publish a snapshot.
type observedSnapshotSource struct {
	portopenbao.ClusterActions
	progress *backupProgress
}

func (s observedSnapshotSource) Snapshot(ctx context.Context, writer io.Writer) error {
	transfer := &backupTransfer{backend: "openbao", peer: "upload"}
	finish := s.progress.start("snapshot", transfer)
	err := s.ClusterActions.Snapshot(ctx, snapshotProgressWriter{writer, transfer})
	finish(err)
	return err
}

type observedBackupStore struct {
	blobstore.BlobStore
	progress *backupProgress
}

func (s observedBackupStore) Upload(ctx context.Context, key string, body io.Reader) error {
	transfer := &backupTransfer{backend: "storage", peer: "snapshot"}
	finish := s.progress.start("upload", transfer)
	err := s.BlobStore.Upload(ctx, key, uploadProgressReader{body, transfer})
	finish(err)
	return err
}

func (s observedBackupStore) Head(ctx context.Context, key string) (*blobstore.ObjectInfo, error) {
	return observePhase(s.progress, "object_metadata", func() (*blobstore.ObjectInfo, error) {
		return s.BlobStore.Head(ctx, key)
	})
}

func (s observedBackupStore) Delete(ctx context.Context, key string) error {
	finish := s.progress.start("cleanup", nil)
	err := s.BlobStore.Delete(ctx, key)
	finish(err)
	return err
}
