package desktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/server"
)

// WindowOrigins are the origins the window's page has when the AssetServer
// serves it: WebView2 on Windows, WebKit elsewhere.
var WindowOrigins = []string{"http://wails.localhost", "wails://wails"}

// Caller answers the bridge's calls: method with its JSON arguments.
type Caller func(method string, args []json.RawMessage) (any, error)

// Service is the browser interface's server running in this process, with the
// bridge's own routes in front of it: POST /desktop/call and the command
// stream GET /desktop/events, behind the same checks as every other route.
type Service struct {
	// Direct: the window opens the server's own loopback address, not the
	// AssetServer's (whose answers WebView2 holds until they end).
	Direct bool

	bridge string

	mu     sync.Mutex
	srv    *server.Server
	hs     *http.Server
	done   chan struct{}
	port   int
	caller Caller
	subs   map[chan []byte]struct{}
}

// StartService starts a server for cwd on 127.0.0.1 (port 0: any) with the
// page carrying bridge, a script run before the page's own.
func StartService(cwd string, port int, bridge string, direct bool) (*Service, error) {
	s := &Service{Direct: direct, bridge: bridge, subs: map[chan []byte]struct{}{}}
	if err := s.start(cwd, port); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) start(cwd string, port int) error {
	srv, err := server.New(cwd)
	if err != nil {
		return err
	}
	var l net.Listener
	for try := 0; ; try++ { // a restart takes the same port back once the old listener lets go
		l, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil || port == 0 || try == 20 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		srv.Close()
		return err
	}
	s.port = l.Addr().(*net.TCPAddr).Port
	srv.SetPort(s.port)
	srv.Origins = WindowOrigins
	hs := srv.HTTPServer(s.front(srv))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = hs.Serve(l)
	}()
	s.mu.Lock()
	s.srv, s.hs, s.done = srv, hs, done
	s.mu.Unlock()
	return nil
}

// Handle sets what answers the bridge's calls.
func (s *Service) Handle(c Caller) {
	s.mu.Lock()
	s.caller = c
	s.mu.Unlock()
}

// Server is the running server.
func (s *Service) Server() *server.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv
}

// Port is where the server listens.
func (s *Service) Port() int { return s.port }

// Origin is the server's own origin.
func (s *Service) Origin() string { return fmt.Sprintf("http://127.0.0.1:%d", s.port) }

// Address is the page with its sign-in token.
func (s *Service) Address() string { return s.Server().Address() }

// Stop ends the server and its sessions.
func (s *Service) Stop() {
	s.mu.Lock()
	srv, hs, done := s.srv, s.hs, s.done
	s.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), server.ShutdownTimeout)
		_ = srv.Shutdown(ctx, hs)
		cancel()
	}
	if hs != nil {
		<-done
	}
}

// Restart replaces the server by a new one on the same port, started in cwd.
func (s *Service) Restart(cwd string) error {
	s.Stop()
	return s.start(cwd, s.port)
}

// Call asks the server, in this process, with its token: GET when body is nil.
func (s *Service) Call(path string, body []byte) (int, []byte) {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, s.Origin()+path, bytes.NewReader(body))
	req.Host = fmt.Sprintf("127.0.0.1:%d", s.port)
	req.Header.Set("Authorization", "Bearer "+s.Server().Token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Server().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// Busy reports whether a turn or an integrated terminal is running.
func (s *Service) Busy() (bool, error) {
	code, body := s.Call("/api/ping", nil)
	if code != http.StatusOK {
		return true, errors.New("the local service did not answer")
	}
	var ping struct {
		Busy *bool `json:"busy"`
	}
	if json.Unmarshal(body, &ping) != nil || ping.Busy == nil {
		return true, errors.New("the local service gave no state")
	}
	return *ping.Busy, nil
}

// Tell sends a command to every open page: name and an optional value.
func (s *Service) Tell(name string, value any) {
	raw, _ := json.Marshal([]any{name, value})
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.subs {
		select {
		case c <- raw:
		default: // a page that does not read loses the command, not the app
		}
	}
}

// AssetHandler serves the window's AssetServer: the same server, signed in by
// this process, so the page carries no token. In direct mode it only sends the
// window on to the server's own address.
func (s *Service) AssetHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Direct {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprintf(w, `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=%s"></head>`+
				`<body></body></html>`, strings.ReplaceAll(s.Address(), "&", "&amp;"))
			return
		}
		r2 := r.Clone(r.Context())
		r2.Header.Set("Authorization", "Bearer "+s.Server().Token)
		r2.Header.Del("Cookie")
		s.front(s.Server()).ServeHTTP(w, r2)
	})
}

// front is srv with the bridge's routes and the bridge on its page.
func (s *Service) front(srv *server.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/desktop/call" && r.Method == http.MethodPost:
			s.call(srv, w, r)
		case r.URL.Path == "/desktop/events" && r.Method == http.MethodGet:
			s.events(srv, w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/" && r.URL.Query().Has("token"):
			s.signIn(srv, w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/":
			s.page(srv, w, r)
		default:
			srv.ServeHTTP(w, r)
		}
	})
}

func forbidden(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	writeJSON(w, http.StatusForbidden, map[string]any{"error": "This request did not come from Freehand's own page.",
		"code": "forbidden"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (s *Service) call(srv *server.Server, w http.ResponseWriter, r *http.Request) {
	if !srv.Allowed(r, true) {
		forbidden(w)
		return
	}
	var in struct {
		Method string            `json:"method"`
		Args   []json.RawMessage `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, server.BodyMax)).Decode(&in); err != nil || in.Method == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "A call names its method."})
		return
	}
	s.mu.Lock()
	c := s.caller
	s.mu.Unlock()
	if c == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "The window is not ready."})
		return
	}
	out, err := c(in.Method, in.Args)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": out})
}

func (s *Service) events(srv *server.Server, w http.ResponseWriter, r *http.Request) {
	if !srv.Allowed(r, false) {
		forbidden(w)
		return
	}
	c := make(chan []byte, 16)
	s.mu.Lock()
	s.subs[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, c)
		s.mu.Unlock()
	}()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	write := func(line string) bool {
		_, err := io.WriteString(w, line)
		if flusher != nil {
			flusher.Flush()
		}
		return err == nil
	}
	if !write(": open\n\n") {
		return
	}
	ping := time.NewTicker(server.PingEvery)
	defer ping.Stop()
	for {
		select {
		case raw := <-c:
			if !write("data: " + string(raw) + "\n\n") {
				return
			}
		case <-ping.C:
			if !write(": ping\n\n") {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// signIn is the server's sign-in by token, landing on the page with a step of
// the page's own: the window comes from another site (the AssetServer's start
// page), and a SameSite=Strict cookie set within a cross-site navigation is not
// sent on its redirect.
func (s *Service) signIn(srv *server.Server, w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, r)
	to := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") {
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	w.Header()["Set-Cookie"] = rec.Header()["Set-Cookie"]
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	fmt.Fprintf(w, `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=%s"></head><body></body></html>`,
		html.EscapeString(to))
}

// page is the server's page with the bridge first in <head>, allowed by its
// hash in the page's policy.
func (s *Service) page(srv *server.Server, w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, r)
	h := w.Header()
	for k, v := range rec.Header() {
		h[k] = v
	}
	body := rec.Body.Bytes()
	if rec.Code == http.StatusOK && strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		var csp string
		body, csp = s.inject(body, rec.Header().Get("Content-Security-Policy"))
		h.Set("Content-Security-Policy", csp)
		h.Del("Content-Length")
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(body)
}

func (s *Service) inject(page []byte, csp string) ([]byte, string) {
	sum := sha256.Sum256([]byte(s.bridge))
	csp = "script-src 'self' 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " + csp
	if i := bytes.Index(page, []byte("<head>")); i >= 0 {
		at := i + len("<head>")
		page = append(page[:at:at], append([]byte("<script>"+s.bridge+"</script>"), page[at:]...)...)
	}
	return page, csp
}
