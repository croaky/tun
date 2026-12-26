// Command tund is the tunnel server.
// Deploy this on a server to accept tunnel connections and proxy HTTP traffic.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/croaky/tun"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// readHeaderTimeout is how long tund waits for a public caller's
// request headers.
const readHeaderTimeout = 10 * time.Second

// bodyReadTimeout is how long tund waits for a public caller to send
// its request body. Tests change it.
var bodyReadTimeout = 5 * time.Second

// responseTimeout is how long a public request can wait for the tunnel
// write and response combined. Tests change it.
var responseTimeout = 30 * time.Second

// responseWriteWait is how long tund waits for a public caller to read
// a response body. Tests change it.
var responseWriteWait = 10 * time.Second

// maxInFlight is the most public requests tund forwards at once.
// Requests beyond this cap get 503. Tests change it.
var maxInFlight = 16

// smallResponse is the largest response that draws from
// server.smallBudget, so stalled large responses cannot use the memory
// that small responses need.
const smallResponse = 64 << 10

// minToken is the fewest characters tund accepts in TUN_TOKEN. The
// token is the only credential, and nothing limits online guesses, so
// only its length keeps a guess from working. `openssl rand -hex 32`
// gives 64 characters.
const minToken = 32

// writeWait is how long one chunk of a tunnel write can stall before
// tund drops the tunnel. Tests change it.
var writeWait = 5 * time.Second

// writeChunk is the most bytes tunnel.write sends before it renews the
// write deadline. A slow but progressing peer stays connected.
const writeChunk = 4 << 10

// pongWait is how long the tunnel can stay silent before the read
// deadline expires. Tests change it.
var pongWait = tun.PongWait

// tunnel is one tunnel connection. Its writeLock channel puts writes in
// sequence while letting waiting callers stop on context cancel or
// deadline. It is not server.mu, so a slow write does not stop other
// requests.
type tunnel struct {
	conn      *websocket.Conn
	writeLock chan struct{}
}

func newTunnel(conn *websocket.Conn) *tunnel {
	return &tunnel{
		conn:      conn,
		writeLock: make(chan struct{}, 1),
	}
}

// write sends msg to the tunnel peer in chunks. It renews the write
// deadline on each chunk, so a slow peer that makes progress stays
// connected. It stops waiting for the write lock when ctx ends. It
// does not start a frame when ctx has less than writeWait left. After
// a frame starts, ctx does not change the write deadline, because a
// failed write drops the tunnel that all callers share.
func (t *tunnel) write(ctx context.Context, msg []byte) error {
	select {
	case t.writeLock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.writeLock }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && time.Until(d) < writeWait {
		return context.DeadlineExceeded
	}
	_ = t.conn.SetWriteDeadline(time.Now().Add(writeWait))
	w, err := t.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return err
	}
	for len(msg) > 0 {
		n := min(len(msg), writeChunk)
		_ = t.conn.SetWriteDeadline(time.Now().Add(writeWait))
		if _, err := w.Write(msg[:n]); err != nil {
			return err
		}
		msg = msg[n:]
	}
	_ = t.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return w.Close()
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

func logf(user, format string, args ...any) {
	if user != "" {
		log.Printf("["+user+"] "+format, args...)
	} else {
		log.Printf(format, args...)
	}
}

var errBodyBudget = errors.New("body memory budget exceeded")

// byteBudget caps the total bytes that active handlers hold.
type byteBudget struct {
	mu   sync.Mutex
	used int64
	max  int64
}

func (b *byteBudget) take(n int64) bool {
	if n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.max {
		return false
	}
	b.used += n
	return true
}

func (b *byteBudget) release(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	b.mu.Unlock()
}

type budgetReader struct {
	r      io.Reader
	budget *byteBudget
	held   int64
}

func (br *budgetReader) Read(p []byte) (int, error) {
	n, err := br.r.Read(p)
	if n > 0 {
		if !br.budget.take(int64(n)) {
			return 0, errBodyBudget
		}
		br.held += int64(n)
	}
	return n, err
}

func (br *budgetReader) release() {
	br.budget.release(br.held)
	br.held = 0
}

type server struct {
	// token is the SHA-256 digest of TUN_TOKEN. tund keeps only the
	// digest, so each check compares two values of the same length.
	token      [sha256.Size]byte
	mu         sync.RWMutex
	conn       *tunnel
	user       string
	pending    map[string]chan tun.Response
	sem        chan struct{}
	bodyBudget byteBudget
	// largeBudget and smallBudget cap the response bytes that wait
	// for public callers to read them.
	largeBudget byteBudget
	smallBudget byteBudget
}

func newServer(token string) *server {
	return &server{
		token:       sha256.Sum256([]byte(token)),
		pending:     make(map[string]chan tun.Response),
		sem:         make(chan struct{}, maxInFlight),
		bodyBudget:  byteBudget{max: int64(maxInFlight) * tun.MaxBody},
		largeBudget: byteBudget{max: int64(maxInFlight) * tun.MaxBody},
		smallBudget: byteBudget{max: int64(maxInFlight) * 4 * smallResponse},
	}
}

func main() {
	log.SetFlags(0)
	tun.Load(".env")

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port

	token := strings.TrimSpace(os.Getenv("TUN_TOKEN"))
	if err := checkToken(token); err != nil {
		log.Fatal(err)
	}

	s := newServer(token)

	// /health shows the revision, so the operator can see which build
	// Render serves.
	rev := tun.Revision()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok " + rev + "\n"))
	})
	mux.HandleFunc("/tunnel", s.handleTunnel)
	mux.HandleFunc("/", s.handleRequest)

	// The timeouts stop a slow client from holding a request open.
	// ReadTimeout leaves room for readHeaderTimeout plus bodyReadTimeout.
	// WriteTimeout leaves room for bodyReadTimeout, responseTimeout, and
	// responseWriteWait. gorilla/websocket clears these deadlines on
	// /tunnel when it upgrades.
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readHeaderTimeout + bodyReadTimeout,
		WriteTimeout:      bodyReadTimeout + responseTimeout + responseWriteWait,
	}
	log.Printf("tund %s listening on %s", rev, addr)
	log.Fatal(srv.ListenAndServe())
}

// checkToken returns an error when token is too short to be the only
// credential.
func checkToken(token string) error {
	if len(token) < minToken {
		return fmt.Errorf("TUN_TOKEN needs %d or more characters", minToken)
	}
	return nil
}

// authorized reports whether r holds the bearer token. It compares
// digests in constant time, so the time to reject a guess does not
// show how much of the guess matches.
func (s *server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	sum := sha256.Sum256([]byte(strings.TrimSpace(got)))
	return subtle.ConstantTimeCompare(sum[:], s.token[:]) == 1 && ok
}

func (s *server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		// The log line does not hold the header, so a guess and a
		// token that the client sent in error stay out of the log.
		log.Printf("%d %s %s unauthorized from %s", http.StatusUnauthorized, r.Method, r.URL.Path, r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("websocket upgrade error: %v", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(tun.MaxMessage)

	user := r.Header.Get("X-Tunnel-User")

	// Close existing connection if any (single tunnel at a time)
	tn := newTunnel(conn)
	s.mu.Lock()
	oldConn := s.conn
	if oldConn != nil {
		logf(s.user, "new tunnel connection, closing previous")
	}
	s.conn = tn
	s.user = user
	s.mu.Unlock()

	// Close old connection outside of lock
	if oldConn != nil {
		_ = oldConn.conn.Close()
	}

	logf(user, "tunnel connected, tun %q", r.Header.Get(tun.RevisionHeader))

	// Keepalive: extend read deadline on pong and on each received frame.
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	done := make(chan struct{})
	// Ping writer
	go func() {
		t := time.NewTicker(tun.PingPeriod)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				// WriteControl is safe with other writes, so it takes no lock.
				err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait))
				if err != nil {
					log.Printf("tunnel ping error: %v", err)
					return
				}
			case <-done:
				return
			}
		}
	}()

	// Read responses from client
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			// Don't log error if this connection was replaced by a new one
			s.mu.RLock()
			replaced := s.conn != tn
			s.mu.RUnlock()
			normalClose := websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway)
			if !replaced && !normalClose {
				logf(user, "tunnel read error: %v", err)
			}
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))

		var resp tun.Response
		if err := json.Unmarshal(msg, &resp, tun.WireOptions); err != nil {
			log.Printf("invalid response: %v", err)
			continue
		}

		s.mu.Lock()
		if ch, ok := s.pending[resp.ID]; ok {
			ch <- resp
			delete(s.pending, resp.ID)
		}
		s.mu.Unlock()
	}

	close(done)

	s.mu.Lock()
	replaced := s.conn != tn
	if s.conn == tn {
		s.conn = nil
		s.user = ""
	}
	s.mu.Unlock()

	// Only log disconnect if not replaced (replacement logs its own message)
	if !replaced {
		logf(user, "tunnel disconnected")
	}
}

func (s *server) handleRequest(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()

	if conn == nil {
		log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "no tunnel connected", http.StatusServiceUnavailable)
		return
	}

	// Refuse early without reading the body when all forwarding slots
	// are already occupied.
	if len(s.sem) == cap(s.sem) {
		log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "too many requests", http.StatusServiceUnavailable)
		return
	}

	// Read request body, up to tun.MaxBody, bounded by bodyReadTimeout
	// and the shared byte budget. A Content-Length above the limit gets
	// 413 before tund reads the body. Only arm the read deadline when
	// there is a body to read, and clear it right after so it does not
	// fire on net/http's background read or poison keep-alive.
	var body []byte
	var err error
	var br *budgetReader
	if r.ContentLength != 0 {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
		r.Body = http.MaxBytesReader(w, r.Body, tun.MaxBody)
		br = &budgetReader{r: r.Body, budget: &s.bodyBudget}
		defer br.release()
		err = &http.MaxBytesError{Limit: tun.MaxBody}
		if r.ContentLength <= tun.MaxBody {
			// The caller sets Content-Length, so tund does not size the
			// buffer from it. io.ReadAll grows with the bytes that arrive.
			body, err = io.ReadAll(br)
		}
		if err == nil {
			_ = rc.SetReadDeadline(time.Time{})
		}
	}
	if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
		log.Printf("%d %s %s %.2fms", http.StatusRequestEntityTooLarge, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, errBodyBudget) {
		log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "too many requests", http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		log.Printf("%d %s %s %.2fms", http.StatusRequestTimeout, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "request body timeout", http.StatusRequestTimeout)
		return
	}
	if err != nil {
		log.Printf("%d %s %s %.2fms", http.StatusBadRequest, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	// Acquire a forwarding slot only after the body arrives so stalled
	// callers cannot occupy shared tunnel capacity.
	select {
	case s.sem <- struct{}{}:
	default:
		log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "too many requests", http.StatusServiceUnavailable)
		return
	}
	// The slot and the request body bytes belong to the tunnel
	// exchange. Release them before the response write, because the
	// caller controls how long that write takes.
	release := sync.OnceFunc(func() {
		<-s.sem
		if br != nil {
			br.release()
		}
	})
	defer release()

	s.mu.RLock()
	conn = s.conn
	s.mu.RUnlock()
	if conn == nil {
		log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "no tunnel connected", http.StatusServiceUnavailable)
		return
	}

	// Start the response deadline after the body read so slow body
	// delivery does not reduce the tunnel write and response budget.
	ctx, cancel := context.WithTimeout(r.Context(), responseTimeout)
	defer cancel()

	// Send request to tunnel client
	reqID := newID()
	req := tun.Request{
		ID:      reqID,
		Method:  r.Method,
		Path:    r.URL.RequestURI(),
		Headers: r.Header,
		Body:    body,
	}

	msg, err := json.Marshal(req, tun.WireOptions)
	if err != nil {
		log.Printf("%d %s %s %.2fms", http.StatusInternalServerError, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "marshal error", http.StatusInternalServerError)
		return
	}
	if len(msg) > tun.MaxMessage {
		log.Printf("%d %s %s %.2fms", http.StatusRequestEntityTooLarge, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}

	respChan := make(chan tun.Response, 1)
	s.mu.Lock()
	s.pending[reqID] = respChan
	s.mu.Unlock()

	if err := conn.write(ctx, msg); err != nil {
		s.mu.Lock()
		delete(s.pending, reqID)
		s.mu.Unlock()
		if errors.Is(err, context.Canceled) {
			log.Printf("canceled %s %s %.2fms", r.Method, r.URL.RequestURI(), ms(time.Since(start)))
			http.Error(w, "request canceled", http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			log.Printf("%d %s %s %.2fms", http.StatusGatewayTimeout, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
			http.Error(w, "tunnel timeout", http.StatusGatewayTimeout)
			return
		}
		s.drop(conn)
		log.Printf("%d %s %s %.2fms", http.StatusBadGateway, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "tunnel write error", http.StatusBadGateway)
		return
	}

	// Wait for response with timeout
	select {
	case resp := <-respChan:
		release()
		size := responseSize(resp)
		budget := &s.largeBudget
		if size <= smallResponse {
			budget = &s.smallBudget
		}
		if !budget.take(size) {
			log.Printf("%d %s %s %.2fms", http.StatusServiceUnavailable, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
			http.Error(w, "too many requests", http.StatusServiceUnavailable)
			return
		}
		defer budget.release(size)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(responseWriteWait))
		for k, vals := range resp.Headers {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
		log.Printf("%d %s %s %.2fms", resp.Status, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
	case <-ctx.Done():
		release()
		s.mu.Lock()
		delete(s.pending, reqID)
		s.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			log.Printf("%d %s %s %.2fms", http.StatusGatewayTimeout, r.Method, r.URL.RequestURI(), ms(time.Since(start)))
			http.Error(w, "tunnel timeout", http.StatusGatewayTimeout)
			return
		}
		log.Printf("canceled %s %s %.2fms", r.Method, r.URL.RequestURI(), ms(time.Since(start)))
		http.Error(w, "request canceled", http.StatusServiceUnavailable)
	}
}

// responseSize is the number of body and header bytes that resp holds.
func responseSize(resp tun.Response) int64 {
	n := len(resp.Body)
	for k, vals := range resp.Headers {
		for _, v := range vals {
			n += len(k) + len(v)
		}
	}
	return int64(n)
}

// drop closes t after a failed write. The close stops each other write
// to t. If t is still the active tunnel, drop clears it, so the next
// request gets 503 until the client connects again.
func (s *server) drop(t *tunnel) {
	_ = t.conn.Close()
	s.mu.Lock()
	if s.conn == t {
		s.conn = nil
		s.user = ""
	}
	s.mu.Unlock()
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
