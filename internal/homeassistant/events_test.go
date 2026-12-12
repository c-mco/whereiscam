package homeassistant

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeHA is a tiny Home Assistant websocket server. script runs once the
// client connects; it talks raw frames so the test checks the wire format.
type fakeHA struct {
	t      *testing.T
	token  string
	script func(c *serverConn)
}

type serverConn struct {
	t  *testing.T
	nc net.Conn
	r  *bufio.Reader
}

func (h *fakeHA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/websocket" || r.Header.Get("Upgrade") != "websocket" {
		http.NotFound(w, r)
		return
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
	nc, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		h.t.Error(err)
		return
	}
	defer nc.Close()
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n")
	buf.WriteString("Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
	buf.Flush()
	c := &serverConn{t: h.t, nc: nc, r: buf.Reader}

	c.send(map[string]any{"type": "auth_required"})
	auth := c.recv()
	if auth["access_token"] != h.token {
		c.send(map[string]any{"type": "auth_invalid", "message": "Invalid access token"})
		return
	}
	c.send(map[string]any{"type": "auth_ok"})
	h.script(c)
}

// frame writes one unmasked server frame.
func (c *serverConn) frame(fin bool, opcode byte, payload []byte) {
	b := opcode
	if fin {
		b |= 0x80
	}
	head := []byte{b}
	if n := len(payload); n < 126 {
		head = append(head, byte(n))
	} else {
		head = append(head, 126)
		head = binary.BigEndian.AppendUint16(head, uint16(n))
	}
	if _, err := c.nc.Write(append(head, payload...)); err != nil {
		c.t.Logf("server write: %v", err)
	}
}

func (c *serverConn) send(v any) {
	b, _ := json.Marshal(v)
	c.frame(true, 0x1, b)
}

// recv reads one masked client frame, failing if it isn't masked.
func (c *serverConn) recv() map[string]any {
	c.t.Helper()
	opcode, payload := c.recvFrame()
	if opcode != 0x1 {
		c.t.Fatalf("want a text frame, got opcode %d", opcode)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		c.t.Fatal(err)
	}
	return m
}

func (c *serverConn) recvFrame() (byte, []byte) {
	c.t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		c.t.Fatal(err)
	}
	if head[1]&0x80 == 0 {
		c.t.Fatal("client frames must be masked")
	}
	n := int(head[1] & 0x7F)
	if n == 126 {
		var ext [2]byte
		io.ReadFull(c.r, ext[:])
		n = int(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	io.ReadFull(c.r, mask[:])
	payload := make([]byte, n)
	io.ReadFull(c.r, payload)
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return head[0] & 0x0F, payload
}

func TestListenForEventsDeliversEvents(t *testing.T) {
	got := make(chan Event, 4)
	ha := &fakeHA{t: t, token: "secret", script: func(c *serverConn) {
		sub := c.recv()
		if sub["type"] != "subscribe_events" || sub["event_type"] != "mobile_app_notification_action" {
			t.Errorf("subscribe = %v", sub)
		}
		c.send(map[string]any{"id": sub["id"], "type": "result", "success": true})

		// A ping must be answered with a pong carrying the same payload.
		c.frame(true, 0x9, []byte("hi"))
		if op, p := c.recvFrame(); op != 0xA || string(p) != "hi" {
			t.Errorf("want pong hi, got %d %q", op, p)
		}
		// An event split across two frames, then one for another type.
		ev, _ := json.Marshal(map[string]any{"id": sub["id"], "type": "event", "event": map[string]any{
			"event_type": "mobile_app_notification_action",
			"data":       map[string]any{"action": "WHEREISCAM_INVITE_omw_1_abc"},
			"time_fired": "2026-12-12T03:50:00+00:00",
		}})
		c.frame(false, 0x1, ev[:10])
		c.frame(true, 0x0, ev[10:])
		c.send(map[string]any{"id": sub["id"], "type": "event", "event": map[string]any{"event_type": "something_else"}})
		// Hold the connection until the client goes away.
		io.Copy(io.Discard, c.r)
	}}
	srv := httptest.NewServer(ha)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewClient(srv.URL, "secret", 0)
	go c.ListenForEvents(ctx, "mobile_app_notification_action", func(e Event) { got <- e })

	select {
	case e := <-got:
		if e.Data["action"] != "WHEREISCAM_INVITE_omw_1_abc" || e.TimeFired.IsZero() {
			t.Errorf("event = %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event delivered")
	}
	select {
	case e := <-got:
		t.Errorf("events of other types must be dropped, got %+v", e)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestListenOnceReportsBadToken(t *testing.T) {
	ha := &fakeHA{t: t, token: "right", script: func(c *serverConn) {}}
	srv := httptest.NewServer(ha)
	defer srv.Close()
	c := NewClient(srv.URL, "wrong", 0)
	err := c.listenOnce(context.Background(), "x", func(Event) {})
	if err != errAuthRejected {
		t.Fatalf("err = %v, want errAuthRejected", err)
	}
}

func TestListenOnceStopsWhenCancelled(t *testing.T) {
	ha := &fakeHA{t: t, token: "secret", script: func(c *serverConn) {
		sub := c.recv()
		c.send(map[string]any{"id": sub["id"], "type": "result", "success": true})
		io.Copy(io.Discard, c.r)
	}}
	srv := httptest.NewServer(ha)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewClient(srv.URL, "secret", 0).listenOnce(ctx, "x", func(Event) {}) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("listener didn't stop after cancel")
	}
}

func TestListenOnceRefusedUpgrade(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if err := NewClient(srv.URL, "t", 0).listenOnce(context.Background(), "x", func(Event) {}); err == nil {
		t.Fatal("want an error when the upgrade is refused")
	}
}
