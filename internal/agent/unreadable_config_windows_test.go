//go:build windows

package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A config.json held by another handle past the wait of home.ReadFile stops the
// first Start and Run before any model call, and is the same file once the
// handle is closed; held again once settings are loaded, it keeps them.
func TestUnreadableConfigHeldByAnotherHandle(t *testing.T) {
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("hello", 10) }}
	a, session := unstartedSession(t, e, false)
	l := guardCalls(a)
	p := filepath.Join(session, "config.json")
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	release := holdExclusive(t, p)
	checkUnreadableConfig(t, a, e, l)
	release()
	if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
		t.Errorf("config.json changed: %q %v", got, err)
	}

	if _, err := a.Start(); err != nil || a.cfg.String("model") != "fake" {
		t.Fatalf("Start with config.json free: %v, model %q", err, a.cfg.String("model"))
	}
	release = holdExclusive(t, p)
	checkLoadedSettingsKept(t, a)
	release()
	if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
		t.Errorf("config.json changed: %q %v", got, err)
	}
}
