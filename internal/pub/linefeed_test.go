package pub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeLinesServer struct {
	mu     sync.Mutex
	status int
	body   string
	etag   string
	hits   int
	cond   []string
}

func (f *fakeLinesServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits++
	f.cond = append(f.cond, r.Header.Get("If-None-Match"))
	if f.etag != "" && r.Header.Get("If-None-Match") == f.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if f.etag != "" {
		w.Header().Set("ETag", f.etag)
	}
	w.WriteHeader(f.status)
	fmt.Fprint(w, f.body)
}

func (f *fakeLinesServer) set(status int, body, etag string) {
	f.mu.Lock()
	f.status, f.body, f.etag = status, body, etag
	f.mu.Unlock()
}

func newTestFeed(t *testing.T, fake *fakeLinesServer) (*LineFeed, *LineStore, *[]string) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	store := NewLineStore()
	feed := NewLineFeed(srv.URL, store, time.Hour)
	var logs []string
	feed.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	return feed, store, &logs
}

func TestLineFeedLoadsAndKeepsLines(t *testing.T) {
	fake := &fakeLinesServer{}
	feed, store, logs := newTestFeed(t, fake)
	ctx := context.Background()

	// Before the branch exists: keep the built-in lines, log once.
	fake.set(http.StatusNotFound, "404: Not Found", "")
	feed.Refresh(ctx)
	feed.Refresh(ctx)
	if store.Get().Format() != DefaultLines().Format() {
		t.Fatal("a 404 changed the lines")
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "404") {
		t.Fatalf("logs = %q", *logs)
	}

	// A good file replaces them.
	fake.set(http.StatusOK, "One.\nTwo.\nThree.\n[christmas]\nHo ho.\n", `"v1"`)
	feed.Refresh(ctx)
	if got := store.Get(); len(got.General) != 3 || got.General[0] != "One." || len(got.Work) != 0 {
		t.Fatalf("lines = %+v", got)
	}
	if last := (*logs)[len(*logs)-1]; !strings.Contains(last, "loaded 3 general, 1 christmas") {
		t.Fatalf("last log = %q", last)
	}

	// Unchanged: a conditional request, nothing logged.
	n := len(*logs)
	feed.Refresh(ctx)
	if fake.cond[len(fake.cond)-1] != `"v1"` {
		t.Fatalf("didn't send If-None-Match: %q", fake.cond)
	}
	if len(*logs) != n {
		t.Fatalf("logged on a 304: %q", (*logs)[n:])
	}

	// A broken file or a server error keeps the last good lines.
	fake.set(http.StatusOK, "Only one line.\n", `"v2"`)
	feed.Refresh(ctx)
	fake.set(http.StatusInternalServerError, "oops", "")
	feed.Refresh(ctx)
	fake.set(http.StatusOK, strings.Repeat("x", MaxLinesFileBytes+10), `"v3"`)
	feed.Refresh(ctx)
	if got := store.Get(); len(got.General) != 3 || got.General[0] != "One." {
		t.Fatalf("a bad answer changed the lines: %+v", got)
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "general lines") {
		t.Fatalf("the bad file wasn't explained: %q", *logs)
	}
}

func TestLineFeedRunStopsWithContext(t *testing.T) {
	fake := &fakeLinesServer{}
	fake.set(http.StatusOK, "One.\nTwo.\nThree.\n", "")
	feed, store, _ := newTestFeed(t, fake)
	feed.Interval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { feed.Run(ctx); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for store.Get().General[0] != "One." {
		if time.Now().After(deadline) {
			t.Fatal("Run never loaded the file")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run didn't stop")
	}
}
