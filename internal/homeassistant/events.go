package homeassistant

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Home Assistant pushes events over its websocket API only, and the standard
// library has no websocket client, so this file carries a small one: just
// enough of RFC 6455 to log in, subscribe to one event type and read events.

// Event is one Home Assistant event from the bus.
type Event struct {
	Type      string         `json:"event_type"`
	Data      map[string]any `json:"data"`
	Origin    string         `json:"origin"`
	TimeFired time.Time      `json:"time_fired"`
}

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// wsMaxMessage caps one incoming message. Subscribed events are small;
	// anything bigger is a fault, not something to buffer.
	wsMaxMessage = 1 << 20
	// wsPingEvery and wsDeadAfter catch a connection that went quiet without
	// closing (Wi-Fi drop, Home Assistant frozen).
	wsPingEvery = 30 * time.Second
	wsDeadAfter = 75 * time.Second
	// The listener retries with backoff between these bounds.
	wsRetryMin = 2 * time.Second
	wsRetryMax = 2 * time.Minute
)

var errAuthRejected = errors.New("home assistant rejected the access token")

// ListenForEvents keeps a websocket subscription to eventType open until ctx
// ends, reconnecting with backoff, and calls handle for each event in order.
// A rejected token is logged and retried slowly, since it won't fix itself
// until someone changes the token.
func (c *Client) ListenForEvents(ctx context.Context, eventType string, handle func(Event)) {
	wait := wsRetryMin
	for {
		start := time.Now()
		err := c.listenOnce(ctx, eventType, handle)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > 5*time.Minute {
			wait = wsRetryMin // it ran fine for a while; this is a fresh fault
		}
		if errors.Is(err, errAuthRejected) {
			wait = wsRetryMax
		}
		log.Printf("Home Assistant events (%s): %v; retrying in %s", eventType, err, wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait *= 2
		if wait > wsRetryMax {
			wait = wsRetryMax
		}
	}
}

// listenOnce runs one connection until it fails or ctx ends.
func (c *Client) listenOnce(ctx context.Context, eventType string, handle func(Event)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	conn, err := c.dialWebsocket(ctx)
	if err != nil {
		return err
	}
	// Closing the connection is how a cancelled context or a dead link stops
	// the blocking read below.
	var closeOnce sync.Once
	closeConn := func() { closeOnce.Do(func() { conn.Close() }) }
	defer closeConn()
	go func() {
		<-ctx.Done()
		closeConn()
	}()

	if err := c.wsLogin(conn); err != nil {
		return err
	}
	if err := conn.writeJSON(map[string]any{"id": 1, "type": "subscribe_events", "event_type": eventType}); err != nil {
		return err
	}

	// Watchdog: ping on a timer, and drop the link if nothing at all (event,
	// result or pong) arrives for wsDeadAfter.
	var mu sync.Mutex
	lastHeard := time.Now()
	heard := func() { mu.Lock(); lastHeard = time.Now(); mu.Unlock() }
	go func() {
		ticker := time.NewTicker(wsPingEvery)
		defer ticker.Stop()
		id := 1
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				mu.Lock()
				quiet := time.Since(lastHeard)
				mu.Unlock()
				if quiet > wsDeadAfter {
					log.Printf("Home Assistant events: no reply for %s, reconnecting", quiet.Round(time.Second))
					closeConn()
					return
				}
				id++
				if err := conn.writeJSON(map[string]any{"id": id, "type": "ping"}); err != nil {
					closeConn()
					return
				}
			}
		}
	}()

	subscribed := false
	for {
		raw, err := conn.readMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("connection lost: %w", err)
		}
		heard()
		var msg struct {
			ID      int    `json:"id"`
			Type    string `json:"type"`
			Success bool   `json:"success"`
			Event   *Event `json:"event"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch {
		case msg.Type == "result" && msg.ID == 1:
			if !msg.Success {
				reason := "unknown error"
				if msg.Error != nil {
					reason = msg.Error.Message
				}
				return fmt.Errorf("subscribe failed: %s", reason)
			}
			if !subscribed {
				subscribed = true
				log.Printf("Home Assistant events: listening for %s", eventType)
			}
		case msg.Type == "event" && msg.ID == 1 && msg.Event != nil && msg.Event.Type == eventType:
			handle(*msg.Event)
		}
	}
}

func (c *Client) wsLogin(conn *wsConn) error {
	var msg struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	read := func() error {
		raw, err := conn.readMessage()
		if err != nil {
			return fmt.Errorf("login: %w", err)
		}
		return json.Unmarshal(raw, &msg)
	}
	if err := read(); err != nil {
		return err
	}
	if msg.Type != "auth_required" {
		return fmt.Errorf("login: expected auth_required, got %q", msg.Type)
	}
	if err := conn.writeJSON(map[string]any{"type": "auth", "access_token": c.token}); err != nil {
		return err
	}
	if err := read(); err != nil {
		return err
	}
	switch msg.Type {
	case "auth_ok":
		return nil
	case "auth_invalid":
		return errAuthRejected
	}
	return fmt.Errorf("login: unexpected %q", msg.Type)
}

// ── Minimal RFC 6455 client ──

type wsConn struct {
	rw  io.ReadWriteCloser
	r   *bufio.Reader
	wmu sync.Mutex
}

// dialWebsocket opens <baseURL>/api/websocket. net/http does the dial, TLS
// and the upgrade handshake; a 101 response's Body is the raw connection.
func (c *Client) dialWebsocket(ctx context.Context) (*wsConn, error) {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.baseURL, "/")+"/api/websocket", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)

	// HTTP/1.1 only (an upgrade can't ride HTTP/2), and no client timeout,
	// which would cut the long-lived connection.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := (&http.Client{Transport: transport}).Do(req.WithContext(dialCtx))
	if err != nil {
		return nil, fmt.Errorf("websocket dial: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, fmt.Errorf("websocket upgrade refused: HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		resp.Body.Close()
		return nil, errors.New("websocket upgrade: bad Sec-WebSocket-Accept")
	}
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		resp.Body.Close()
		return nil, errors.New("websocket upgrade: connection isn't writable")
	}
	return &wsConn{rw: rw, r: bufio.NewReader(rw)}, nil
}

func (w *wsConn) Close() error { return w.rw.Close() }

func (w *wsConn) writeJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.writeFrame(0x1, payload)
}

// writeFrame sends one final, masked frame (clients must mask).
func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	header := make([]byte, 0, 14)
	header = append(header, 0x80|opcode)
	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header = append(header, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if _, err := w.rw.Write(append(header, masked...)); err != nil {
		return err
	}
	return nil
}

// readMessage returns the next complete text or binary message, answering
// pings and joining fragments along the way.
func (w *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		fin, opcode, payload, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x8: // close
			_ = w.writeFrame(0x8, nil)
			return nil, io.EOF
		case 0x9: // ping
			if err := w.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
			continue
		case 0xA: // pong
			continue
		case 0x0, 0x1, 0x2:
			if len(msg)+len(payload) > wsMaxMessage {
				return nil, errors.New("message too large")
			}
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("unknown opcode %d", opcode)
		}
	}
}

func (w *wsConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(w.r, head[:]); err != nil {
		return
	}
	fin = head[0]&0x80 != 0
	opcode = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	n := uint64(head[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(w.r, ext[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(w.r, ext[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > wsMaxMessage {
		err = errors.New("frame too large")
		return
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(w.r, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(w.r, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return
}
