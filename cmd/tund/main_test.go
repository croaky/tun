package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/croaky/is"

	"github.com/croaky/tun"
)

// testToken has minToken characters, the shortest token tund accepts.
const testToken = "test-token-0123456789abcdef01234"

func TestCheckToken(t *testing.T) {
	for _, tt := range []struct {
		name  string
		token string
		ok    bool
	}{
		{"empty", "", false},
		{"one short", testToken[1:], false},
		{"minimum", testToken, true},
		{"hex 32 bytes", strings.Repeat("ab", 32), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			err := checkToken(tt.token)
			is.Eq(err == nil, tt.ok)
		})
	}
}

// TestHandleTunnelAuthUnauthorized checks that tund rejects each wrong
// Authorization header with 401 and logs the failure. The log line
// must not hold the value that the client sent.
func TestHandleTunnelAuthUnauthorized(t *testing.T) {
	for name, auth := range map[string]string{
		"no header":      "",
		"wrong token":    "Bearer " + strings.Repeat("x", len(testToken)),
		"token prefix":   "Bearer " + testToken[:len(testToken)-1],
		"token plus one": "Bearer " + testToken + "x",
		"not bearer":     "Basic " + testToken,
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			r := httptest.NewRequest(http.MethodGet, "/tunnel", nil)
			if auth != "" {
				r.Header.Set("Authorization", auth)
			}
			rw := httptest.NewRecorder()
			newServer(testToken).handleTunnel(rw, r)

			is.Eq(rw.Code, http.StatusUnauthorized)
			is.True(strings.Contains(logs.String(), "401 GET /tunnel unauthorized"))
			is.True(!strings.Contains(logs.String(), testToken[:8]))
			is.True(!strings.Contains(logs.String(), "xxxxxxxx"))
		})
	}
}

// TestHandleTunnelAuthorized checks that the correct token connects,
// also with space around it, as the client trims TUN_TOKEN.
func TestHandleTunnelAuthorized(t *testing.T) {
	for name, auth := range map[string]string{
		"exact":  "Bearer " + testToken,
		"padded": "Bearer  " + testToken + " ",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			s := newServer(testToken)
			h := http.Header{}
			h.Set("Authorization", auth)
			conn, _, err := websocket.DefaultDialer.Dial(startTunnelServer(t, s), h)
			is.NoErr(err)
			t.Cleanup(func() { _ = conn.Close() })
			waitConn(t, s, nil, time.Second)
		})
	}
}

func TestNewID(t *testing.T) {
	is := is.New(t)

	id := newID()

	// Should be 32 hex chars (16 bytes)
	is.Eq(len(id), 32)

	// Should be valid hex
	for _, c := range id {
		is.True(strings.ContainsRune("0123456789abcdef", c))
	}

	// Should be unique
	id2 := newID()
	is.NotEq(id, id2)
}

func TestHandleRequest_NoTunnel(t *testing.T) {
	is := is.New(t)

	s := newServer(testToken) // conn is nil - no tunnel connected

	r := httptest.NewRequest(http.MethodPost, "/slack/events", strings.NewReader(`{}`))
	rw := httptest.NewRecorder()

	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusServiceUnavailable)
	is.True(strings.Contains(rw.Body.String(), "no tunnel connected"))
}

// startTunnelServer serves s.handleTunnel with small TCP send buffers,
// so that a large write blocks when the peer does not read.
func startTunnelServer(t *testing.T, s *server) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(s.handleTunnel))
	ts.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

// dialPeer connects a tunnel peer with a small TCP read buffer. The
// peer does not read unless the test reads.
func dialPeer(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				_ = c.(*net.TCPConn).SetReadBuffer(4096)
			}
			return c, err
		},
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testToken)
	conn, _, err := d.Dial(url, h)
	is.New(t).NoErr(err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// waitConn waits until the active tunnel is not old.
func waitConn(t *testing.T, s *server, old *tunnel, within time.Duration) *tunnel {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		c := s.conn
		s.mu.RUnlock()
		if c != nil && c != old {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no new tunnel within %s", within)
	return nil
}

func post(s *server, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)
	return rw
}

func TestHandleRequestBodyTooLarge(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	rw := post(s, make([]byte, tun.MaxBody+1))

	is.Eq(rw.Code, http.StatusRequestEntityTooLarge)
	_ = peer.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, _, err := peer.ReadMessage()
	is.HasErr(err) // the peer got no message
}

// TestHandleRequestBodyTooLargeNoLength checks the 413 for a body
// with no Content-Length, which tund knows only as it reads.
func TestHandleRequestBodyTooLargeNoLength(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	r := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(make([]byte, tun.MaxBody+1)))
	r.ContentLength = -1
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusRequestEntityTooLarge)
	_ = peer.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, _, err := peer.ReadMessage()
	is.HasErr(err) // the peer got no message
}

func TestHandleRequestStalledPeer(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 2 * time.Second

	s := newServer(testToken)
	url := startTunnelServer(t, s)
	dialPeer(t, url) // never reads
	old := waitConn(t, s, nil, time.Second)

	big := make(chan int, 1)
	go func() { big <- post(s, make([]byte, tun.MaxBody)).Code }()

	// Wait until the big request holds the write lock. Its write then
	// blocks, because the peer does not read.
	for deadline := time.Now().Add(5 * time.Second); len(old.writeLock) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("big request did not start its write")
		}
	}

	small := make(chan int, 1)
	go func() { small <- post(s, []byte("{}")).Code }()

	// Wait until both requests use the old tunnel.
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.RLock()
		n := len(s.pending)
		s.mu.RUnlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d pending requests, want 2", n)
		}
	}

	// A new tunnel with the token replaces the stalled one at once.
	dialPeer(t, url)
	waitConn(t, s, old, 500*time.Millisecond)

	for name, ch := range map[string]chan int{"big": big, "small": small} {
		select {
		case code := <-ch:
			is.True(code == http.StatusBadGateway ||
				code == http.StatusServiceUnavailable ||
				code == http.StatusGatewayTimeout)
		case <-time.After(3 * time.Second):
			t.Fatalf("%s request did not return", name)
		}
	}
}

func TestHandleRequestWriteDeadline(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 200 * time.Millisecond

	s := newServer(testToken)
	dialPeer(t, startTunnelServer(t, s)) // never reads
	waitConn(t, s, nil, time.Second)

	done := make(chan int, 1)
	go func() { done <- post(s, make([]byte, tun.MaxBody)).Code }()

	select {
	case code := <-done:
		is.Eq(code, http.StatusBadGateway)
	case <-time.After(2 * time.Second):
		t.Fatal("request did not return within the write deadline")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	is.True(s.conn == nil) // the server dropped the stalled tunnel
}

// echoPeer connects a tunnel peer that answers each request with 200
// and a short body, as the tun client does for a Slack event.
func echoPeer(b *testing.B, url string) {
	b.Helper()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testToken)
	conn, _, err := websocket.DefaultDialer.Dial(url, h)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	go func() {
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				return
			}
			out, _ := json.Marshal(tun.Response{
				ID:      req.ID,
				Status:  http.StatusOK,
				Headers: map[string][]string{"Content-Type": {"text/plain"}},
				Body:    []byte("ok"),
			}, tun.WireOptions)
			if err := conn.WriteMessage(websocket.TextMessage, out); err != nil {
				return
			}
		}
	}()
}

func quietLog(b *testing.B) {
	b.Helper()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
}

// BenchmarkHandleRequest sends a POST through tund and a tunnel peer.
// The sizes are a Slack event, a large form, and tun.MaxBody.
func BenchmarkHandleRequest(b *testing.B) {
	quietLog(b)
	for _, size := range []int{1 << 10, 64 << 10, tun.MaxBody} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			s := newServer(testToken)
			ts := httptest.NewServer(http.HandlerFunc(s.handleTunnel))
			b.Cleanup(ts.Close)
			echoPeer(b, "ws"+strings.TrimPrefix(ts.URL, "http"))
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				s.mu.RLock()
				c := s.conn
				s.mu.RUnlock()
				if c != nil {
					break
				}
				if time.Now().After(deadline) {
					b.Fatal("no tunnel")
				}
			}

			body := bytes.Repeat([]byte(`{"type":"event_callback"}`), size/25+1)[:size]
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				r := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Slack-Signature", "v0=a2114d57b48eac39b9ad189dd8316235a7b4a8d21a10bd27519666489c69b503")
				r.Header.Set("X-Slack-Request-Timestamp", "1531420618")
				rw := httptest.NewRecorder()
				s.handleRequest(rw, r)
				if rw.Code != http.StatusOK {
					b.Fatalf("status %d", rw.Code)
				}
			}
		})
	}
}

// BenchmarkHandleRequestTooLarge measures the 413 path for a body
// above tun.MaxBody.
func BenchmarkHandleRequestTooLarge(b *testing.B) {
	quietLog(b)
	s := newServer(testToken)
	s.conn = &tunnel{} // the 413 returns before a write
	body := make([]byte, tun.MaxBody+1)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if rw := post(s, body); rw.Code != http.StatusRequestEntityTooLarge {
			b.Fatalf("status %d", rw.Code)
		}
	}
}

// TestHandleRequestInvalidUTF8 sends a header value that is not UTF-8
// (obs-text) in each direction. Each side changes the bad byte to
// U+FFFD, as encoding/json v1 did, and the request does not fail. The
// peer sends a null body, as a v1 client does for an empty body.
func TestHandleRequestInvalidUTF8(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	got := make(chan []string, 1)
	go func() {
		_, msg, err := peer.ReadMessage()
		if err != nil {
			return
		}
		var req tun.Request
		if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
			return
		}
		got <- req.Headers["X-Obs"]
		out := `{"id":"` + req.ID + `","status":200,"headers":{"X-Obs":["c` + "\xff" + `d"]},"body":null}`
		_ = peer.WriteMessage(websocket.TextMessage, []byte(out))
	}()

	r := httptest.NewRequest(http.MethodPost, "/slack/events", nil)
	r.Header.Set("X-Obs", "a\xffb")
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusOK)
	is.Eq(rw.Header().Get("X-Obs"), "c\uFFFDd")
	is.Eq(rw.Body.Len(), 0)
	select {
	case h := <-got:
		is.Eq(h, []string{"a\uFFFDb"})
	default:
		t.Fatal("the peer got no request")
	}
}

func TestHandleTunnelReadLimit(t *testing.T) {
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	_ = peer.WriteMessage(websocket.TextMessage, make([]byte, tun.MaxMessage+1))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		c := s.conn
		s.mu.RUnlock()
		if c == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the server kept the tunnel open")
}

type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Error("body was read for a rejected request")
	return 0, io.EOF
}

// TestHandleRequestMaxInFlight checks that tund caps in-flight public
// requests and returns 503 before reading the body of excess requests.
func TestHandleRequestMaxInFlight(t *testing.T) {
	is := is.New(t)
	defer func(n int) { maxInFlight = n }(maxInFlight)
	maxInFlight = 2

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	reqs := make(chan tun.Request, maxInFlight)
	go func() {
		for range maxInFlight {
			_, msg, err := peer.ReadMessage()
			if err != nil {
				return
			}
			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				return
			}
			reqs <- req
		}
	}()

	results := make(chan int, maxInFlight)
	for range maxInFlight {
		go func() {
			results <- post(s, []byte("{}")).Code
		}()
	}

	got := make([]tun.Request, 0, maxInFlight)
	for range maxInFlight {
		select {
		case req := <-reqs:
			got = append(got, req)
		case <-time.After(2 * time.Second):
			t.Fatal("peer did not receive in-flight requests")
		}
	}

	// Excess request gets 503 without reading its body.
	excess := httptest.NewRequest(http.MethodPost, "/slack/events", failReader{t})
	excess.ContentLength = tun.MaxBody
	rw := httptest.NewRecorder()
	s.handleRequest(rw, excess)
	is.Eq(rw.Code, http.StatusServiceUnavailable)
	is.True(strings.Contains(rw.Body.String(), "too many requests"))

	// Answer the in-flight requests and check slots are freed.
	for _, req := range got {
		out, _ := json.Marshal(tun.Response{ID: req.ID, Status: http.StatusOK, Body: []byte("ok")}, tun.WireOptions)
		is.NoErr(peer.WriteMessage(websocket.TextMessage, out))
	}
	for range maxInFlight {
		select {
		case code := <-results:
			is.Eq(code, http.StatusOK)
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight request did not finish")
		}
	}
}

// TestHandleRequestCanceledWhileQueued checks that a caller that
// disconnects while waiting for the tunnel write lock does not write
// to the tunnel and does not drop the tunnel.
func TestHandleRequestCanceledWhileQueued(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	tn := waitConn(t, s, nil, time.Second)

	// Hold the write lock to force handleRequest to queue.
	tn.writeLock <- struct{}{}

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/slack/events", strings.NewReader("{}")).WithContext(ctx)
	rw := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleRequest(rw, r)
	}()

	// Wait until handleRequest registers in pending and blocks on writeLock.
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		s.mu.RLock()
		n := len(s.pending)
		s.mu.RUnlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not queue")
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled request did not return")
	}

	// Release writeLock and confirm no frame was written and tunnel stays up.
	<-tn.writeLock
	s.mu.RLock()
	is.True(s.conn == tn)
	is.Eq(len(s.pending), 0)
	s.mu.RUnlock()

	_ = peer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, _, err := peer.ReadMessage()
	is.HasErr(err)
}

// TestHandleRequestTimeoutWhileQueued checks that waiting for the
// tunnel write lock counts toward responseTimeout and returns 504
// without dropping the tunnel.
func TestHandleRequestTimeoutWhileQueued(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { responseTimeout = d }(responseTimeout)
	responseTimeout = 150 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	tn := waitConn(t, s, nil, time.Second)

	tn.writeLock <- struct{}{}
	rw := post(s, []byte("{}"))
	<-tn.writeLock

	is.Eq(rw.Code, http.StatusGatewayTimeout)
	s.mu.RLock()
	is.True(s.conn == tn)
	is.Eq(len(s.pending), 0)
	s.mu.RUnlock()

	_ = peer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, _, err := peer.ReadMessage()
	is.HasErr(err)
}

// TestHandleRequestSlowReader checks that a caller that stops reading a
// large response releases the handler and in-flight slot within
// responseWriteWait.
func TestHandleRequestSlowReader(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { responseWriteWait = d }(responseWriteWait)
	responseWriteWait = 200 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	bigBody := bytes.Repeat([]byte("x"), tun.MaxBody)
	go func() {
		_, msg, err := peer.ReadMessage()
		if err != nil {
			return
		}
		var req tun.Request
		if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
			return
		}
		out, _ := json.Marshal(tun.Response{
			ID:     req.ID,
			Status: http.StatusOK,
			Body:   bigBody,
		}, tun.WireOptions)
		_ = peer.WriteMessage(websocket.TextMessage, out)
	}()

	handlerDone := make(chan struct{})
	pub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		s.handleRequest(w, r)
	}))
	pub.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		}
	}
	pub.Start()
	t.Cleanup(pub.Close)

	raw, err := net.Dial("tcp", strings.TrimPrefix(pub.URL, "http://"))
	is.NoErr(err)
	t.Cleanup(func() { _ = raw.Close() })
	_ = raw.(*net.TCPConn).SetReadBuffer(4096)

	_, err = raw.Write([]byte("GET /big HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	is.NoErr(err)

	// Never read from raw; handler must exit within responseWriteWait.
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow reader pinned handleRequest past responseWriteWait")
	}
	is.Eq(len(s.sem), 0)
}

// TestHandleTunnelReadDeadlineExtendsOnData checks that incoming frames
// from the client extend tund's read deadline past pongWait, while a
// silent client still times out.
func TestHandleTunnelReadDeadlineExtendsOnData(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { pongWait = d }(pongWait)
	pongWait = 200 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	// Send frames every 75ms for 375ms (> pongWait) without pongs.
	for i := range 5 {
		out, _ := json.Marshal(tun.Response{ID: strconv.Itoa(i), Status: http.StatusOK}, tun.WireOptions)
		is.NoErr(peer.WriteMessage(websocket.TextMessage, out))
		time.Sleep(75 * time.Millisecond)
	}
	s.mu.RLock()
	stillUp := s.conn != nil
	s.mu.RUnlock()
	is.True(stillUp)

	// Go silent and confirm tund drops the connection after pongWait.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		c := s.conn
		s.mu.RUnlock()
		if c == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("tund kept silent tunnel open past pongWait")
}

// TestHandleRequestTightDeadlineDoesNotDropTunnel checks that a request
// with less than writeWait left on its deadline gets 504 before any
// byte is written to the tunnel, leaving the tunnel up for other callers.
func TestHandleRequestTightDeadlineDoesNotDropTunnel(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 200 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	tn := waitConn(t, s, nil, time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(make([]byte, tun.MaxBody))).WithContext(ctx)
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusGatewayTimeout)
	s.mu.RLock()
	is.True(s.conn == tn)
	is.Eq(len(s.pending), 0)
	s.mu.RUnlock()

	// The peer got no partial frame, and a normal request still works.
	go func() {
		_, msg, err := peer.ReadMessage()
		if err != nil {
			return
		}
		var req tun.Request
		if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
			return
		}
		out, _ := json.Marshal(tun.Response{
			ID:     req.ID,
			Status: http.StatusOK,
			Body:   []byte("ok"),
		}, tun.WireOptions)
		_ = peer.WriteMessage(websocket.TextMessage, out)
	}()

	okRW := post(s, []byte(`{"ok":true}`))
	is.Eq(okRW.Code, http.StatusOK)
	is.Eq(okRW.Body.String(), "ok")
}

type slowReader struct {
	delay time.Duration
	r     io.Reader
	done  bool
}

func (sr *slowReader) Read(p []byte) (int, error) {
	if !sr.done {
		time.Sleep(sr.delay)
		sr.done = true
	}
	return sr.r.Read(p)
}

// TestHandleRequestSlowBodyGetsFullResponseTimeout checks that time
// spent reading a slow request body does not reduce the tunnel write
// and response deadline.
func TestHandleRequestSlowBodyGetsFullResponseTimeout(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	defer func(d time.Duration) { responseTimeout = d }(responseTimeout)
	writeWait = 100 * time.Millisecond
	responseTimeout = 300 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	tn := waitConn(t, s, nil, time.Second)

	go func() {
		_, msg, err := peer.ReadMessage()
		if err != nil {
			return
		}
		var req tun.Request
		if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
			return
		}
		out, _ := json.Marshal(tun.Response{
			ID:     req.ID,
			Status: http.StatusOK,
			Body:   []byte("ok"),
		}, tun.WireOptions)
		_ = peer.WriteMessage(websocket.TextMessage, out)
	}()

	sr := &slowReader{delay: 250 * time.Millisecond, r: strings.NewReader(`{"slow":true}`)}
	r := httptest.NewRequest(http.MethodPost, "/slack/events", sr)
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusOK)
	is.Eq(rw.Body.String(), "ok")
	s.mu.RLock()
	is.True(s.conn == tn)
	s.mu.RUnlock()
}

// TestHandleRequestStalledBodiesDoNotLockOut checks that maxInFlight
// stalled or trickling uploads do not occupy forwarding slots, so
// concurrent complete requests succeed instead of getting 503.
func TestHandleRequestStalledBodiesDoNotLockOut(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { bodyReadTimeout = d }(bodyReadTimeout)
	bodyReadTimeout = 300 * time.Millisecond

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	go func() {
		for {
			_, msg, err := peer.ReadMessage()
			if err != nil {
				return
			}
			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				return
			}
			out, _ := json.Marshal(tun.Response{
				ID:     req.ID,
				Status: http.StatusOK,
				Body:   []byte("ok"),
			}, tun.WireOptions)
			if err := peer.WriteMessage(websocket.TextMessage, out); err != nil {
				return
			}
		}
	}()

	pub := httptest.NewServer(http.HandlerFunc(s.handleRequest))
	t.Cleanup(pub.Close)
	addr := strings.TrimPrefix(pub.URL, "http://")

	// Open maxInFlight connections that send headers and then stall or
	// trickle a single byte.
	stalled := make([]net.Conn, 0, maxInFlight)
	for i := range maxInFlight {
		c, err := net.Dial("tcp", addr)
		is.NoErr(err)
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Write([]byte("POST /slow HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n"))
		is.NoErr(err)
		if i%2 == 0 {
			_, err = c.Write([]byte("x"))
			is.NoErr(err)
		}
		stalled = append(stalled, c)
	}

	// Give the stalled handlers time to enter tun.ReadBody.
	time.Sleep(50 * time.Millisecond)

	// Concurrent complete requests must all succeed while the stalled
	// uploads are open.
	var wg sync.WaitGroup
	codes := make(chan int, 4)
	for range 4 {
		wg.Go(func() {
			resp, err := http.Post(pub.URL+"/slack/events", "application/json", strings.NewReader(`{"ok":true}`))
			if err != nil {
				codes <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		})
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		is.Eq(code, http.StatusOK)
	}

	// Stalled uploads time out with 408 within bodyReadTimeout.
	for _, c := range stalled {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		is.NoErr(err)
		_ = resp.Body.Close()
		_ = c.Close()
		is.Eq(resp.StatusCode, http.StatusRequestTimeout)
	}
	pub.Close()

	is.Eq(len(s.sem), 0)
	s.bodyBudget.mu.Lock()
	used := s.bodyBudget.used
	s.bodyBudget.mu.Unlock()
	is.Eq(used, int64(0))
}

// TestHandleRequestBodyBudgetCap checks that total buffered request
// body bytes stay bounded even when forwarding slots are still free.
func TestHandleRequestBodyBudgetCap(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	s.bodyBudget.max = 1024
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	// Hold 1024 bytes in an in-flight request while leaving s.sem open.
	got := make(chan tun.Request, 1)
	go func() {
		_, msg, err := peer.ReadMessage()
		if err != nil {
			return
		}
		var req tun.Request
		if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
			return
		}
		got <- req
	}()

	first := make(chan int, 1)
	go func() {
		first <- post(s, bytes.Repeat([]byte("a"), 1024)).Code
	}()

	var req tun.Request
	select {
	case req = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("peer did not receive first request")
	}

	// A second request that exceeds the remaining byte budget gets 503.
	rw := post(s, []byte("b"))
	is.Eq(rw.Code, http.StatusServiceUnavailable)
	is.True(strings.Contains(rw.Body.String(), "too many requests"))

	// Finish the first request and verify the budget returns to zero.
	out, _ := json.Marshal(tun.Response{ID: req.ID, Status: http.StatusOK, Body: []byte("ok")}, tun.WireOptions)
	is.NoErr(peer.WriteMessage(websocket.TextMessage, out))
	is.Eq(<-first, http.StatusOK)

	s.bodyBudget.mu.Lock()
	used := s.bodyBudget.used
	s.bodyBudget.mu.Unlock()
	is.Eq(used, int64(0))
}

// TestHandleRequestSlowProgressingPeerKeepsTunnel checks that a large
// request written to a peer that reads slower than frame-size/writeWait
// completes without dropping the shared tunnel.
func TestHandleRequestSlowProgressingPeerKeepsTunnel(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	defer func(d time.Duration) { responseTimeout = d }(responseTimeout)
	writeWait = 100 * time.Millisecond
	responseTimeout = 3 * time.Second

	s := newServer(testToken)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testToken)
	peer, _, err := websocket.DefaultDialer.Dial(startTunnelServer(t, s), h)
	is.NoErr(err)
	t.Cleanup(func() { _ = peer.Close() })
	tn := waitConn(t, s, nil, time.Second)

	go func() {
		_, r, err := peer.NextReader()
		if err != nil {
			return
		}
		var raw bytes.Buffer
		buf := make([]byte, 32<<10)
		var sinceSleep int
		for {
			n, err := r.Read(buf)
			if n > 0 {
				raw.Write(buf[:n])
				sinceSleep += n
				if sinceSleep >= 64<<10 {
					time.Sleep(15 * time.Millisecond)
					sinceSleep = 0
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return
			}
		}
		var req tun.Request
		if err := json.Unmarshal(raw.Bytes(), &req, tun.WireOptions); err != nil {
			return
		}
		out, _ := json.Marshal(tun.Response{
			ID:     req.ID,
			Status: http.StatusOK,
			Body:   []byte("ok"),
		}, tun.WireOptions)
		_ = peer.WriteMessage(websocket.TextMessage, out)
	}()

	rw := post(s, bytes.Repeat([]byte("a"), tun.MaxBody))
	is.Eq(rw.Code, http.StatusOK)
	is.Eq(rw.Body.String(), "ok")

	s.mu.RLock()
	is.True(s.conn == tn)
	s.mu.RUnlock()
}

// pacedListener accepts connections that wait before each write, as a
// slow link does. Socket buffers differ between systems, so the delay
// does not depend on them.
type pacedListener struct{ net.Listener }

func (l pacedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return pacedConn{c}, err
}

type pacedConn struct{ net.Conn }

func (c pacedConn) Write(p []byte) (int, error) {
	time.Sleep(2 * time.Millisecond)
	return c.Conn.Write(p)
}

// TestHandleRequestDeadlineMidFrameKeepsTunnel checks that a request
// whose deadline ends during its frame gets 504 and does not drop the
// tunnel.
func TestHandleRequestDeadlineMidFrameKeepsTunnel(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	defer func(d time.Duration) { responseTimeout = d }(responseTimeout)
	writeWait = 200 * time.Millisecond
	responseTimeout = 500 * time.Millisecond

	s := newServer(testToken)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(s.handleTunnel))
	ts.Listener = pacedListener{ts.Listener}
	ts.Start()
	t.Cleanup(ts.Close)
	peer := dialPeer(t, "ws"+strings.TrimPrefix(ts.URL, "http"))
	tn := waitConn(t, s, nil, time.Second)

	frames := make(chan error, 2)
	go func() {
		for range 2 {
			var req tun.Request
			_, raw, err := peer.ReadMessage()
			if err == nil {
				err = json.Unmarshal(raw, &req, tun.WireOptions)
			}
			frames <- err
			if err != nil {
				return
			}
			out, _ := json.Marshal(tun.Response{ID: req.ID, Status: http.StatusOK}, tun.WireOptions)
			_ = peer.WriteMessage(websocket.TextMessage, out)
		}
	}()

	// The frame is more than 300 chunks, so it takes longer than
	// responseTimeout.
	is.Eq(post(s, make([]byte, tun.MaxBody)).Code, http.StatusGatewayTimeout)
	is.NoErr(<-frames)
	s.mu.RLock()
	is.True(s.conn == tn)
	s.mu.RUnlock()

	is.Eq(post(s, []byte(`{"ok":true}`)).Code, http.StatusOK)
	is.NoErr(<-frames)
}

// TestHandleRequestBodylessPastBodyReadTimeoutKeepAlive checks that a
// bodyless request taking longer than bodyReadTimeout gets its real
// response and does not poison the keep-alive connection for later
// requests.
func TestHandleRequestBodylessPastBodyReadTimeoutKeepAlive(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { bodyReadTimeout = d }(bodyReadTimeout)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	defer func(d time.Duration) { responseTimeout = d }(responseTimeout)
	bodyReadTimeout = 100 * time.Millisecond
	writeWait = 500 * time.Millisecond
	responseTimeout = 2 * time.Second

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	go func() {
		for range 2 {
			_, msg, err := peer.ReadMessage()
			if err != nil {
				return
			}
			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				return
			}
			body := []byte("next-ok")
			if req.Path == "/slow" {
				time.Sleep(250 * time.Millisecond)
				body = []byte("slow-ok")
			}
			out, _ := json.Marshal(tun.Response{
				ID:     req.ID,
				Status: http.StatusOK,
				Body:   body,
			}, tun.WireOptions)
			if err := peer.WriteMessage(websocket.TextMessage, out); err != nil {
				return
			}
		}
	}()

	pub := httptest.NewServer(http.HandlerFunc(s.handleRequest))
	t.Cleanup(pub.Close)

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 1,
			MaxConnsPerHost:     1,
		},
	}

	resp1, err := client.Get(pub.URL + "/slow")
	is.NoErr(err)
	b1, err := io.ReadAll(resp1.Body)
	is.NoErr(err)
	_ = resp1.Body.Close()
	is.Eq(resp1.StatusCode, http.StatusOK)
	is.Eq(string(b1), "slow-ok")

	resp2, err := client.Post(pub.URL+"/next", "text/plain", strings.NewReader("hi"))
	is.NoErr(err)
	b2, err := io.ReadAll(resp2.Body)
	is.NoErr(err)
	_ = resp2.Body.Close()
	is.Eq(resp2.StatusCode, http.StatusOK)
	is.Eq(string(b2), "next-ok")
}

// TestHandleRequestCanceledWritesNon2xx checks that a canceled request
// context writes an explicit error status instead of an implicit 200.
func TestHandleRequestCanceledWritesNon2xx(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	// Peer reads the request but never responds.
	got := make(chan struct{}, 1)
	go func() {
		_, _, err := peer.ReadMessage()
		if err == nil {
			got <- struct{}{}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/cancel", nil).WithContext(ctx)
	rw := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleRequest(rw, r)
	}()

	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("peer did not receive request")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled request did not return")
	}
	is.Eq(rw.Code, http.StatusServiceUnavailable)
}

// sizeReader records the size of the first read buffer, then fails as a
// caller that sends no body does.
type sizeReader struct{ size int }

func (r *sizeReader) Read(p []byte) (int, error) {
	r.size = len(p)
	return 0, os.ErrDeadlineExceeded
}

// TestHandleRequestContentLengthDoesNotReserveMemory checks that tund
// does not size the body buffer from Content-Length, which the caller
// sets and the byte budget does not count.
func TestHandleRequestContentLengthDoesNotReserveMemory(t *testing.T) {
	is := is.New(t)
	s := newServer(testToken)
	dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	body := &sizeReader{}
	r := httptest.NewRequest(http.MethodPost, "/slack/events", body)
	r.ContentLength = 64 << 10
	rw := httptest.NewRecorder()
	s.handleRequest(rw, r)

	is.Eq(rw.Code, http.StatusRequestTimeout)
	is.True(body.size <= 4<<10)
}

// TestHandleRequestStalledReadersFreeSlots checks that callers that
// never read large responses do not hold forwarding slots or request
// body bytes, and that the response bytes they hold have a limit.
func TestHandleRequestStalledReadersFreeSlots(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { responseWriteWait = d }(responseWriteWait)
	defer func(n int) { maxInFlight = n }(maxInFlight)
	responseWriteWait = time.Second
	maxInFlight = 2

	s := newServer(testToken)
	peer := dialPeer(t, startTunnelServer(t, s))
	waitConn(t, s, nil, time.Second)

	bigBody := bytes.Repeat([]byte("x"), tun.MaxBody)
	go func() {
		for {
			_, msg, err := peer.ReadMessage()
			if err != nil {
				return
			}
			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				return
			}
			resp := tun.Response{ID: req.ID, Status: http.StatusOK}
			if req.Path == "/big" {
				resp.Body = bigBody
			}
			out, _ := json.Marshal(resp, tun.WireOptions)
			_ = peer.WriteMessage(websocket.TextMessage, out)
		}
	}()

	var handlers sync.WaitGroup
	pub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			defer handlers.Done()
		}
		s.handleRequest(w, r)
	}))
	pub.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		}
	}
	pub.Start()
	t.Cleanup(pub.Close)

	held := func(b *byteBudget) int64 {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.used
	}

	// Each caller sends a body and never reads the response.
	for range 2 * maxInFlight {
		raw, err := net.Dial("tcp", strings.TrimPrefix(pub.URL, "http://"))
		is.NoErr(err)
		t.Cleanup(func() { _ = raw.Close() })
		_ = raw.(*net.TCPConn).SetReadBuffer(4096)
		handlers.Add(1)
		_, err = raw.Write([]byte("POST /big HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1\r\n\r\nx"))
		is.NoErr(err)

		// Wait until tund is done with the tunnel for this caller.
		deadline := time.Now().Add(2 * time.Second)
		for len(s.sem) != 0 || held(&s.bodyBudget) != 0 {
			if time.Now().After(deadline) {
				t.Fatal("stalled reader holds a slot or request body bytes")
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		is.True(held(&s.largeBudget) <= s.largeBudget.max)
	}
	is.True(held(&s.largeBudget) > 0)

	res, err := http.Get(pub.URL + "/small")
	is.NoErr(err)
	is.NoErr(res.Body.Close())
	is.Eq(res.StatusCode, http.StatusOK)

	handlers.Wait()
	is.Eq(held(&s.largeBudget), int64(0))
	is.Eq(held(&s.smallBudget), int64(0))
}
