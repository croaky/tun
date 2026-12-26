package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/croaky/is"

	"github.com/croaky/tun"
)

func TestForwardResponseTooLarge(t *testing.T) {
	is := is.New(t)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, tun.MaxBody+1))
	}))
	t.Cleanup(local.Close)
	rules, err := parseRules([]string{"GET", "/big"})
	is.NoErr(err)
	c := &client{local: local.URL, rules: rules, http: newHTTPClient()}

	resp := c.forward(tun.Request{ID: "1", Method: "GET", Path: "/big"})

	is.Eq(resp.Status, http.StatusBadGateway)
	is.True(len(resp.Body) < tun.MaxBody)
}

// TestConnectReadLimit checks that the client closes the tunnel when the
// server sends a message above tun.MaxMessage.
func TestConnectReadLimit(t *testing.T) {
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, make([]byte, tun.MaxMessage+1))
		time.Sleep(3 * time.Second) // keep the connection open
	}))
	t.Cleanup(srv.Close)

	done := make(chan error, 1)
	go func() {
		url := "ws" + strings.TrimPrefix(srv.URL, "http")
		done <- connect(url, "http://127.0.0.1:1", "secret", nil, nil, make(chan os.Signal))
	}()

	select {
	case err := <-done:
		is.New(t).HasErr(err)
	case <-time.After(2 * time.Second):
		t.Fatal("client kept the tunnel open")
	}
}

func TestParseRules(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
		wantLen int
	}{
		{"valid single", []string{"POST", "/slack/events"}, false, 1},
		{"valid multiple", []string{"POST", "/slack/events", "GET", "/health"}, false, 2},
		{"lowercase normalized", []string{"post", "/slack/events"}, false, 1},
		{"empty", []string{}, true, 0},
		{"nil", nil, true, 0},
		{"odd count", []string{"POST"}, true, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)

			rules, err := parseRules(tt.args)
			if tt.wantErr {
				is.HasErr(err)
				return
			}
			is.NoErr(err)
			is.Eq(len(rules), tt.wantLen)
		})
	}
}

func TestAllowed(t *testing.T) {
	rules, err := parseRules([]string{"POST", "/slack/events", "GET", "/health"})
	is.New(t).NoErr(err)

	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{"POST", "/slack/events", true},
		{"GET", "/health", true},
		{"GET", "/slack/events", false},
		{"POST", "/health", false},
		{"POST", "/other", false},
		{"DELETE", "/slack/events", false},
		{"POST", "/slack/events/", false},
		{"POST", "/Slack/Events", false},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			is := is.New(t)

			is.Eq(allowed(rules, tt.method, tt.path), tt.want)
		})
	}
}

func quietLog(b *testing.B) {
	b.Helper()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
}

var benchSizes = []int{1 << 10, 64 << 10, tun.MaxBody}

// BenchmarkForward sends a Slack event to a local service through
// forward. The sizes are for the response body, up to tun.MaxBody.
func BenchmarkForward(b *testing.B) {
	quietLog(b)
	for _, size := range benchSizes {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			out := bytes.Repeat([]byte("x"), size)
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write(out)
			}))
			b.Cleanup(local.Close)
			rules, err := parseRules([]string{"POST", "/slack/events", "GET", "/health"})
			if err != nil {
				b.Fatal(err)
			}
			headers, err := parseHeaders([]string{"X-Slack-Request-Timestamp"})
			if err != nil {
				b.Fatal(err)
			}
			c := &client{local: local.URL, rules: rules, headers: headers, http: newHTTPClient()}
			req := tun.Request{
				ID:     "0123456789abcdef0123456789abcdef",
				Method: "POST",
				Path:   "/slack/events",
				Headers: map[string][]string{
					"Content-Type":              {"application/json"},
					"X-Slack-Request-Timestamp": {"1531420618"},
				},
				Body: []byte(`{"type":"event_callback","event":{"type":"message"}}`),
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if resp := c.forward(req); resp.Status != http.StatusOK {
					b.Fatalf("status %d", resp.Status)
				}
			}
		})
	}
}

// BenchmarkForwardBlocked measures a request that TUN_ALLOW blocks.
func BenchmarkForwardBlocked(b *testing.B) {
	quietLog(b)
	rules, err := parseRules([]string{"POST", "/slack/events", "GET", "/health"})
	if err != nil {
		b.Fatal(err)
	}
	c := &client{local: "http://127.0.0.1:1", rules: rules}
	req := tun.Request{ID: "1", Method: "GET", Path: "/admin"}
	b.ReportAllocs()
	for b.Loop() {
		if resp := c.forward(req); resp.Status != http.StatusForbidden {
			b.Fatalf("status %d", resp.Status)
		}
	}
}

// BenchmarkSend writes a response to a tunnel peer that discards it.
func BenchmarkSend(b *testing.B) {
	quietLog(b)
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadLimit(tun.MaxMessage)
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}))
	b.Cleanup(srv.Close)
	for _, size := range benchSizes {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = conn.Close() })
			c := &client{conn: conn}
			resp := tun.Response{
				ID:      "0123456789abcdef0123456789abcdef",
				Status:  http.StatusOK,
				Headers: map[string][]string{"Content-Type": {"text/plain"}},
				Body:    bytes.Repeat([]byte("x"), size),
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				c.send(resp)
			}
		})
	}
}

// TestForwardDoesNotFollowRedirects checks that the client sends a 3xx
// from the local service back to the caller. The client must not send a
// request to the redirect target, because TUN_ALLOW did not check it.
func TestForwardDoesNotFollowRedirects(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		_, _ = w.Write([]byte("secret"))
	}))
	t.Cleanup(other.Close)
	otherURL, err := url.Parse(other.URL)
	is.New(t).NoErr(err)

	var location string
	var status int
	var privateHits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private" {
			privateHits.Add(1)
			_, _ = w.Write([]byte("secret"))
			return
		}
		w.Header().Set("Location", location)
		w.WriteHeader(status)
	}))
	t.Cleanup(local.Close)

	rules, err := parseRules([]string{"POST", "/slack/events"})
	is.New(t).NoErr(err)
	c := &client{local: local.URL, rules: rules, http: newHTTPClient()}

	targets := map[string]string{
		"same service": "/private",
		"other port":   other.URL + "/",
		"other host":   "http://localhost:" + otherURL.Port() + "/",
	}
	for _, code := range []int{301, 302, 303, 307, 308} {
		for name, target := range targets {
			t.Run(fmt.Sprintf("%d %s", code, name), func(t *testing.T) {
				is := is.New(t)
				status, location = code, target
				privateHits.Store(0)
				otherHits.Store(0)

				resp := c.forward(tun.Request{
					ID:     "1",
					Method: "POST",
					Path:   "/slack/events",
					Body:   []byte("{}"),
				})

				is.Eq(resp.Status, code)
				is.Eq(http.Header(resp.Headers).Get("Location"), target)
				is.Eq(privateHits.Load(), int32(0))
				is.Eq(otherHits.Load(), int32(0))
			})
		}
	}
}

// TestForwardHeaders checks that only baseHeaders and the TUN_HEADERS
// names reach the local service. No header from the caller can change
// the method or the path that TUN_ALLOW checked.
func TestForwardHeaders(t *testing.T) {
	is := is.New(t)
	got := make(chan http.Header, 1)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
	}))
	t.Cleanup(local.Close)

	rules, err := parseRules([]string{"POST", "/slack/events"})
	is.NoErr(err)
	headers, err := parseHeaders([]string{"x-slack-signature"})
	is.NoErr(err)
	c := &client{local: local.URL, rules: rules, headers: headers, http: newHTTPClient()}

	resp := c.forward(tun.Request{
		ID:     "1",
		Method: "POST",
		Path:   "/slack/events",
		Headers: map[string][]string{
			"Content-Type":           {"application/json"},
			"X-Slack-Signature":      {"v0=abc"},
			"X-Http-Method-Override": {"DELETE"},
			"X-Http-Method":          {"DELETE"},
			"X-Method-Override":      {"DELETE"},
			"X-Original-Url":         {"/admin"},
			"X-Rewrite-Url":          {"/admin"},
			"X-Forwarded-Prefix":     {"/admin"},
			"X-Forwarded-Host":       {"evil.example"},
			"Cookie":                 {"session=1"},
		},
	})

	is.Eq(resp.Status, http.StatusOK)
	h := <-got
	is.Eq(h.Get("Content-Type"), "application/json")
	is.Eq(h.Get("X-Slack-Signature"), "v0=abc")
	for _, name := range []string{
		"X-Http-Method-Override", "X-Http-Method", "X-Method-Override",
		"X-Original-Url", "X-Rewrite-Url", "X-Forwarded-Prefix",
		"X-Forwarded-Host", "Cookie",
	} {
		is.Eq(h.Values(name), []string(nil))
	}
}

// TestParseHeaders checks that TUN_HEADERS adds to baseHeaders in any
// case, and that it cannot name a method or URL override header.
func TestParseHeaders(t *testing.T) {
	is := is.New(t)

	headers, err := parseHeaders(nil)
	is.NoErr(err)
	is.Eq(len(headers), len(baseHeaders))

	headers, err = parseHeaders([]string{"x-slack-signature", "X-Slack-Request-Timestamp"})
	is.NoErr(err)
	is.True(headers["X-Slack-Signature"])
	is.True(headers["X-Slack-Request-Timestamp"])
	is.True(headers["Content-Type"])

	for _, name := range []string{"X-HTTP-Method-Override", "x-original-url", "X-Rewrite-URL"} {
		_, err := parseHeaders([]string{name})
		is.HasErr(err)
	}
}

// TestForwardErrorBodies checks that forward returns fixed error bodies
// instead of Go error text, so callers do not learn TUN_LOCAL or local
// network details.
func TestForwardErrorBodies(t *testing.T) {
	rules, err := parseRules([]string{"GET", "/health"})
	is.New(t).NoErr(err)

	t.Run("local service down", func(t *testing.T) {
		is := is.New(t)
		local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		u, err := url.Parse(local.URL)
		is.NoErr(err)
		local.Close()

		c := &client{local: local.URL, rules: rules, http: newHTTPClient()}
		resp := c.forward(tun.Request{ID: "1", Method: "GET", Path: "/health"})

		body := string(resp.Body)
		is.Eq(resp.Status, http.StatusBadGateway)
		is.Eq(body, "local request failed")
		is.True(!strings.Contains(body, u.Host))
		is.True(!strings.Contains(body, u.Port()))
	})

	t.Run("invalid local request", func(t *testing.T) {
		is := is.New(t)
		c := &client{local: "http://127.0.0.1:9999\x7f", rules: rules, http: newHTTPClient()}
		resp := c.forward(tun.Request{ID: "1", Method: "GET", Path: "/health"})

		body := string(resp.Body)
		is.Eq(resp.Status, http.StatusInternalServerError)
		is.Eq(body, "internal server error")
		is.True(!strings.Contains(body, "127.0.0.1"))
	})

	t.Run("truncated local response", func(t *testing.T) {
		is := is.New(t)
		local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("short"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		t.Cleanup(local.Close)

		c := &client{local: local.URL, rules: rules, http: newHTTPClient()}
		resp := c.forward(tun.Request{ID: "1", Method: "GET", Path: "/health"})

		body := string(resp.Body)
		is.Eq(resp.Status, http.StatusBadGateway)
		is.Eq(body, "failed to read local response")
		is.True(!strings.Contains(body, "EOF"))
	})
}

// TestConnectWriteDeadline checks that connect fails within writeWait
// when the tunnel peer sends requests and never reads responses.
func TestConnectWriteDeadline(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 200 * time.Millisecond

	bigBody := bytes.Repeat([]byte("x"), tun.MaxBody)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bigBody)
	}))
	t.Cleanup(local.Close)

	stopPeer := make(chan struct{})
	t.Cleanup(func() { close(stopPeer) })

	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := range 16 {
			msg, err := json.Marshal(tun.Request{
				ID:     strconv.Itoa(i),
				Method: "GET",
				Path:   "/big",
			}, tun.WireOptions)
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		}
		<-stopPeer // never read responses
	}))
	t.Cleanup(srv.Close)

	rules, err := parseRules([]string{"GET", "/big"})
	is.NoErr(err)

	done := make(chan error, 1)
	go func() {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		done <- connect(wsURL, local.URL, "secret", rules, nil, make(chan os.Signal))
	}()

	select {
	case err := <-done:
		is.HasErr(err)
	case <-time.After(3 * time.Second):
		t.Fatal("connect did not fail within writeWait")
	}
}

// TestConnectInterruptWithStalledPeer checks that an interrupt ends
// connect promptly even when a stalled peer blocks data writes.
func TestConnectInterruptWithStalledPeer(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 200 * time.Millisecond

	bigBody := bytes.Repeat([]byte("x"), tun.MaxBody)
	served := make(chan struct{}, 1)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case served <- struct{}{}:
		default:
		}
		_, _ = w.Write(bigBody)
	}))
	t.Cleanup(local.Close)

	stopPeer := make(chan struct{})
	t.Cleanup(func() { close(stopPeer) })

	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := range 16 {
			msg, err := json.Marshal(tun.Request{
				ID:     strconv.Itoa(i),
				Method: "GET",
				Path:   "/big",
			}, tun.WireOptions)
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		}
		<-stopPeer
	}))
	t.Cleanup(srv.Close)

	rules, err := parseRules([]string{"GET", "/big"})
	is.NoErr(err)

	interrupt := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		done <- connect(wsURL, local.URL, "secret", rules, nil, interrupt)
	}()

	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("local service got no request")
	}

	interrupt <- os.Interrupt

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connect did not exit after interrupt")
	}
}

// TestConnectMaxInFlight checks that the client caps concurrent
// requests to the local service and rejects excess frames with 503.
func TestConnectMaxInFlight(t *testing.T) {
	is := is.New(t)
	defer func(n int) { maxInFlight = n }(maxInFlight)
	maxInFlight = 2

	var active, peak atomic.Int32
	release := make(chan struct{})
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		<-release
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(local.Close)

	const total = 5
	resps := make(chan tun.Response, total)
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := range total {
			msg, err := json.Marshal(tun.Request{
				ID:     strconv.Itoa(i),
				Method: "GET",
				Path:   "/slow",
			}, tun.WireOptions)
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		}
		for range total {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var resp tun.Response
			if err := json.Unmarshal(msg, &resp, tun.WireOptions); err != nil {
				return
			}
			resps <- resp
		}
	}))
	t.Cleanup(srv.Close)

	rules, err := parseRules([]string{"GET", "/slow"})
	is.NoErr(err)

	interrupt := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		done <- connect(wsURL, local.URL, "secret", rules, nil, interrupt)
	}()

	var okCount, busyCount int
	for range total - maxInFlight {
		select {
		case resp := <-resps:
			is.Eq(resp.Status, http.StatusServiceUnavailable)
			is.Eq(string(resp.Body), "too many requests")
			busyCount++
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for 503 responses")
		}
	}

	close(release)

	for range maxInFlight {
		select {
		case resp := <-resps:
			is.Eq(resp.Status, http.StatusOK)
			okCount++
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for 200 responses")
		}
	}

	is.Eq(busyCount, total-maxInFlight)
	is.Eq(okCount, maxInFlight)
	is.True(peak.Load() <= int32(maxInFlight))

	interrupt <- os.Interrupt
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connect did not exit after interrupt")
	}
}

// TestCheckServer checks that tun accepts wss:// for any host, allows
// ws:// only for loopback hosts, and rejects other schemes.
func TestCheckServer(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{"wss remote", "wss://your-service.onrender.com/tunnel", false},
		{"wss localhost", "wss://localhost:8080/tunnel", false},
		{"ws localhost", "ws://localhost:8080/tunnel", false},
		{"ws localhost upper", "ws://LOCALHOST:8080/tunnel", false},
		{"ws ipv4 loopback", "ws://127.0.0.1:8080/tunnel", false},
		{"ws ipv4 loopback range", "ws://127.2.3.4:8080/tunnel", false},
		{"ws ipv6 loopback", "ws://[::1]:8080/tunnel", false},
		{"ws remote host", "ws://your-service.onrender.com/tunnel", true},
		{"ws remote ip", "ws://10.0.0.1:8080/tunnel", true},
		{"ws unspecified", "ws://0.0.0.0:8080/tunnel", true},
		{"ws missing host", "ws:///tunnel", true},
		{"http scheme", "http://localhost:8080/tunnel", true},
		{"https scheme", "https://your-service.onrender.com/tunnel", true},
		{"invalid url", "not a url", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			err := checkServer(tt.raw)
			if tt.wantErr {
				is.HasErr(err)
			} else {
				is.NoErr(err)
			}
		})
	}
}

// TestConnectRejectsRemoteWS checks that connect fails before dialing
// when TUN_SERVER uses ws:// with a non-loopback host.
func TestConnectRejectsRemoteWS(t *testing.T) {
	is := is.New(t)
	err := connect("ws://example.com/tunnel", "http://127.0.0.1:1", "secret", nil, nil, make(chan os.Signal))
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "wss://"))
}

type slowConn struct {
	net.Conn
	delay time.Duration
}

func (s *slowConn) Write(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.Conn.Write(p)
}

// TestSendSlowProgressingUplink checks that send renews the write
// deadline as chunks make progress, so a slow uplink delivers a 1 MiB
// response without closing the tunnel.
func TestSendSlowProgressingUplink(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	writeWait = 150 * time.Millisecond

	got := make(chan tun.Response, 1)
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadLimit(tun.MaxMessage)
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var resp tun.Response
		if err := json.Unmarshal(msg, &resp, tun.WireOptions); err != nil {
			return
		}
		got <- resp
	}))
	t.Cleanup(srv.Close)

	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// Pace each 4 KiB frame so 1.4 MB takes > writeWait while
			// each individual write finishes well within writeWait.
			return &slowConn{Conn: c, delay: 2 * time.Millisecond}, nil
		},
	}
	conn, _, err := d.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	is.NoErr(err)
	t.Cleanup(func() { _ = conn.Close() })

	c := &client{conn: conn, writeWait: writeWait}
	body := bytes.Repeat([]byte("a"), tun.MaxBody)
	start := time.Now()
	c.send(tun.Response{ID: "1", Status: http.StatusOK, Body: body})

	select {
	case resp := <-got:
		is.Eq(resp.ID, "1")
		is.Eq(len(resp.Body), len(body))
		is.True(time.Since(start) > writeWait)
	case <-time.After(5 * time.Second):
		t.Fatal("slow progressing upload did not complete")
	}
}

// TestConnectReadLoopNotBlockedBySlowSends checks that the read loop
// keeps answering pings even when all maxInFlight slots are occupied
// and extra requests trigger 503 rejections.
func TestConnectReadLoopNotBlockedBySlowSends(t *testing.T) {
	is := is.New(t)
	defer func(n int) { maxInFlight = n }(maxInFlight)
	defer func(d time.Duration) { writeWait = d }(writeWait)
	maxInFlight = 2
	writeWait = 2 * time.Second

	bigBody := bytes.Repeat([]byte("x"), tun.MaxBody)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bigBody)
	}))
	t.Cleanup(local.Close)

	ponged := make(chan struct{}, 1)
	stopPeer := make(chan struct{})
	t.Cleanup(func() { close(stopPeer) })

	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetPongHandler(func(string) error {
			select {
			case ponged <- struct{}{}:
			default:
			}
			return nil
		})
		// Drain frames so control frames (Pong) are processed promptly.
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		// Fill maxInFlight and send extra requests to trigger 503 rejections.
		for i := range maxInFlight + 2 {
			msg, _ := json.Marshal(tun.Request{ID: strconv.Itoa(i), Method: "GET", Path: "/big"}, tun.WireOptions)
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		}
		_ = conn.WriteControl(websocket.PingMessage, []byte("hi"), time.Now().Add(time.Second))
		<-stopPeer
	}))
	t.Cleanup(srv.Close)

	rules, err := parseRules([]string{"GET", "/big"})
	is.NoErr(err)

	interrupt := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- connect("ws"+strings.TrimPrefix(srv.URL, "http"), local.URL, "secret", rules, nil, interrupt)
	}()

	select {
	case <-ponged:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not answer ping while sends were queued")
	}

	interrupt <- os.Interrupt
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connect did not exit after interrupt")
	}
}

// TestConnectReadDeadlineExtendsOnData checks that incoming data frames
// extend the client read deadline past pongWait, and a silent peer
// still times out.
func TestConnectReadDeadlineExtendsOnData(t *testing.T) {
	is := is.New(t)
	defer func(d time.Duration) { pongWait = d }(pongWait)
	pongWait = 200 * time.Millisecond

	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(local.Close)

	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		// Send data frames every 75ms for 375ms (> pongWait), then go silent.
		for i := range 5 {
			msg, _ := json.Marshal(tun.Request{ID: strconv.Itoa(i), Method: "GET", Path: "/ok"}, tun.WireOptions)
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
			time.Sleep(75 * time.Millisecond)
		}
		time.Sleep(time.Second)
	}))
	t.Cleanup(srv.Close)

	rules, err := parseRules([]string{"GET", "/ok"})
	is.NoErr(err)

	start := time.Now()
	err = connect("ws"+strings.TrimPrefix(srv.URL, "http"), local.URL, "secret", rules, nil, make(chan os.Signal))
	elapsed := time.Since(start)
	is.HasErr(err)
	is.True(elapsed >= 350*time.Millisecond)
	is.True(elapsed < 1500*time.Millisecond)
}

// TestBackoffAttempt checks that a healthy connection resets reconnect
// backoff to 0, while dial failures and short connections keep backing off.
func TestBackoffAttempt(t *testing.T) {
	is := is.New(t)
	now := time.Now()
	is.Eq(backoffAttempt(5, time.Time{}, now), 5)
	is.Eq(backoffAttempt(5, now.Add(-stableConn+time.Second), now), 5)
	is.Eq(backoffAttempt(5, now.Add(-stableConn), now), 0)
}

// TestEscapeWriter checks that a log line with a value from the tunnel
// holds no control character except the final newline.
func TestEscapeWriter(t *testing.T) {
	is := is.New(t)
	var buf bytes.Buffer
	defer log.SetOutput(log.Writer())
	defer log.SetFlags(log.Flags())
	log.SetOutput(escapeWriter{&buf})
	log.SetFlags(0)

	c := &client{}
	c.forward(tun.Request{Method: "G\x1b[2J", Path: "/a\r\nb\x7f\u009b\xff"})
	is.Eq(buf.String(), `G\x1b[2J /a\r\nb\x7f\u009b\xff`+"\n"+
		`blocked: G\x1b[2J /a\r\nb\x7f\u009b\xff`+"\n")

	buf.Reset()
	log.Printf(`POST /slack/events?q="é" \ ok`)
	is.Eq(buf.String(), `POST /slack/events?q="é" \ ok`+"\n")
}
