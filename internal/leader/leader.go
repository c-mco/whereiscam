// Package leader makes sure only one copy of the app runs the background work
// (the Home Assistant poller that sends alerts, and the invite button
// listener) when two copies share the database during a deploy.
//
// It uses an exclusive flock on a file next to the database. The kernel
// drops the lock when the holder exits or crashes, so a dead process can
// never keep it.
package leader

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Elector runs background work only while it holds the lock.
type Elector struct {
	path  string
	retry time.Duration

	leading atomic.Bool
	mu      sync.Mutex
	file    *os.File
}

// New returns an Elector for the lock file at path. retry is how often a
// copy that isn't leading tries to take over.
func New(path string, retry time.Duration) *Elector {
	if retry <= 0 {
		retry = 2 * time.Second
	}
	return &Elector{path: path, retry: retry}
}

// Leading reports whether this copy holds the lock right now.
func (e *Elector) Leading() bool { return e.leading.Load() }

// TryAcquire takes the lock if nobody holds it. It never blocks.
func (e *Elector) TryAcquire() (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.file != nil {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(e.path), 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(e.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return false, nil
		}
		return false, fmt.Errorf("lock %s: %w", e.path, err)
	}
	// Leave a note for whoever looks at the file: which process leads.
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("%d\n", os.Getpid())), 0)
	e.file = f
	e.leading.Store(true)
	return true, nil
}

// Release gives the lock up. It's safe to call when not leading.
func (e *Elector) Release() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.file == nil {
		return
	}
	e.leading.Store(false)
	_ = syscall.Flock(int(e.file.Fd()), syscall.LOCK_UN)
	_ = e.file.Close()
	e.file = nil
}

// Run waits until it holds the lock, then calls work with a context that ends
// when ctx does. When work returns (after ctx ends), it releases the lock so
// the other copy can take over straight away. Run returns once work has
// returned, or when ctx ends before the lock was ever taken.
func (e *Elector) Run(ctx context.Context, work func(ctx context.Context)) {
	waiting := false
	for {
		ok, err := e.TryAcquire()
		if err != nil {
			log.Printf("leader: %v", err)
		}
		if ok {
			if waiting {
				log.Printf("leader: took over the background work")
			}
			break
		}
		if !waiting {
			log.Printf("leader: another copy runs the background work; this one serves pages only until it stops")
			waiting = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.retry):
		}
	}
	defer e.Release()
	work(ctx)
}
