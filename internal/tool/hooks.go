package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/proc"
)

// Hook events.
const (
	EventSessionStart = "on_session_start"
	EventPreBash      = "pre_bash"
	EventPostBash     = "post_bash"
	EventPostTurn     = "post_turn"
)

const (
	defaultHookTimeoutS = 15.0
	maxHookTimeoutS     = 120.0
)

// Hook is one configured hook command.
type Hook struct {
	Command  string
	TimeoutS float64
}

// ParseHooks normalizes the decoded JSON value configured for one event: a
// string, an object {"command", "timeout_s"} or a list of those. Timeouts
// default to 15 s and are clamped to 1..120 s; invalid entries are skipped.
func ParseHooks(v any) []Hook {
	var entries []any
	switch x := v.(type) {
	case string, map[string]any:
		entries = []any{x}
	case []any:
		entries = x
	default:
		return nil
	}
	var out []Hook
	for _, e := range entries {
		switch x := e.(type) {
		case string:
			if c := strings.TrimSpace(x); c != "" {
				out = append(out, Hook{Command: c, TimeoutS: defaultHookTimeoutS})
			}
		case map[string]any:
			c, _ := x["command"].(string)
			if c = strings.TrimSpace(c); c == "" {
				continue
			}
			t := defaultHookTimeoutS
			if raw, ok := x["timeout_s"]; ok {
				if f, ok := toFloat(raw); ok && !math.IsNaN(f) {
					t = max(1, min(f, maxHookTimeoutS))
				}
			}
			out = append(out, Hook{Command: c, TimeoutS: t})
		}
	}
	return out
}

// Field is one key of a hook event payload; payload keys keep their order.
type Field struct {
	Key   string
	Value any
}

func encodePayload(event string, payload []Field) []byte {
	var b bytes.Buffer
	b.WriteString(`{"event": `)
	writeJSON(&b, event)
	for _, f := range payload {
		b.WriteString(", ")
		writeJSON(&b, f.Key)
		b.WriteString(": ")
		writeJSON(&b, f.Value)
	}
	b.WriteString("}\n")
	return b.Bytes()
}

func writeJSON(b *bytes.Buffer, v any) {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	b.Truncate(b.Len() - 1) // Encode appends a newline
}

// RunHooks runs hooks for event in order, each with a JSON object
// {"event": event, ...payload} on stdin, in cwd when it is a directory. When
// blocking, the first hook that fails stops the chain and its reason is
// returned: its stderr, else its stdout (at most 1000 characters), else its
// exit status. Non-blocking hooks never report failure. Background processes
// a hook starts keep running after it exits; on timeout the hook's whole
// process tree is killed.
func RunHooks(ctx context.Context, hooks []Hook, event string, payload []Field, cwd string, blocking bool) string {
	if len(hooks) == 0 {
		return ""
	}
	body := encodePayload(event, payload)
	for _, h := range hooks {
		reason, failed := runHook(ctx, h, body, cwd)
		if blocking && failed {
			return reason
		}
	}
	return ""
}

func runHook(ctx context.Context, h Hook, body []byte, cwd string) (string, bool) {
	argv, err := hookArgv(h.Command)
	if err != nil {
		return fmt.Sprintf("hook could not run (%v)", err), true
	}
	// Files, not pipes: a background process started by the hook would keep
	// a pipe open long after the hook itself exited.
	stdin, err1 := tempWith(body)
	stdout, err2 := tempWith(nil)
	stderr, err3 := tempWith(nil)
	for _, f := range []*os.File{stdin, stdout, stderr} {
		if f != nil {
			defer closeRemove(f)
		}
	}
	for _, e := range []error{err1, err2, err3} {
		if e != nil {
			return fmt.Sprintf("hook could not run (%v)", e), true
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if st, err := os.Stat(cwd); cwd != "" && err == nil && st.IsDir() {
		cmd.Dir = cwd
	}
	tctx, cancel := context.WithTimeout(ctx, time.Duration(h.TimeoutS*float64(time.Second)))
	defer cancel()
	code, killed, err := proc.Run(tctx, cmd)
	if err != nil {
		return fmt.Sprintf("hook could not run (%v)", err), true
	}
	if killed {
		return "hook timed out after " + strconv.FormatFloat(h.TimeoutS, 'g', -1, 64) + "s", true
	}
	if code == 0 {
		return "", false
	}
	for _, f := range []*os.File{stderr, stdout} {
		if text := readReason(f); text != "" {
			return text, true
		}
	}
	return fmt.Sprintf("hook exited with status %d", code), true
}

func hookArgv(command string) ([]string, error) {
	sh, err := proc.FindShell()
	if err != nil {
		return nil, err
	}
	if sh.Kind == proc.KindPOSIX {
		return []string{"/bin/sh", "-c", command}, nil
	}
	return sh.Argv("-c", command), nil
}

func tempWith(data []byte) (*os.File, error) {
	f, err := os.CreateTemp("", "freehand-hook-*")
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			closeRemove(f)
			return nil, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			closeRemove(f)
			return nil, err
		}
	}
	return f, nil
}

func closeRemove(f *os.File) {
	f.Close()
	os.Remove(f.Name())
}

func readReason(f *os.File) string {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ""
	}
	buf := make([]byte, 64*1024)
	n, _ := io.ReadFull(f, buf)
	text := strings.TrimSpace(decodeReplace(buf[:n]))
	if utf8.RuneCountInString(text) > 1000 {
		text = text[:byteOffset(text, 1000)]
	}
	return text
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}
