package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/session"
)

// A session being deleted is not opened again by a request that comes while
// it is closed and moved to the trash.
func TestADeletedSessionIsNotOpenedAgainWhileItIsBeingDeleted(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	trust(t, c.cwd)
	for i := range 20 {
		_, made := c.request("/api/sessions", map[string]any{})
		sid, _ := made["id"].(string)
		if sid == "" {
			t.Fatalf("round %d: no session: %v", i, made)
		}
		if _, err := c.srv.Session(sid); err != nil {
			t.Fatal(err)
		}
		var done atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				_, _ = c.srv.Session(sid)
			}
		}()
		_, err := c.srv.sessionPost(sid, "delete", map[string]any{})
		done.Store(true)
		wg.Wait()
		if err != nil {
			t.Fatalf("round %d: delete: %v", i, err)
		}
		c.srv.mu.Lock()
		reopened := c.srv.sessions[sid]
		c.srv.mu.Unlock()
		if reopened != nil {
			reopened.Close()
			t.Fatalf("round %d: the deleted session is open again", i)
		}
		if _, err := os.Stat(filepath.Join(session.Dir(), sid)); err == nil {
			t.Fatalf("round %d: the session's folder is still there", i)
		}
	}
}

// The session's image_max_bytes is the largest image a message may carry.
func TestAMessageImageIsLimitedByTheSessionsImageMaxBytes(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "Seen."})
	over := config.NewDoc()
	_ = over.Set("image_max_bytes", 10)
	d, err := session.Create(c.cwd, session.CreateOptions{Interactive: true, Overrides: over})
	if err != nil {
		t.Fatal(err)
	}
	image := map[string]any{"name": "a.png", "data": base64.StdEncoding.EncodeToString(make([]byte, 20))}
	_, err = c.srv.sessionPost(filepath.Base(d), "message", map[string]any{"text": "look", "images": []any{image}})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("a 20-byte image with image_max_bytes 10: %v", err)
	}
}

// The Advanced settings get the model a new session of each provider starts
// with, the hint of their model field.
func TestTheAdvancedSettingsGetTheDefaultModelOfEachProvider(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	st, out := c.request("/api/workbench/advanced", nil)
	defaults, _ := out["defaults"].(map[string]any)
	models, _ := defaults["models"].(map[string]any)
	if st != 200 || models == nil {
		t.Fatalf("advanced: %d %v", st, out)
	}
	for provider, model := range session.DefaultModels {
		want := any(model)
		if model == "" {
			want = nil
		}
		if got, ok := models[provider]; !ok || got != want {
			t.Errorf("%s: %v, want %v", provider, got, want)
		}
	}
}

// Pinning a session and naming it at the same moment keeps both.
func TestPinningAndNamingASessionAtOnceKeepsBoth(t *testing.T) {
	tmpHome(t)
	d, err := session.Create(t.TempDir(), session.CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		_ = setFlag(d, "pinned", false)
		title := fmt.Sprintf("title %d", i)
		var wg sync.WaitGroup
		var errPin, errTitle error
		wg.Add(2)
		go func() { defer wg.Done(); errPin = setFlag(d, "pinned", true) }()
		go func() { defer wg.Done(); errTitle = session.SetTitle(d, title) }()
		wg.Wait()
		if errPin != nil || errTitle != nil {
			t.Fatalf("round %d: %v, %v", i, errPin, errTitle)
		}
		info, _ := session.ReadInfo(d)
		if !info.Raw.Get("pinned").Bool() || info.Raw.Get("title").String() != title {
			t.Fatalf("round %d: pinned %v, title %q", i, info.Raw.Get("pinned").Bool(), info.Raw.Get("title").String())
		}
	}
}
