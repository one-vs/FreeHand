// Package controltest is a fake Chat Completions engine for tests of sessions
// driven through internal/control and internal/server.
package controltest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
)

// Step is one scripted reply: a bash call when Command is set, else Text.
type Step struct {
	Command string
	Text    string
	// Hold, when set, delays the reply until it is closed (or the request ends).
	Hold chan struct{}
}

// Engine streams scripted replies; a request past the script gets "(no more)".
type Engine struct {
	Script []Step
	// Discard keeps only the number of requests (Count), not their bodies.
	Discard bool
	// Cycle repeats the script: request n gets Script[n % len(Script)].
	Cycle  bool
	srv    *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	count  int
}

// Count is the number of requests so far.
func (e *Engine) Count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.count
}

// Start serves e and points the settings in $FREEHAND_HOME at it (with automatic
// titles off: a title is one more model call).
func (e *Engine) Start() error {
	e.srv = httptest.NewServer(e)
	return config.UpdateSettings(func(d *config.Doc) error {
		for k, v := range map[string]any{"provider": config.ProviderChat, "api_base": e.srv.URL + "/v1",
			"model": "fake", "api_key_env": nil, "session_titles": "off"} {
			if err := d.Set(k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close stops the server.
func (e *Engine) Close() { e.srv.CloseClientConnections(); e.srv.Close() }

// Requests is the request bodies so far.
func (e *Engine) Requests() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.bodies...)
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	n := e.count
	e.count++
	if !e.Discard {
		e.bodies = append(e.bodies, body)
	}
	e.mu.Unlock()
	step := Step{Text: "(no more)"}
	if n < len(e.Script) {
		step = e.Script[n]
	} else if e.Cycle && len(e.Script) > 0 {
		step = e.Script[n%len(e.Script)]
	}
	if step.Hold != nil {
		select {
		case <-step.Hold:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta any, finish any) {
		raw, _ := json.Marshal(map[string]any{"model": "fake", "choices": []any{map[string]any{"index": 0,
			"delta": delta, "finish_reason": finish}}})
		fmt.Fprintf(w, "data: %s\n\n", raw)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if step.Command != "" {
		args, _ := json.Marshal(map[string]string{"command": step.Command, "description": "Run a command"})
		chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0,
			"id": fmt.Sprintf("call_%d", n), "type": "function",
			"function": map[string]any{"name": "bash", "arguments": string(args)}}}}, nil)
		chunk(map[string]any{}, "tool_calls")
	} else {
		half := len(step.Text) / 2
		chunk(map[string]any{"role": "assistant", "content": step.Text[:half]}, nil)
		time.Sleep(10 * time.Millisecond)
		chunk(map[string]any{"content": step.Text[half:]}, nil)
		chunk(map[string]any{}, "stop")
	}
	usage, _ := json.Marshal(map[string]any{"model": "fake", "choices": []any{},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 5}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", usage)
}
