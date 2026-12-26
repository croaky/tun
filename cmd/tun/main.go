// Command tun is the tunnel client.
// Run this locally to forward requests from the tunnel server to a local service.
package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/croaky/tun"
)

type rule struct {
	method, path string
}

type client struct {
	conn      *websocket.Conn
	mu        sync.Mutex
	local     string
	rules     []rule
	headers   map[string]bool // canonical names that forward copies
	user      string
	http      *http.Client
	writeWait time.Duration
}

func (c *client) logf(format string, args ...any) {
	if c.user != "" {
		log.Printf("["+c.user+"] "+format, args...)
	} else {
		log.Printf(format, args...)
	}
}

// escapeWriter writes each log line with its control characters and
// invalid UTF-8 bytes as escape text. Log lines hold values from
// internet callers and the tunnel server, which must not send commands
// to the terminal. The log package gives one line to each Write.
type escapeWriter struct{ w io.Writer }

func (e escapeWriter) Write(p []byte) (int, error) {
	line := bytes.TrimSuffix(p, []byte("\n"))
	var out []byte
	for len(line) > 0 {
		r, size := utf8.DecodeRune(line)
		switch {
		case r == utf8.RuneError && size == 1:
			out = fmt.Appendf(out, `\x%02x`, line[0])
		case unicode.IsPrint(r):
			out = append(out, line[:size]...)
		default:
			q := strconv.QuoteRune(r)
			out = append(out, q[1:len(q)-1]...)
		}
		line = line[size:]
	}
	if _, err := e.w.Write(append(out, '\n')); err != nil {
		return 0, err
	}
	return len(p), nil
}

func main() {
	log.SetFlags(0)
	log.SetOutput(escapeWriter{os.Stderr})
	tun.Load(".env")

	server := strings.TrimSpace(os.Getenv("TUN_SERVER"))
	local := strings.TrimSpace(os.Getenv("TUN_LOCAL"))
	allow := strings.TrimSpace(os.Getenv("TUN_ALLOW"))
	token := strings.TrimSpace(os.Getenv("TUN_TOKEN"))

	if server == "" || local == "" || allow == "" || token == "" {
		log.Fatal("set TUN_SERVER, TUN_LOCAL, TUN_ALLOW, and TUN_TOKEN in environment or .env")
	}
	if err := checkServer(server); err != nil {
		log.Fatal(err)
	}

	rules, err := parseRules(strings.Fields(allow))
	if err != nil {
		log.Fatalf("error: %v", err)
	}
	headers, err := parseHeaders(strings.Fields(os.Getenv("TUN_HEADERS")))
	if err != nil {
		log.Fatalf("error: %v", err)
	}
	log.Printf("forwarding headers: %s", strings.Join(slices.Sorted(maps.Keys(headers)), " "))

	run(server, local, token, rules, headers)
}

var delays = []time.Duration{
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

const requestTimeout = 30 * time.Second

// writeWait is how long a single chunk write to the tunnel can stall.
// Tests change it.
var writeWait = 5 * time.Second

// writeChunk is the size of each write that renews the write deadline.
const writeChunk = 4 << 10

// pongWait is how long the tunnel can stay silent before the read
// deadline expires. Tests change it.
var pongWait = tun.PongWait

// stableConn is how long a tunnel must stay connected before the next
// disconnect resets reconnect backoff. Tests change it.
var stableConn = 30 * time.Second

// maxInFlight is the most requests the client forwards at once. Tests
// change it.
var maxInFlight = 16

// run connects to the tunnel server and forwards requests to the local service.
// It reconnects with backoff on connection errors.
func run(server, local, token string, rules []rule, headers map[string]bool) {
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)

	attempt := 0
	for {
		var connectedAt time.Time
		err := connectSession(server, local, token, rules, headers, interrupt, func() {
			connectedAt = time.Now()
		})
		if err == nil {
			return // graceful shutdown
		}
		log.Printf("connection error: %v", err)

		attempt = backoffAttempt(attempt, connectedAt, time.Now())

		delay := delays[min(attempt, len(delays)-1)]
		delay = time.Duration(float64(delay) * (0.75 + rand.Float64()*0.5)) // ±25%
		log.Printf("reconnecting in %s...", delay)

		select {
		case <-interrupt:
			log.Println("interrupted")
			return
		case <-time.After(delay):
		}
		attempt++
	}
}

func backoffAttempt(attempt int, connectedAt, now time.Time) int {
	if !connectedAt.IsZero() && now.Sub(connectedAt) >= stableConn {
		return 0
	}
	return attempt
}

func connect(server, local, token string, rules []rule, headers map[string]bool, interrupt chan os.Signal) error {
	return connectSession(server, local, token, rules, headers, interrupt, nil)
}

func connectSession(server, local, token string, rules []rule, headers map[string]bool, interrupt chan os.Signal, onConnected func()) error {
	if err := checkServer(server); err != nil {
		return err
	}

	user := getUser()

	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set(tun.RevisionHeader, tun.Revision())
	if user != "" {
		h.Set("X-Tunnel-User", user)
	}

	conn, _, err := websocket.DefaultDialer.Dial(server, h)
	if err != nil {
		return fmt.Errorf("dial %s: %w", server, err)
	}
	defer conn.Close()

	c := &client{
		conn:      conn,
		local:     local,
		rules:     rules,
		headers:   headers,
		user:      user,
		http:      newHTTPClient(),
		writeWait: writeWait,
	}

	if onConnected != nil {
		onConnected()
	}

	c.logf("tun %s connected to %s, forwarding to %s", tun.Revision(), server, local)

	conn.SetReadLimit(tun.MaxMessage)

	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	done := make(chan struct{})
	go func() {
		t := time.NewTicker(tun.PingPeriod)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				// WriteControl is safe with other writes, so it takes no lock.
				err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(c.writeWait))
				if err != nil {
					log.Printf("ping error: %v", err)
					_ = conn.Close()
					return
				}
			case <-done:
				return
			}
		}
	}()

	rejects := make(chan tun.Response, max(maxInFlight*2, 16))
	go func() {
		for {
			select {
			case resp := <-rejects:
				c.send(resp)
			case <-done:
				return
			}
		}
	}()

	sem := make(chan struct{}, maxInFlight)
	go func() {
		defer close(done)
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				log.Printf("read error: %v", err)
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(pongWait))

			var req tun.Request
			if err := json.Unmarshal(msg, &req, tun.WireOptions); err != nil {
				log.Printf("invalid request: %v", err)
				continue
			}

			select {
			case sem <- struct{}{}:
				go func() {
					defer func() { <-sem }()
					c.handleRequest(req)
				}()
			default:
				log.Printf("too many requests in flight: %s %s", req.Method, req.Path)
				select {
				case rejects <- tun.Response{
					ID:     req.ID,
					Status: http.StatusServiceUnavailable,
					Body:   []byte("too many requests"),
				}:
				default:
				}
			}
		}
	}()

	select {
	case <-done:
		return fmt.Errorf("connection closed")
	case <-interrupt:
		// WriteControl is safe with other writes, so a stalled data write
		// does not block the close frame or the deferred conn.Close().
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(c.writeWait))
		return nil
	}
}

// newHTTPClient returns the client for requests to the local service.
// It does not follow redirects. TUN_ALLOW checks only the first
// request, so the client sends each 3xx back to the caller.
func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// baseHeaders are the request headers that the client always forwards.
// They describe the body and the caller. TUN_HEADERS adds to them.
var baseHeaders = []string{
	"Accept",
	"Accept-Encoding",
	"Accept-Language",
	"Content-Encoding",
	"Content-Type",
	"User-Agent",
}

// overrideHeaders are headers that some frameworks read to change the
// method or the path of a request. TUN_ALLOW checks only the method
// and the path in the request line, so TUN_HEADERS cannot name them.
// The names are in canonical form. The client cannot see a method
// override in the body, such as the _method form field.
var overrideHeaders = []string{
	"X-Http-Method-Override",
	"X-Http-Method",
	"X-Method-Override",
	"X-Original-Url",
	"X-Rewrite-Url",
}

// parseHeaders returns the canonical names of the request headers that
// the client forwards: baseHeaders and names. The client drops each
// other header, so only a header that the operator chose reaches the
// local service. A new override header in some framework then needs no
// change here.
func parseHeaders(names []string) (map[string]bool, error) {
	headers := make(map[string]bool)
	for _, name := range append(slices.Clone(baseHeaders), names...) {
		k := http.CanonicalHeaderKey(name)
		if slices.Contains(overrideHeaders, k) {
			return nil, fmt.Errorf("TUN_HEADERS cannot hold %s, because it changes the method or the path that TUN_ALLOW checks", k)
		}
		headers[k] = true
	}
	return headers, nil
}

func (c *client) handleRequest(req tun.Request) {
	c.send(c.forward(req))
}

// forward checks req against TUN_ALLOW, sends it to the local service,
// and returns the response for the tunnel.
func (c *client) forward(req tun.Request) tun.Response {
	log.Printf("%s %s", req.Method, req.Path)

	resp := tun.Response{ID: req.ID}

	if !allowed(c.rules, req.Method, req.Path) {
		log.Printf("blocked: %s %s", req.Method, req.Path)
		resp.Status = http.StatusForbidden
		resp.Body = []byte("forbidden by tunnel filter")
		return resp
	}

	r, err := http.NewRequest(req.Method, c.local+req.Path, bytes.NewReader(req.Body))
	if err != nil {
		log.Printf("invalid local request: %v", err)
		resp.Status = http.StatusInternalServerError
		resp.Body = []byte("internal server error")
		return resp
	}
	for k, vs := range req.Headers {
		if !c.headers[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}

	res, err := c.http.Do(r)
	if err != nil {
		log.Printf("local request error: %v", err)
		resp.Status = http.StatusBadGateway
		resp.Body = []byte("local request failed")
		return resp
	}
	defer res.Body.Close()

	resp.Status = res.StatusCode
	resp.Headers = map[string][]string(res.Header)
	// TUN_LOCAL names a service that the user trusts, so the client
	// takes its Content-Length up to the limit.
	resp.Body, err = tun.ReadBody(io.LimitReader(res.Body, tun.MaxBody+1), res.ContentLength, tun.MaxBody+1)
	if err != nil {
		log.Printf("read body error: %v", err)
		return tun.Response{ID: req.ID, Status: http.StatusBadGateway, Body: []byte("failed to read local response")}
	}
	if len(resp.Body) > tun.MaxBody {
		log.Printf("response body too large: %s %s", req.Method, req.Path)
		return tun.Response{ID: req.ID, Status: http.StatusBadGateway, Body: []byte("response body too large")}
	}
	return resp
}

func (c *client) send(resp tun.Response) {
	msg, err := json.Marshal(resp, tun.WireOptions)
	if err != nil {
		log.Printf("marshal error: %v", err)
		return
	}
	if len(msg) > tun.MaxMessage {
		// tund closes the tunnel on a message above its read limit.
		log.Printf("response too large: %d bytes", len(msg))
		msg, _ = json.Marshal(tun.Response{ID: resp.ID, Status: http.StatusBadGateway, Body: []byte("response too large")}, tun.WireOptions)
	}
	wait := c.writeWait
	if wait == 0 {
		wait = writeWait
	}
	c.mu.Lock()
	err = writeMessage(c.conn, msg, wait)
	c.mu.Unlock()
	if err != nil {
		log.Printf("write error: %v", err)
		_ = c.conn.Close()
	}
}

// writeMessage sends msg as one WebSocket text message and renews the
// write deadline before each chunk, so a slow but progressing uplink
// stays connected while a stalled peer still fails within wait.
func writeMessage(conn *websocket.Conn, msg []byte, wait time.Duration) error {
	_ = conn.SetWriteDeadline(time.Now().Add(wait))
	w, err := conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return err
	}
	for len(msg) > 0 {
		n := min(len(msg), writeChunk)
		_ = conn.SetWriteDeadline(time.Now().Add(wait))
		if _, err := w.Write(msg[:n]); err != nil {
			return err
		}
		msg = msg[n:]
	}
	_ = conn.SetWriteDeadline(time.Now().Add(wait))
	return w.Close()
}

// checkServer validates TUN_SERVER before tun dials it. It allows
// wss:// for any host, and ws:// only for loopback hosts (localhost,
// 127.0.0.0/8, and ::1), so TUN_TOKEN never travels in plaintext to a
// remote host.
func checkServer(raw string) error {
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		return fmt.Errorf("invalid TUN_SERVER: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("invalid TUN_SERVER: missing host")
	}
	switch u.Scheme {
	case "wss":
		return nil
	case "ws":
		if isLoopbackHost(host) {
			return nil
		}
		return fmt.Errorf("TUN_SERVER must use wss:// for remote host %q (ws:// is allowed only for loopback)", host)
	default:
		return fmt.Errorf("TUN_SERVER scheme must be wss or ws, got %q", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func parseRules(args []string) ([]rule, error) {
	if len(args) == 0 || len(args)%2 != 0 {
		return nil, fmt.Errorf("TUN_ALLOW requires METHOD /path pairs")
	}
	var rules []rule
	for i := 0; i < len(args); i += 2 {
		rules = append(rules, rule{
			method: strings.ToUpper(args[i]),
			path:   args[i+1],
		})
	}
	return rules, nil
}

func allowed(rules []rule, method, path string) bool {
	for _, r := range rules {
		if r.method == method && r.path == path {
			return true
		}
	}
	return false
}

// getUser returns the tunnel user identifier.
// It first tries git config github.user, then falls back to $USER.
func getUser() string {
	out, err := exec.Command("git", "config", "--get", "github.user").Output()
	if err == nil {
		if user := strings.TrimSpace(string(out)); user != "" {
			return user
		}
	}
	return os.Getenv("USER")
}
