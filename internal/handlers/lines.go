package handlers

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

// The private API for the "not at a pub" lines: list them, add one, switch
// one on or off. There's no delete: a line is retired by switching it off.
// Every call needs "Authorization: Bearer <PUB_LINES_TOKEN>"; without a
// token configured the endpoints answer 404, as if they weren't there.

const (
	// MinPubLinesTokenLen is the shortest token the API accepts as configured.
	MinPubLinesTokenLen = 32
	// maxLineAuthFailures bad tokens from one visitor within
	// lineAuthFailureWindow lock that visitor out for the rest of the window.
	maxLineAuthFailures   = 5
	lineAuthFailureWindow = time.Hour
	// maxLineWritesPerHour caps adds and switches site-wide, whoever holds
	// the token.
	maxLineWritesPerHour = 200
)

// SetPubLinesToken turns the lines API on with token, or off with "". A
// token shorter than MinPubLinesTokenLen leaves it off.
func (s *Server) SetPubLinesToken(token string) {
	token = strings.TrimSpace(token)
	if token != "" && len(token) < MinPubLinesTokenLen {
		log.Printf("Warning: PUB_LINES_TOKEN is shorter than %d characters; the lines API stays off", MinPubLinesTokenLen)
		token = ""
	}
	s.mu.Lock()
	s.pubLinesToken = token
	s.mu.Unlock()
}

func (s *Server) routesPubLines() {
	s.mux.HandleFunc("GET /api/lines", s.handleLinesList)
	s.mux.HandleFunc("POST /api/lines", s.handleLinesAdd)
	s.mux.HandleFunc("POST /api/lines/{id}/enable", s.handleLinesSwitch(true))
	s.mux.HandleFunc("POST /api/lines/{id}/disable", s.handleLinesSwitch(false))
}

// requireLinesToken checks the bearer token, counting failures per visitor.
// It writes the answer and returns false when the request can't go on.
func (s *Server) requireLinesToken(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	token := s.pubLinesToken
	s.mu.Unlock()
	if token == "" || s.store == nil {
		http.NotFound(w, r)
		return false
	}

	visitor, counted := visitorAddress(s.trustedProxies.ClientIP(r))
	if counted && s.lineAuthLocked(visitor) {
		jsonError(w, http.StatusTooManyRequests, "Too many bad tokens. Try again later.")
		return false
	}

	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	want := sha256.Sum256([]byte(token))
	have := sha256.Sum256([]byte(strings.TrimSpace(got)))
	if !ok || subtle.ConstantTimeCompare(want[:], have[:]) != 1 {
		if counted {
			s.recordLineAuthFailure(visitor)
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="pub lines"`)
		jsonError(w, http.StatusUnauthorized, "Unauthorized")
		return false
	}
	return true
}

func (s *Server) lineAuthLocked(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.lineAuthFailures[ip]
	if !ok {
		return false
	}
	if s.now().Sub(f.first) > lineAuthFailureWindow {
		delete(s.lineAuthFailures, ip)
		return false
	}
	return f.count >= maxLineAuthFailures
}

func (s *Server) recordLineAuthFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lineAuthFailures == nil {
		s.lineAuthFailures = map[string]*loginFailure{}
	}
	now := s.now()
	for k, f := range s.lineAuthFailures {
		if now.Sub(f.first) > lineAuthFailureWindow {
			delete(s.lineAuthFailures, k)
		}
	}
	f, ok := s.lineAuthFailures[ip]
	if !ok {
		f = &loginFailure{first: now}
		s.lineAuthFailures[ip] = f
	}
	f.count++
}

// allowLineWrite counts one write against the site-wide hourly cap.
func (s *Server) allowLineWrite() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.lineWrites.first) > time.Hour {
		s.lineWrites = loginFailure{first: now}
	}
	if s.lineWrites.count >= maxLineWritesPerHour {
		return false
	}
	s.lineWrites.count++
	return true
}

type lineContextDoc struct {
	Name   string `json:"name"`
	Covers string `json:"covers"`
}

func lineContextDocs() []lineContextDoc {
	docs := []lineContextDoc{
		{"general", "any time nothing more specific applies"},
		{"work", "Cam is at work"},
		{"busy", "Cam's calendar has something on right now"},
	}
	for _, n := range pub.NamedContexts {
		docs = append(docs, lineContextDoc{n.Name, n.Covers})
	}
	return append(docs,
		lineContextDoc{"dates MM-DD[..MM-DD]", "those days every year (Melbourne time); may wrap past New Year"},
		lineContextDoc{"dates YYYY-MM-DD[..YYYY-MM-DD]", "those days in that year only, for events whose dates move"},
	)
}

func (s *Server) handleLinesList(w http.ResponseWriter, r *http.Request) {
	if !s.requireLinesToken(w, r) {
		return
	}
	lines, err := s.store.ListPubLines(r.URL.Query().Get("enabled") == "1")
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Couldn't read the lines.")
		return
	}
	if lines == nil {
		lines = []storage.PubLine{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":   true,
		"lines":     lines,
		"contexts":  lineContextDocs(),
		"max_chars": pub.MaxLineRunes,
	})
}

type addLineReq struct {
	Text    string `json:"text"`
	Context string `json:"context"`
}

func (s *Server) handleLinesAdd(w http.ResponseWriter, r *http.Request) {
	if !s.requireLinesToken(w, r) {
		return
	}
	if !isJSON(r) {
		jsonError(w, http.StatusUnsupportedMediaType, "Send JSON.")
		return
	}
	var req addLineReq
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, `Send {"text": "...", "context": "..."}.`)
		return
	}
	text, err := pub.CheckLineText(req.Text)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, err := pub.ParseContext(req.Context)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.allowLineWrite() {
		jsonError(w, http.StatusTooManyRequests, "Too many changes this hour. Try again later.")
		return
	}

	line, err := s.store.AddPubLine(text, ctx.String(), "api")
	switch {
	case errors.Is(err, storage.ErrPubLineExists):
		writeJSON(w, http.StatusConflict, map[string]interface{}{"success": false, "error": err.Error(), "line": line})
		return
	case errors.Is(err, storage.ErrPubLinesFull):
		jsonError(w, http.StatusInsufficientStorage, "The lines table is full. Ask Cam.")
		return
	case err != nil:
		jsonError(w, http.StatusInternalServerError, "Couldn't save the line.")
		return
	}
	s.ReloadPubLines()
	log.Printf("Pub lines: added line %d (%s)", line.ID, line.Context)
	writeJSON(w, http.StatusCreated, map[string]interface{}{"success": true, "line": line})
}

func (s *Server) handleLinesSwitch(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.requireLinesToken(w, r) {
			return
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id < 1 {
			jsonError(w, http.StatusNotFound, "No line with that id.")
			return
		}
		if !s.allowLineWrite() {
			jsonError(w, http.StatusTooManyRequests, "Too many changes this hour. Try again later.")
			return
		}
		line, err := s.store.SetPubLineEnabled(id, enabled)
		if errors.Is(err, storage.ErrPubLineNotFound) {
			jsonError(w, http.StatusNotFound, "No line with that id.")
			return
		}
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "Couldn't change the line.")
			return
		}
		s.ReloadPubLines()
		state := "off"
		if enabled {
			state = "on"
		}
		log.Printf("Pub lines: switched line %d %s", line.ID, state)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "line": line})
	}
}

// ReloadPubLines copies the enabled lines from the database into the
// detector. On an error it keeps the lines it has.
func (s *Server) ReloadPubLines() {
	if s.store == nil || s.detector == nil {
		return
	}
	rows, err := s.store.ListPubLines(true)
	if err != nil {
		log.Printf("Pub lines: keeping the current lines, can't read the database: %v", err)
		return
	}
	lines := make([]pub.Line, 0, len(rows))
	for _, l := range rows {
		lines = append(lines, pub.Line{Text: l.Text, Context: l.Context})
	}
	s.detector.Lines().Set(lines)
}

// RunPubLinesReload reloads the lines every interval until ctx ends, so a
// copy picks up changes another copy made (during a deploy two share the
// database).
func (s *Server) RunPubLinesReload(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.ReloadPubLines()
		}
	}
}
