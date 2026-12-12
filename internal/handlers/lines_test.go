package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

const testLinesToken = "test-token-0123456789-abcdefghijklmnop"

type linesResp struct {
	Success  bool              `json:"success"`
	Error    string            `json:"error"`
	Line     storage.PubLine   `json:"line"`
	Lines    []storage.PubLine `json:"lines"`
	Contexts []struct {
		Name string `json:"name"`
	} `json:"contexts"`
}

func linesServer(t *testing.T) *Server {
	t.Helper()
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockHA.Close)
	trustDockerProxy(t, srv)
	srv.SetPubLinesToken(testLinesToken)
	return srv
}

func linesCall(t *testing.T, srv *Server, method, path, token, body, visitor string) (int, linesResp, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = "172.18.0.1:5555"
	req.Header.Set("CF-Connecting-IP", visitor)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var resp linesResp
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp, rec.Header()
}

func TestLinesAPIOffWithoutToken(t *testing.T) {
	srv := linesServer(t)
	for _, tok := range []string{"", "too-short"} {
		srv.SetPubLinesToken(tok)
		for _, c := range []struct{ method, path string }{
			{"GET", "/api/lines"}, {"POST", "/api/lines"}, {"POST", "/api/lines/1/disable"},
		} {
			if code, _, _ := linesCall(t, srv, c.method, c.path, tok, "", "203.0.113.5"); code != http.StatusNotFound {
				t.Errorf("token %q, %s %s: got %d, want 404", tok, c.method, c.path, code)
			}
		}
	}
}

func TestLinesAPIListAddSwitch(t *testing.T) {
	srv := linesServer(t)
	const v = "203.0.113.5"

	code, list, hdr := linesCall(t, srv, "GET", "/api/lines", testLinesToken, "", v)
	if code != http.StatusOK || len(list.Lines) != len(pub.DefaultLines()) || len(list.Contexts) < 5 {
		t.Fatalf("list: %d, %d lines, %d contexts", code, len(list.Lines), len(list.Contexts))
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", hdr.Get("Cache-Control"))
	}

	code, add, _ := linesCall(t, srv, "POST", "/api/lines", testLinesToken,
		`{"text":"  Cam is backing the bar, not the horses.  ","context":"Melbourne-Cup"}`, v)
	if code != http.StatusCreated || add.Line.Text != "Cam is backing the bar, not the horses." || add.Line.Context != "melbourne-cup" || !add.Line.Enabled {
		t.Fatalf("add: %d %+v", code, add)
	}
	// The detector has it straight away.
	if srv.detector.Lines().Len() != len(pub.DefaultLines())+1 {
		t.Fatalf("detector has %d lines", srv.detector.Lines().Len())
	}

	code, dup, _ := linesCall(t, srv, "POST", "/api/lines", testLinesToken,
		`{"text":"Cam is backing the bar, not the horses.","context":"melbourne-cup"}`, v)
	if code != http.StatusConflict || dup.Line.ID != add.Line.ID {
		t.Fatalf("duplicate: %d %+v", code, dup)
	}

	path := "/api/lines/" + strconv.FormatInt(add.Line.ID, 10)
	code, off, _ := linesCall(t, srv, "POST", path+"/disable", testLinesToken, "", v)
	if code != http.StatusOK || off.Line.Enabled {
		t.Fatalf("disable: %d %+v", code, off)
	}
	if srv.detector.Lines().Len() != len(pub.DefaultLines()) {
		t.Fatalf("detector still has the disabled line")
	}
	code, on, _ := linesCall(t, srv, "POST", path+"/enable", testLinesToken, "", v)
	if code != http.StatusOK || !on.Line.Enabled {
		t.Fatalf("enable: %d %+v", code, on)
	}

	_, onlyOn, _ := linesCall(t, srv, "GET", "/api/lines?enabled=1", testLinesToken, "", v)
	if len(onlyOn.Lines) != len(pub.DefaultLines())+1 {
		t.Fatalf("enabled=1 listed %d", len(onlyOn.Lines))
	}

	for _, p := range []string{"/api/lines/999999/enable", "/api/lines/abc/disable", "/api/lines/0/disable"} {
		if code, _, _ := linesCall(t, srv, "POST", p, testLinesToken, "", v); code != http.StatusNotFound {
			t.Errorf("%s: got %d", p, code)
		}
	}
	// No way to delete.
	for _, m := range []string{"DELETE", "PUT", "PATCH"} {
		if code, _, _ := linesCall(t, srv, m, path, testLinesToken, "", v); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
			t.Errorf("%s %s: got %d", m, path, code)
		}
	}
}

func TestLinesAPIRejectsBadInput(t *testing.T) {
	srv := linesServer(t)
	cases := map[string]string{
		"html":          `{"text":"<script>alert(1)</script>","context":"general"}`,
		"too long":      `{"text":"` + strings.Repeat("x", pub.MaxLineRunes+1) + `","context":"general"}`,
		"empty":         `{"text":"   ","context":"general"}`,
		"newline":       `{"text":"two\nlines","context":"general"}`,
		"bad context":   `{"text":"Fine.","context":"xmas"}`,
		"bad date":      `{"text":"Fine.","context":"dates 02-30"}`,
		"unknown field": `{"text":"Fine.","context":"general","enabled":false}`,
		"not json":      `text=Fine`,
	}
	for name, body := range cases {
		if code, resp, _ := linesCall(t, srv, "POST", "/api/lines", testLinesToken, body, "203.0.113.5"); code != http.StatusBadRequest {
			t.Errorf("%s: got %d (%s)", name, code, resp.Error)
		}
	}
	req := httptest.NewRequest("POST", "/api/lines", strings.NewReader(`{"text":"Fine.","context":""}`))
	req.Header.Set("Authorization", "Bearer "+testLinesToken)
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: got %d", rec.Code)
	}
}

func TestLinesAPIBadTokensLockOutOneVisitor(t *testing.T) {
	srv := linesServer(t)
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }

	for i := 0; i < maxLineAuthFailures; i++ {
		if code, _, hdr := linesCall(t, srv, "GET", "/api/lines", "wrong-token", "", "203.0.113.66"); code != http.StatusUnauthorized || hdr.Get("WWW-Authenticate") == "" {
			t.Fatalf("bad token %d: got %d", i, code)
		}
	}
	// Locked out, even with the right token.
	if code, _, _ := linesCall(t, srv, "GET", "/api/lines", testLinesToken, "", "203.0.113.66"); code != http.StatusTooManyRequests {
		t.Fatalf("locked visitor: got %d", code)
	}
	// Someone else isn't.
	if code, _, _ := linesCall(t, srv, "GET", "/api/lines", testLinesToken, "", "198.51.100.7"); code != http.StatusOK {
		t.Fatalf("other visitor: got %d", code)
	}
	// No token at all counts as a failure too.
	if code, _, _ := linesCall(t, srv, "GET", "/api/lines", "", "", "198.51.100.8"); code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d", code)
	}
	// The lockout ends.
	now = now.Add(lineAuthFailureWindow + time.Minute)
	if code, _, _ := linesCall(t, srv, "GET", "/api/lines", testLinesToken, "", "203.0.113.66"); code != http.StatusOK {
		t.Fatalf("after the window: got %d", code)
	}
}

func TestLinesAPIWriteCap(t *testing.T) {
	srv := linesServer(t)
	srv.lineWrites = loginFailure{first: srv.now(), count: maxLineWritesPerHour}
	if code, _, _ := linesCall(t, srv, "POST", "/api/lines/1/disable", testLinesToken, "", "203.0.113.5"); code != http.StatusTooManyRequests {
		t.Fatalf("past the cap: got %d", code)
	}
}

func TestLinesAPIRefusedOnPrerelease(t *testing.T) {
	srv := linesServer(t)
	srv.SetBuild(Build{Version: "test", Prerelease: true})
	if code, _, _ := linesCall(t, srv, "POST", "/api/lines", testLinesToken, `{"text":"Fine.","context":"general"}`, "203.0.113.5"); code != http.StatusForbidden {
		t.Fatalf("pre-release add: got %d", code)
	}
}

func TestLinesFromDatabaseReachTheSite(t *testing.T) {
	srv := linesServer(t)
	lines, _ := srv.store.ListPubLines(true)
	for _, l := range lines {
		if _, err := srv.store.SetPubLineEnabled(l.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.store.AddPubLine("Only this one.", "general", "test"); err != nil {
		t.Fatal(err)
	}
	srv.ReloadPubLines()
	if srv.detector.Lines().Len() != 1 {
		t.Fatalf("detector has %d lines", srv.detector.Lines().Len())
	}
}
