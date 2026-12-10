package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/server"
)

// webStartTimeout is how long --background waits for a new server to answer.
const webStartTimeout = 45 * time.Second

// webIdle is how long a background server with nothing running and no page
// open lives on.
func webIdle() time.Duration {
	if f, err := strconv.ParseFloat(os.Getenv("FREEHAND_WEB_IDLE_S"), 64); err == nil && f > 0 {
		return time.Duration(f * float64(time.Second))
	}
	return 600 * time.Second
}

var (
	buildOnce sync.Once
	buildID   string
)

// webBuild identifies this installation's code: it changes with the program,
// unlike the version number.
func webBuild() string {
	if b := os.Getenv("FREEHAND_WEB_BUILD"); b != "" {
		return b
	}
	buildOnce.Do(func() {
		h := sha256.New()
		if exe, err := os.Executable(); err == nil {
			if f, err := os.Open(exe); err == nil {
				_, _ = io.Copy(h, f)
				f.Close()
			}
		}
		buildID = hex.EncodeToString(h.Sum(nil))[:16]
	})
	return buildID
}

// webState is ~/.freehand/web.json: where the background server answers.
type webState struct {
	URL     string  `json:"url"`
	Token   string  `json:"token"`
	PID     int     `json:"pid"`
	Build   string  `json:"build"`
	Version string  `json:"version"`
	Started float64 `json:"started"`
}

func readWebState() *webState {
	raw, err := home.ReadFile(home.WebPath())
	if err != nil {
		return nil
	}
	var st webState
	if json.Unmarshal(raw, &st) != nil || st.URL == "" || st.Token == "" {
		return nil
	}
	return &st
}

// webCall asks the server of st: GET with body nil, else POST.
func webCall(st *webState, path string, body any, timeout time.Duration) (int, map[string]any, error) {
	base, _, _ := strings.Cut(st.URL, "/?")
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		raw, _ := json.Marshal(body)
		method, rd = http.MethodPost, bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+st.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out := map[string]any{}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &out); err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, out, nil
}

// webPing is the running server's answer, or nil when nothing answers there.
func webPing(st *webState) map[string]any {
	code, out, err := webCall(st, "/api/ping", nil, 3*time.Second)
	if err != nil || code != http.StatusOK {
		return nil
	}
	return out
}

func (a *app) cmdWeb(p *args) int {
	if p.flag("daemon") {
		return a.webDaemon()
	}
	if p.flag("background") {
		out, err := webEnsure(a.cwd)
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		raw, _ := json.Marshal(out)
		a.printf("%s", raw)
		return 0
	}
	srv, l, err := webListen(a.cwd, p.int("port"))
	if err != nil {
		a.errorf("Could not listen on 127.0.0.1:%d (%v).", p.int("port"), err)
		return 1
	}
	url := srv.Address()
	if p.flag("json") {
		raw, _ := json.Marshal(map[string]string{"url": url, "version": agent.Version})
		a.printf("%s", raw)
	} else {
		a.printf("Freehand %s is at %s\nIt answers this machine only, and only someone with this address. "+
			"Ctrl-C stops it.", agent.Version, url)
		if !p.flag("no_open") {
			_ = auth.OpenBrowser(url)
		}
	}
	srv.Log = webLogger(a.stderr)
	hs := srv.HTTPServer(nil)
	maintain := make(chan struct{})
	defer close(maintain)
	go srv.Maintain(maintain)
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	interrupts := a.interrupts
	if interrupts == nil {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		defer signal.Stop(stop)
		interrupts = stop
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-interrupts:
		case <-term:
		}
		webShutdown(srv, hs)
	}()
	srv.Log.Info("started", "port", srv.Port(), "pid", os.Getpid(), "version", agent.Version)
	if err := hs.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		srv.Close()
		a.errorf("%v", err)
		return 1
	}
	<-stopped
	return 0
}

func webListen(cwd string, port int) (*server.Server, net.Listener, error) {
	srv, err := server.New(cwd)
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		srv.Close()
		return nil, nil, err
	}
	srv.SetPort(l.Addr().(*net.TCPAddr).Port)
	return srv, l, nil
}

// webDaemon runs as the background server: it says where in web.json
// (readable by this account only) and ends once idle.
func (a *app) webDaemon() int {
	srv, l, err := webListen(a.cwd, 0)
	if err != nil {
		a.errorf("%v", err)
		return 1
	}
	srv.Build = webBuild()
	st := webState{URL: srv.Address(), Token: srv.Token, PID: os.Getpid(), Build: srv.Build,
		Version: agent.Version, Started: float64(time.Now().UnixNano()) / 1e9}
	raw, _ := json.Marshal(st)
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		a.errorf("%v", err)
		return 1
	}
	if err := home.WriteSecret(home.WebPath(), raw); err != nil {
		a.errorf("%v", err)
		return 1
	}
	srv.Log = webLogger(a.stderr)
	hs := srv.HTTPServer(nil)
	maintain := make(chan struct{})
	defer close(maintain)
	go srv.Maintain(maintain)
	var once sync.Once
	stopped := make(chan struct{})
	stop := func() {
		once.Do(func() {
			go func() {
				defer close(stopped)
				webShutdown(srv, hs)
			}()
		})
	}
	srv.OnShutdown = stop
	idle := webIdle()
	done := make(chan struct{})
	go func() {
		tick := min(30*time.Second, idle/4)
		for {
			select {
			case <-done:
				return
			case <-time.After(tick):
			}
			if srv.IdleFor() >= idle {
				stop()
				return
			}
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sig:
			stop()
		case <-done:
		}
	}()
	srv.Log.Info("started", "port", srv.Port(), "pid", os.Getpid(), "version", agent.Version, "daemon", true)
	err = hs.Serve(l)
	close(done)
	signal.Stop(sig)
	if errors.Is(err, http.ErrServerClosed) {
		<-stopped // every session closed, so every transcript is left complete
	} else {
		srv.Close()
	}
	if cur := readWebState(); cur != nil && cur.PID == os.Getpid() {
		_ = os.Remove(home.WebPath())
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.errorf("%v", err)
		return 1
	}
	return 0
}

// webEnsure is the address of a background server of this build, started
// when there is none: {"url", "version", "reused", "stale"}; stale when an
// older build is kept because something runs in it.
func webEnsure(cwd string) (map[string]any, error) {
	build := webBuild()
	if st := readWebState(); st != nil {
		if answer := webPing(st); answer != nil {
			if answer["build"] == build {
				return map[string]any{"url": st.URL, "version": agent.Version, "reused": true, "stale": false}, nil
			}
			if answer["busy"] == true {
				return map[string]any{"url": st.URL, "version": answer["version"], "reused": true, "stale": true}, nil
			}
			code, _, err := webCall(st, "/api/shutdown", map[string]any{}, 3*time.Second)
			if err == nil && code == http.StatusConflict {
				// a task started after the ping: keep that server rather than start a second one
				return map[string]any{"url": st.URL, "version": answer["version"], "reused": true, "stale": true}, nil
			}
			for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && webPing(st) != nil; {
				time.Sleep(100 * time.Millisecond)
			}
		}
	}
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		return nil, err
	}
	logPath := home.Path("web.log")
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 5_000_000 {
		_ = os.Rename(logPath, home.Path("web.log.1"))
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		log.Close()
		return nil, err
	}
	cmd := exec.Command(exe, "web", "--daemon")
	cmd.Dir, cmd.Stdout, cmd.Stderr = cwd, log, log
	detach(cmd) // its own session: it outlives the program that started it
	err = cmd.Start()
	log.Close()
	if err != nil {
		return nil, err
	}
	_ = cmd.Process.Release()
	for end := time.Now().Add(webStartTimeout); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if st := readWebState(); st != nil && st.Build == build && webPing(st) != nil {
			return map[string]any{"url": st.URL, "version": agent.Version, "reused": false, "stale": false}, nil
		}
	}
	detail := ""
	if raw, err := os.ReadFile(logPath); err == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) > 5 {
			lines = lines[len(lines)-5:]
		}
		if len(lines) > 0 && lines[0] != "" {
			detail = ": " + strings.Join(lines, " | ")
		}
	}
	return nil, fmt.Errorf("the background server did not start; see %s%s", filepath.Clean(logPath), detail)
}

// webLogger is the server's journal on w, at the level the settings name
// (log_level; info without one).
func webLogger(w io.Writer) *slog.Logger {
	return server.NewLogger(w, config.LoadSettings().String("log_level"))
}

// webShutdown stops the server within server.ShutdownTimeout.
func webShutdown(srv *server.Server, hs *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), server.ShutdownTimeout)
	defer cancel()
	_ = srv.Shutdown(ctx, hs)
}
