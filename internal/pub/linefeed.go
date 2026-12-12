package pub

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// LineFeed keeps a LineStore up to date from a lines file at a URL. In
// production that's publines.txt on the repo's publines branch: the repo is
// public, so it needs no credentials, and only people who can push to the
// repo can change it.
type LineFeed struct {
	URL      string
	Store    *LineStore
	Client   *http.Client
	Interval time.Duration
	Logf     func(format string, args ...any)

	etag    string
	lastErr string
	loaded  bool
}

// NewLineFeed reads url every interval into store.
func NewLineFeed(url string, store *LineStore, interval time.Duration) *LineFeed {
	return &LineFeed{
		URL:      url,
		Store:    store,
		Client:   &http.Client{Timeout: 15 * time.Second},
		Interval: interval,
		Logf:     log.Printf,
	}
}

// Run reads the file now and then every Interval until ctx ends.
func (f *LineFeed) Run(ctx context.Context) {
	t := time.NewTicker(f.Interval)
	defer t.Stop()
	for {
		f.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Refresh reads the file once. On any problem it keeps the lines it has
// and logs the problem once, until it changes or clears.
func (f *LineFeed) Refresh(ctx context.Context) {
	changed, err := f.fetch(ctx)
	if err != nil {
		if msg := err.Error(); msg != f.lastErr {
			f.lastErr = msg
			f.Logf("Pub lines: keeping the current lines: %v", err)
		}
		return
	}
	if f.lastErr != "" {
		f.lastErr = ""
		if !changed {
			f.Logf("Pub lines: reading %s works again", f.URL)
		}
	}
	if changed {
		f.Logf("Pub lines: loaded %s from %s", f.Store.Get().Summary(), f.URL)
	}
}

func (f *LineFeed) fetch(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return false, err
	}
	if f.etag != "" {
		req.Header.Set("If-None-Match", f.etag)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return false, nil
	case http.StatusOK:
	default:
		return false, fmt.Errorf("%s answered %s", f.URL, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxLinesFileBytes+1))
	if err != nil {
		return false, err
	}
	set, err := ParseLines(body)
	if err != nil {
		return false, fmt.Errorf("the file at %s isn't usable: %w", f.URL, err)
	}
	f.etag = resp.Header.Get("ETag")
	first := !f.loaded
	f.loaded = true
	if f.Store.Get().Format() == set.Format() {
		return first, nil
	}
	f.Store.Set(set)
	return true, nil
}
