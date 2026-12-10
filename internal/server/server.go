// Package server is `freehand web`: the sessions of this machine in a browser
// window, and what the desktop app shows. A small HTTP server on the loopback
// interface serves the embedded page and a JSON API over the same sessions the
// terminal interface uses, with one stream of events per session (server-sent
// events).
//
// Whoever can call this API can run commands as the person who started it, so
// three things keep it to them:
//   - it listens on 127.0.0.1 only;
//   - every request needs the token made at startup. The address `freehand web`
//     opens carries it once; the page then holds it in a cookie that other sites
//     cannot send (SameSite=Strict) or read (HttpOnly);
//   - the Host header must be this server's own, so a foreign name pointed at
//     127.0.0.1 (DNS rebinding) is refused, and a request that changes something
//     must come from this server's own page (Origin) and be JSON.
package server

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/preview"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/workbench"
)

// BodyMax is the largest request body (a message may carry a few images).
const BodyMax = 64_000_000

// Server is one `freehand web` process: its token, the folder it was started
// in, and the sessions it has open.
type Server struct {
	// Token signs every request.
	Token string
	// Cwd is the folder new sessions start in when the page names none.
	Cwd string
	// Build identifies the running build to a client that may replace it.
	Build string
	// Workbench, when set, serves /api/workbench/... (after the same checks as
	// every other route). It may reach sessions through Session.
	Workbench http.Handler
	// Export serves GET /api/sessions/{id}/export, PDF serves GET
	// /api/sessions/{id}/pdf and MCP serves /api/mcp and /api/mcp/...; each is
	// called after the same checks as every other route, and a nil one is not found.
	Export, PDF, MCP http.Handler
	// HTMLPreview, when set, is the address an HTML file of a session is shown at.
	HTMLPreview func(path string) string
	// OnShutdown, when set, is how POST /api/shutdown stops a background server.
	OnShutdown func()
	// Origins are further origins (scheme://host) whose pages the server
	// answers, by Host and Origin, besides its own loopback address: the
	// desktop window's. Empty for `freehand web`.
	Origins []string
	// Limits bound bodies, streams, turns and queues (see LimitsFrom); set them
	// before the first request.
	Limits Limits
	// Log is the journal (see NewLogger); nil writes nothing.
	Log *slog.Logger

	bench    *workbench.Workbench
	previews *preview.Previews
	signin   signin
	started  float64
	port     atomic.Int64
	active   atomic.Int64 // unix nanoseconds of the last request
	closing  atomic.Bool
	gateOnce sync.Once
	gate     *control.Gate

	mu       sync.Mutex
	sessions map[string]*control.Session
	open     opened
	static   map[string]asset
}

// New returns a server for cwd with a fresh token.
func New(cwd string) (*Server, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	s := &Server{Token: base64.RawURLEncoding.EncodeToString(b), Cwd: resolveDir(cwd),
		sessions: map[string]*control.Session{}, Limits: LimitsFrom(config.LoadSettings())}
	static, err := loadStatic()
	if err != nil {
		return nil, err
	}
	s.static = static
	s.started = float64(time.Now().UnixNano()) / 1e9
	s.bench = workbench.New(workbench.Options{Host: benchHost{s}, Fallback: http.HandlerFunc(s.benchFallback)})
	s.Workbench = s.bench
	s.previews = preview.New()
	s.HTMLPreview = func(path string) string {
		u, _ := s.previews.URL(path)
		return u
	}
	s.active.Store(time.Now().UnixNano())
	return s, nil
}

// SetPort tells the server the port it is reached at: its own Host and Origin,
// and the name of its cookie.
func (s *Server) SetPort(port int) { s.port.Store(int64(port)) }

// Port is the port set by SetPort or Serve.
func (s *Server) Port() int { return int(s.port.Load()) }

// Serve answers on l (a loopback listener) until it is closed.
func (s *Server) Serve(l net.Listener) error {
	if a, ok := l.Addr().(*net.TCPAddr); ok {
		s.SetPort(a.Port)
	}
	return s.HTTPServer(nil).Serve(l)
}

// Address is what `freehand web` opens: the page with the token, once.
func (s *Server) Address() string {
	return fmt.Sprintf("http://127.0.0.1:%d/?token=%s", s.Port(), s.Token)
}

// IdleSince is when the last request came.
func (s *Server) IdleSince() time.Time { return time.Unix(0, s.active.Load()) }

// Close stops every session the server opened, all at once.
func (s *Server) Close() {
	s.mu.Lock()
	open := make([]*control.Session, 0, len(s.sessions))
	for _, c := range s.sessions {
		open = append(open, c)
	}
	s.sessions = map[string]*control.Session{}
	var closing []chan struct{}
	for _, ch := range s.open.closing {
		closing = append(closing, ch) // sessions closed while idle or being deleted
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range open {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Close()
		}()
	}
	wg.Wait()
	for _, ch := range closing {
		<-ch
	}
	provider.SharedClient().CloseIdleConnections() // no turn is left to use them
	if s.bench != nil {
		_ = s.bench.Close()
	}
	if s.previews != nil {
		s.previews.Close()
	}
}

// ---- who is asking ------------------------------------------------------------------------------------------- //

// cookie is the name of this server's cookie: browsers keep cookies per host,
// not per port, so a second server on the machine must not sign the first one's
// pages out.
func (s *Server) cookie() string { return fmt.Sprintf("freehand_token_%d", s.Port()) }

func (s *Server) ownOrigin(origin string) bool {
	p := s.Port()
	return origin == fmt.Sprintf("http://127.0.0.1:%d", p) || origin == fmt.Sprintf("http://localhost:%d", p) ||
		slices.Contains(s.Origins, origin)
}

// ownHost reports whether host (a Host header) names this server.
func (s *Server) ownHost(host string) bool {
	if s.ownOrigin("http://" + host) {
		return true
	}
	for _, o := range s.Origins {
		if _, h, ok := strings.Cut(o, "://"); ok && h == host {
			return true
		}
	}
	return false
}

func (s *Server) tokenOK(given string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(s.Token)) == 1
}

// Allowed is the check every route makes, for a handler mounted in front of
// the server: changing is a request that changes something (POST).
func (s *Server) Allowed(r *http.Request, changing bool) bool { return s.allowed(r, changing) }

// allowed reports whether a request comes from this server's own page.
func (s *Server) allowed(r *http.Request, changing bool) bool {
	if !s.ownHost(r.Host) {
		return false
	}
	if origin, ok := r.Header["Origin"]; ok && (len(origin) != 1 || !s.ownOrigin(origin[0])) {
		return false
	}
	if changing {
		kind, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
		if strings.TrimSpace(kind) != "application/json" {
			return false // a plain form posted from another page cannot be JSON
		}
	}
	given := ""
	for _, part := range strings.Split(r.Header.Get("Cookie"), ";") {
		name, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		if name == s.cookie() {
			given = val
		}
	}
	if bearer := r.Header.Get("Authorization"); strings.HasPrefix(bearer, "Bearer ") {
		given = bearer[len("Bearer "):]
	}
	return s.tokenOK(given)
}

// ServeHTTP checks who is asking, then routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.serve(w, r, s.route) }

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	s.active.Store(time.Now().UnixNano())
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.serveGet(w, r)
	case http.MethodPost:
		s.servePost(w, r)
	default:
		reply(w, http.StatusNotImplemented, []byte("Unsupported method.\n"), "text/plain; charset=utf-8", nil)
	}
}

func (s *Server) serveGet(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if r.URL.Path == "/" && query.Has("token") { // the address `freehand web` opened: keep the token, drop it
		if s.tokenOK(query.Get("token")) && s.ownOrigin("http://"+r.Host) {
			cookie := s.cookie() + "=" + s.Token + "; HttpOnly; SameSite=Strict; Path=/"
			reply(w, http.StatusSeeOther, nil, "text/plain; charset=utf-8",
				map[string]string{"Location": "/", "Set-Cookie": cookie})
			return
		}
		reply(w, http.StatusForbidden, []byte("This link is not valid for the running server.\n"),
			"text/plain; charset=utf-8", nil)
		return
	}
	if !s.allowed(r, false) {
		reply(w, http.StatusForbidden,
			[]byte("Open Freehand with the address `freehand web` printed; this one carries no sign-in.\n"),
			"text/plain; charset=utf-8", nil)
		return
	}
	if a, ok := s.static[r.URL.Path]; ok {
		s.serveStatic(w, r.URL.Path, a)
		return
	}
	if s.workbench(w, r) {
		return
	}
	s.guard(w, func() error { return s.get(w, r, parts(r.URL.Path)) })
}

func (s *Server) servePost(w http.ResponseWriter, r *http.Request) {
	if s.Limits.Body > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, s.Limits.Body+1)
	}
	if !s.allowed(r, true) {
		// the body is not read: the connection cannot carry another request, which would start inside it
		w.Header().Set("Connection", "close")
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "This request did not come from Freehand's own page.",
			"code": "forbidden"})
		return
	}
	if s.workbench(w, r) {
		return
	}
	if p := parts(r.URL.Path); len(p) >= 2 && p[0] == "api" && p[1] == "mcp" && s.MCP != nil {
		s.MCP.ServeHTTP(w, r)
		return
	}
	s.guard(w, func() error {
		data, err := s.body(w, r)
		if err != nil {
			return err
		}
		out, err := s.post(parts(r.URL.Path), data)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, out)
		return nil
	})
}

// workbench hands /api/workbench/... to the workbench, when there is one.
func (s *Server) workbench(w http.ResponseWriter, r *http.Request) bool {
	if s.Workbench == nil || !strings.HasPrefix(r.URL.Path, "/api/workbench/") {
		return false
	}
	s.Workbench.ServeHTTP(w, r)
	return true
}

// guard runs a route and turns its error into the reply.
func (s *Server) guard(w http.ResponseWriter, route func() error) {
	err := route()
	if err == nil {
		return
	}
	var api *APIError
	var refused *control.Error
	var bench *workbench.Error
	switch {
	case errors.As(err, &api):
		if api.Status == http.StatusBadRequest || api.Status == http.StatusRequestEntityTooLarge {
			w.Header().Set("Connection", "close") // perhaps refused before the body was read
		}
		writeJSON(w, api.Status, api.payload())
	case errors.As(err, &bench):
		writeJSON(w, bench.Status, map[string]any{"error": bench.Msg, "code": bench.Code})
	case errors.As(err, &refused):
		writeJSON(w, http.StatusConflict, map[string]any{"error": refused.Msg, "code": "refused",
			"detail": refused.Detail})
	case errors.Is(err, control.ErrClosed):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "No such session.", "code": "error"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "Something went wrong in Freehand's local service. Try again; if it happens again, Service " +
				"health in Settings has diagnostics to copy.",
			"detail": clip(fmt.Sprintf("%T: %v", err, err), 2000), "code": "error"})
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// APIError is a refusal with its HTTP status.
type APIError struct {
	Status int
	Msg    string
	Code   string
	Extra  map[string]any
}

func (e *APIError) Error() string { return e.Msg }

func (e *APIError) payload() map[string]any {
	code := e.Code
	if code == "" {
		code = "error"
	}
	out := map[string]any{"error": e.Msg, "code": code}
	for k, v := range e.Extra {
		out[k] = v
	}
	return out
}

func apiErr(status int, msg string) *APIError { return &APIError{Status: status, Msg: msg} }

// ---- replies ------------------------------------------------------------------------------------------------- //

func reply(w http.ResponseWriter, status int, body []byte, contentType string, headers map[string]string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", fmt.Sprint(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	for k, v := range headers {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// marshal is JSON as the page gets it: non-ASCII characters and <, >, & as they
// are.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	reply(w, status, marshal(v), "application/json; charset=utf-8", nil)
}

// body reads a request's JSON object, within the size and time limits.
func (s *Server) body(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	limit := s.Limits.Body
	if limit <= 0 {
		limit = BodyMax
	}
	if s.Limits.BodyRead > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.Limits.BodyRead))
	}
	if r.ContentLength > limit {
		return nil, apiErr(http.StatusRequestEntityTooLarge, "The request is too large.")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if s.Limits.BodyRead > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{}) // a long route must not be cut by it
	}
	if err != nil {
		return nil, apiErr(http.StatusBadRequest, "The request body could not be read.")
	}
	if int64(len(raw)) > limit {
		return nil, apiErr(http.StatusRequestEntityTooLarge, "The request is too large.")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, apiErr(http.StatusBadRequest, "The request body is not JSON.")
	}
	data, ok := v.(map[string]any)
	if !ok {
		return nil, apiErr(http.StatusBadRequest, "The request body must be a JSON object.")
	}
	return data, nil
}

func parts(path string) []string {
	var out []string
	for _, p := range strings.Split(path, "/") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// terminalsRunning reports whether a terminal of the workbench still runs.
func (s *Server) terminalsRunning() bool { return s.bench != nil && s.bench.TerminalsRunning() }

// terminalsOf reports whether a terminal of conversation sid still runs.
func (s *Server) terminalsOf(sid string) bool {
	if s.bench == nil || s.bench.TerminalsOf(sid) == 0 {
		return false
	}
	out, err := s.bench.Do(http.MethodGet, "terminals", map[string]any{"session": sid})
	if err != nil {
		return true
	}
	items, _ := out.(map[string]any)["items"].([]any)
	for _, it := range items {
		if t, _ := it.(map[string]any); t["exit"] == nil {
			return true
		}
	}
	return false
}

// settingsAt is the settings panel for the folder a request names.
func (s *Server) settingsAt(data map[string]any) (any, error) {
	cwd, none, err := s.location(data)
	if err != nil {
		return nil, err
	}
	return s.settings(cwd, none), nil
}

// IdleFor is how long nothing has run and no page has been open (0 while
// either): a turn, a terminal or an open event stream keeps it at 0.
func (s *Server) IdleFor() time.Duration {
	s.mu.Lock()
	watched := false
	for _, c := range s.sessions {
		if c.Events.Subscribers() > 0 {
			watched = true
		}
	}
	s.mu.Unlock()
	if watched || s.busy() || s.terminalsRunning() {
		s.active.Store(time.Now().UnixNano())
		return 0
	}
	return time.Since(s.IdleSince())
}
