package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/tidwall/gjson"
)

// Limits bound what the server takes on, so that a burst of work waits or is
// refused instead of growing without end.
type Limits struct {
	// Body is the largest request body; a larger one gets 413.
	Body int64
	// Subscribers is how many event streams one session may have open; one
	// more gets 429.
	Subscribers int
	// Turns is how many turns run at once across every session; a turn past it
	// waits for a free place, or with TurnsRefuse its message is refused.
	Turns       int
	TurnsRefuse bool
	// Queue is how many messages may wait for one session while its model works.
	Queue int
	// BodyRead is how long reading one request body may take.
	BodyRead time.Duration
	// Idle is how long a kept-alive connection may sit unused.
	Idle time.Duration
	// EventWrite is how long writing one event to a stream may take; a page
	// that stops reading is cut off and reconnects with Last-Event-ID.
	EventWrite time.Duration
	// SessionIdle is how long an open session may go unused before it is
	// closed (see CloseIdle); 0 keeps sessions open until they are deleted.
	SessionIdle time.Duration
}

// DefaultLimits are the bounds without settings.
func DefaultLimits() Limits {
	return Limits{Body: BodyMax, Subscribers: 32, Turns: 16, Queue: 64, BodyRead: 2 * time.Minute,
		Idle: 2 * time.Minute, EventWrite: 30 * time.Second, SessionIdle: DefaultSessionIdle}
}

// LimitsFrom reads the bounds from the settings: max_body_mb,
// max_subscribers, max_parallel_turns, parallel_turns_full ("wait" or
// "refuse"), max_queued_messages and session_idle_close_min (0: never); a
// missing or unusable key keeps its default.
func LimitsFrom(d *config.Doc) Limits {
	l := DefaultLimits()
	if d == nil {
		return l
	}
	positive := func(key string) (int64, bool) {
		r := d.Get(key)
		if n := r.Int(); r.Exists() && n > 0 {
			return n, true
		}
		return 0, false
	}
	if n, ok := positive("max_body_mb"); ok {
		l.Body = n * 1_000_000
	}
	if n, ok := positive("max_subscribers"); ok {
		l.Subscribers = int(n)
	}
	if n, ok := positive("max_parallel_turns"); ok {
		l.Turns = int(n)
	}
	if n, ok := positive("max_queued_messages"); ok {
		l.Queue = int(n)
	}
	l.TurnsRefuse = d.String("parallel_turns_full") == "refuse"
	if r := d.Get("session_idle_close_min"); r.Exists() && r.Float() >= 0 && (r.Type == gjson.Number) {
		l.SessionIdle = time.Duration(r.Float() * float64(time.Minute))
	}
	return l
}

// NewLogger is the server's journal: one JSON object per line on w, from level
// ("debug", "info", "warn" or "error"; anything else is "info") up.
func NewLogger(w io.Writer, level string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv}))
}

// logger is the journal, never nil.
func (s *Server) logger() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// gate is the bound on turns shared by every session of the server.
func (s *Server) turnGate() *control.Gate {
	s.gateOnce.Do(func() { s.gate = control.NewGate(s.Limits.Turns, s.Limits.TurnsRefuse) })
	return s.gate
}

// HTTPServer is the http.Server to serve h (the server itself when nil) with:
// time limits on headers, bodies (per request, see body) and idle connections,
// and the journal for its own errors.
func (s *Server) HTTPServer(h http.Handler) *http.Server {
	if h == nil {
		h = s
	}
	if s.Log != nil {
		control.Log = s.Log // panics recovered in sessions go to the same journal
	}
	return &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: s.Limits.Idle,
		ErrorLog: slog.NewLogLogger(s.logger().Handler(), slog.LevelDebug)}
}

// ShutdownTimeout is how long stopping may take before what is left is cut.
const ShutdownTimeout = 5 * time.Second

// Shutdown stops hs (when set) and the server: no new requests are taken,
// every session is closed at once (running turns are stopped, their commands
// killed with their whole tree, transcripts saved, sandbox hosts closed),
// which also ends every event stream, and the requests still running are
// waited for until ctx is done, then cut.
func (s *Server) Shutdown(ctx context.Context, hs *http.Server) error {
	t0 := time.Now()
	s.closing.Store(true)
	shut := make(chan error, 1)
	if hs != nil {
		go func() { shut <- hs.Shutdown(ctx) }()
	} else {
		shut <- nil
	}
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	var err error
	select {
	case <-closed:
	case <-ctx.Done():
		err = errors.New("the sessions did not close in time")
	}
	if serr := <-shut; serr != nil && hs != nil {
		_ = hs.Close()
		if err == nil {
			err = serr
		}
	}
	s.logger().Info("stopped", "elapsed_ms", time.Since(t0).Milliseconds(), "error", errString(err))
	return err
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- health and the journal -------------------------------------------------------------------------------- //

// health is GET /api/health: what runs and what it costs.
func (s *Server) health() map[string]any {
	s.mu.Lock()
	open := make([]*control.Session, 0, len(s.sessions))
	for _, c := range s.sessions {
		open = append(open, c)
	}
	s.mu.Unlock()
	busy, subs := 0, 0
	for _, c := range open {
		if c.Busy() {
			busy++
		}
		subs += c.Events.Subscribers()
	}
	out := map[string]any{"version": agent.Version, "build": s.Build, "pid": os.Getpid(),
		"uptime_s": time.Since(time.Unix(0, int64(s.started*1e9))).Seconds(), "sessions": len(open),
		"turns": busy, "subscribers": subs, "goroutines": runtime.NumGoroutine(), "closing": s.closing.Load()}
	s.mu.Lock()
	out["sessions_closed_idle"] = s.open.closed
	s.mu.Unlock()
	g := s.turnGate()
	out["turns_max"], out["turns_waiting"] = g.Size(), g.Waiting()
	if rss, err := proc.RSS(); err == nil {
		out["rss_bytes"] = rss
	}
	if n, err := proc.Handles(); err == nil {
		out["handles"] = n
	}
	return out
}

// recorder keeps the status of a reply for the journal; it passes flushes and
// deadlines through to the connection.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// serve is ServeHTTP with a recovered panic answered by 500, and one line in
// the journal per request: method, path (never the query, which may carry the
// token), status and time; no header is written down.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, route func(http.ResponseWriter, *http.Request)) {
	t0 := time.Now()
	rec := &recorder{ResponseWriter: w}
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			s.logger().Error("panic recovered", "method", r.Method, "path", r.URL.Path, "panic", fmt.Sprint(v),
				"stack", string(debug.Stack()))
			if rec.status == 0 {
				writeJSON(rec, http.StatusInternalServerError, map[string]any{"code": "error",
					"error": "Something went wrong in Freehand's local service. Try again; if it happens again, " +
						"Service health in Settings has diagnostics to copy.", "detail": clip(fmt.Sprint(v), 2000)})
			}
		}
		level := slog.LevelDebug
		if rec.status >= 500 {
			level = slog.LevelWarn
		}
		s.logger().Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "ms", time.Since(t0).Milliseconds())
	}()
	route(rec, r)
}

// GCThreshold is how many bytes of trash, traces, command output and old logs
// automatic GC lets pile up: settings key gc_threshold_mb (0 turns it off).
func GCThreshold(d *config.Doc) int64 {
	const def = 2048
	if d == nil {
		return def * 1_000_000
	}
	r := d.Get("gc_threshold_mb")
	if !r.Exists() {
		return def * 1_000_000
	}
	return r.Int() * 1_000_000
}

// MaintainEvery is how often Maintain checks the disk.
var MaintainEvery = time.Hour

// Maintain runs automatic GC now and every MaintainEvery, and closes idle
// sessions (Limits.SessionIdle), until stop is closed.
func (s *Server) Maintain(stop <-chan struct{}) {
	go s.closeIdleLoop(stop)
	for {
		limit := GCThreshold(config.LoadSettings())
		if rep, ran := home.AutoGC(limit); ran {
			s.logger().Info("disk cleaned", "removed", len(rep.Removed), "freed_bytes", rep.Freed, "threshold_bytes", limit)
		}
		select {
		case <-stop:
			return
		case <-time.After(MaintainEvery):
		}
	}
}
