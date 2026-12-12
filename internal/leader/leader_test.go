package leader

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnlyOneLeads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leader.lock")
	a, b := New(path, 10*time.Millisecond), New(path, 10*time.Millisecond)

	if ok, err := a.TryAcquire(); !ok || err != nil {
		t.Fatalf("first copy should lead: ok=%v err=%v", ok, err)
	}
	if ok, err := b.TryAcquire(); ok || err != nil {
		t.Fatalf("second copy must not lead while the first does: ok=%v err=%v", ok, err)
	}
	a.Release()
	if a.Leading() {
		t.Fatal("released copy still says it leads")
	}
	if ok, _ := b.TryAcquire(); !ok {
		t.Fatal("second copy should take over once the first lets go")
	}
	b.Release()
}

// The work runs in one copy at a time, and moves to the waiting copy as soon
// as the leading one stops: the shape of a deploy.
func TestRunHandsOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leader.lock")
	old, next := New(path, 10*time.Millisecond), New(path, 10*time.Millisecond)

	var running atomic.Int32
	var overlap atomic.Bool
	work := func(started chan<- struct{}) func(context.Context) {
		return func(ctx context.Context) {
			if running.Add(1) > 1 {
				overlap.Store(true)
			}
			close(started)
			<-ctx.Done()
			running.Add(-1)
		}
	}

	oldCtx, stopOld := context.WithCancel(context.Background())
	oldStarted, oldDone := make(chan struct{}), make(chan struct{})
	go func() { old.Run(oldCtx, work(oldStarted)); close(oldDone) }()
	<-oldStarted

	nextCtx, stopNext := context.WithCancel(context.Background())
	defer stopNext()
	nextStarted := make(chan struct{})
	go next.Run(nextCtx, work(nextStarted))

	select {
	case <-nextStarted:
		t.Fatal("waiting copy started the work while the old one still led")
	case <-time.After(100 * time.Millisecond):
	}

	stopOld()
	<-oldDone
	select {
	case <-nextStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("waiting copy didn't take over")
	}
	if overlap.Load() {
		t.Fatal("both copies ran the work at once")
	}
	if !next.Leading() || old.Leading() {
		t.Fatalf("leading flags wrong: old=%v next=%v", old.Leading(), next.Leading())
	}
}

func TestRunGivesUpWhenStoppedBeforeLeading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leader.lock")
	holder := New(path, time.Hour)
	if ok, _ := holder.TryAcquire(); !ok {
		t.Fatal("holder should lead")
	}
	defer holder.Release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ran := false
	go func() { New(path, 10*time.Millisecond).Run(ctx, func(context.Context) { ran = true }); close(done) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run didn't return after its context ended")
	}
	if ran {
		t.Fatal("work ran without the lock")
	}
}
