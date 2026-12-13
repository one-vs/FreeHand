package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/one-vs/freehand-go/internal/provider"
)

// callLog records every model call a guardedProvider was asked to make.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

// guardedProvider is a real provider whose Call is recorded (format, api_base,
// model) and refused, so no call leaves the test, whichever provider it is.
type guardedProvider struct {
	provider.Provider
	log *callLog
}

func (p guardedProvider) Call(_ context.Context, req *provider.Request, _ func(provider.Event)) (*provider.Response, error) {
	p.log.mu.Lock()
	p.log.calls = append(p.log.calls, fmt.Sprintf("%s %s %s", p.Format(), req.Config.String("api_base"),
		req.Config.String("model")))
	p.log.mu.Unlock()
	return nil, errors.New("the test makes no model call")
}

// guardCalls makes every provider of a a guardedProvider and returns its log.
func guardCalls(a *Agent) *callLog {
	l := &callLog{}
	a.NewProvider = func(format string) (provider.Provider, error) {
		p, err := provider.New(format)
		if err != nil {
			return nil, err
		}
		return guardedProvider{Provider: p, log: l}, nil
	}
	return l
}

// checkUnreadableConfig starts a and runs it while its config.json cannot be
// read and no settings are loaded yet: both fail naming config.json, and no
// provider is asked for anything.
func checkUnreadableConfig(t *testing.T, a *Agent, e *engine, l *callLog) {
	t.Helper()
	_, err := a.Start()
	if err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Errorf("Start: %v, want an error naming config.json", err)
	}
	t.Logf("Start: %v", err)
	code, err := a.Run(context.Background())
	if code != 1 || err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Errorf("Run: %d %v, want 1 and an error naming config.json", code, err)
	}
	if calls := l.list(); len(calls) != 0 {
		t.Errorf("model calls: %q", calls)
	}
	if n := len(e.requests()); n != 0 {
		t.Errorf("%d requests went to the configured provider", n)
	}
}

// checkLoadedSettingsKept starts a, whose settings are loaded, while its
// config.json cannot be read: the start goes on with the loaded settings and a
// note names config.json.
func checkLoadedSettingsKept(t *testing.T, a *Agent) {
	t.Helper()
	before := len(a.notes)
	if _, err := a.Start(); err != nil {
		t.Fatalf("Start with loaded settings: %v", err)
	}
	if m := a.cfg.String("model"); m != "fake" {
		t.Errorf("model %q after the unread config.json, want the loaded fake", m)
	}
	if note := strings.Join(a.notes[before:], "\n"); !strings.Contains(note, "config.json") {
		t.Errorf("notes %q", note)
	}
}

// A config.json that is there but cannot be read (here a directory of that
// name, unreadable as a file on every system) stops the first Start and Run
// before any model call, and is left as it is; once settings are loaded, an
// unreadable config.json keeps them.
func TestUnreadableConfigStopsFirstStart(t *testing.T) {
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("hello", 10) }}
	a, session := unstartedSession(t, e, false)
	l := guardCalls(a)
	p := filepath.Join(session, "config.json")
	saved, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	toDirectory := func() {
		t.Helper()
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "keep.txt"), []byte("left as it is\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	toDirectory()
	checkUnreadableConfig(t, a, e, l)
	if got, err := os.ReadFile(filepath.Join(p, "keep.txt")); err != nil || string(got) != "left as it is\n" {
		t.Errorf("config.json changed: %q %v", got, err)
	}
	if entries, err := os.ReadDir(p); err != nil || len(entries) != 1 {
		t.Errorf("config.json holds %d entries, %v", len(entries), err)
	}

	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(); err != nil || a.cfg.String("model") != "fake" {
		t.Fatalf("Start with config.json back: %v, model %q", err, a.cfg.String("model"))
	}
	toDirectory()
	checkLoadedSettingsKept(t, a)
	if got, err := os.ReadFile(filepath.Join(p, "keep.txt")); err != nil || !bytes.Equal(got, []byte("left as it is\n")) {
		t.Errorf("config.json changed: %q %v", got, err)
	}
}
