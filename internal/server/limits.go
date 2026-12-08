package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
)

// How much of a plan is left, for the services that can say. A reader returns the
// same shape whatever is behind it:
//
//	{"state": "ok", "plan": "plus", "source": "Codex CLI",
//	 "windows": [{"id": "primary", "minutes": 300, "used_percent": 4.0, "resets_at": 1796487151}]}
//
// or a state that says why there is nothing ("missing", "signed_out", "error") with
// a detail. Nothing is estimated: a service without a reader has no row.
//
// ChatGPT: the sign-in's own token cannot read the plan's limits, but the Codex CLI
// can, through its app server (account/rateLimits/read).

const (
	codexTimeout   = 15 * time.Second
	installTimeout = 300 * time.Second
	limitsCacheS   = 60.0
	codexInstall   = "npm install -g @openai/codex"
	codexLogin     = "codex login"
)

var (
	limitsMu    sync.Mutex
	limitsCache = map[string]limitsHit{}
)

type limitsHit struct {
	at    float64
	value map[string]any
}

// findCodex finds the Codex CLI on PATH or where npm puts global programs (a server
// started from the desktop has the short PATH of a graphical session).
func findCodex() string {
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	userHome, _ := os.UserHomeDir()
	places := []string{filepath.Join(userHome, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"}
	if node, err := exec.LookPath("node"); err == nil {
		if real, err := filepath.EvalSymlinks(node); err == nil {
			node = real
		}
		places = append([]string{filepath.Dir(node)}, places...)
	}
	for _, p := range places {
		if isProgram(filepath.Join(p, "codex")) {
			return filepath.Join(p, "codex")
		}
	}
	return ""
}

func findNpm() string {
	if p, err := exec.LookPath("npm"); err == nil {
		return p
	}
	if node, err := exec.LookPath("node"); err == nil {
		if real, err := filepath.EvalSymlinks(node); err == nil {
			node = real
		}
		if beside := filepath.Join(filepath.Dir(node), "npm"); isProgram(beside) {
			return beside
		}
	}
	return ""
}

func lastLines(text string, n, limit int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if r := []rune(out); len(r) > limit {
		out = string(r[:limit])
	}
	return out
}

// installCodex installs the Codex CLI with npm. The command is fixed: nothing the
// page sends becomes part of it.
func installCodex() map[string]any {
	npm := findNpm()
	if npm == "" {
		return map[string]any{"ok": false, "detail": "npm was not found. Install Node.js first, then try again."}
	}
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, npm, strings.Fields(codexInstall)[1:]...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return map[string]any{"ok": false, "detail": "The installation did not finish in time."}
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return map[string]any{"ok": false, "detail": clipRunes(err.Error(), 300)}
	}
	text := strings.TrimSpace(stderr.String())
	if text == "" {
		text = stdout.String()
	}
	return map[string]any{"ok": err == nil && findCodex() != "", "detail": lastLines(text, 6, 600)}
}

type rpcCall struct {
	method string
	params any
}

// codexRPC runs an app server over standard input and output (a JSON object a line)
// and returns the reply to each call.
func codexRPC(command []string, calls []rpcCall, timeout time.Duration) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	enc := json.NewEncoder(stdin)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	reply := func(want int) (map[string]any, error) {
		for sc.Scan() {
			var data map[string]any
			if json.Unmarshal(sc.Bytes(), &data) != nil {
				continue
			}
			if id, ok := data["id"].(float64); ok && int(id) == want {
				return data, nil
			}
		}
		return nil, errors.New("the app server closed before it answered")
	}
	if err := enc.Encode(map[string]any{"id": 0, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "freehand", "title": "Freehand", "version": agent.Version}}}); err != nil {
		return nil, err
	}
	if _, err := reply(0); err != nil {
		return nil, err
	}
	if err := enc.Encode(map[string]any{"method": "initialized"}); err != nil {
		return nil, err
	}
	var out []map[string]any
	for n, c := range calls {
		msg := map[string]any{"id": n + 1, "method": c.method}
		if c.params != nil {
			msg["params"] = c.params
		}
		if err := enc.Encode(msg); err != nil {
			return nil, err
		}
		r, err := reply(n + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func codexWindows(snapshot map[string]any) []any {
	windows := []any{}
	for _, key := range []string{"primary", "secondary"} {
		w, ok := snapshot[key].(map[string]any)
		if !ok {
			continue
		}
		used, ok := w["usedPercent"].(float64)
		if !ok {
			continue
		}
		var minutes, resets any
		if m, ok := w["windowDurationMins"].(float64); ok && m > 0 {
			minutes = int64(m)
		}
		if r, ok := w["resetsAt"].(float64); ok && r > 0 {
			resets = r
		}
		windows = append(windows, map[string]any{"id": key, "used_percent": max(0.0, min(100.0, used)),
			"minutes": minutes, "resets_at": resets})
	}
	return windows
}

func withBase(base map[string]any, more map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range more {
		out[k] = v
	}
	return out
}

// chatgptLimits is the ChatGPT plan's limits as the Codex CLI reports them.
func chatgptLimits() map[string]any {
	// "service" is the name a session on this plan is given: how the page pairs the two
	base := map[string]any{"source": "Codex CLI", "manage": auth.UsageURL, "service": "ChatGPT plan"}
	codex := findCodex()
	if codex == "" {
		return withBase(base, map[string]any{"state": "missing", "install": codexInstall, "login": codexLogin,
			"can_install": findNpm() != ""})
	}
	// account/read first: it refreshes a token that has expired since Codex was last used
	got, err := codexRPC([]string{codex, "app-server"}, []rpcCall{
		{"account/read", map[string]any{"refreshToken": true}}, {"account/rateLimits/read", nil}}, codexTimeout)
	if err != nil {
		return withBase(base, map[string]any{"state": "error", "detail": clipRunes(err.Error(), 200)})
	}
	limits := got[1]
	if e, has := limits["error"]; has {
		message := ""
		if em, ok := e.(map[string]any); ok && em["message"] != nil {
			message = pyStr(em["message"])
		}
		low := strings.ToLower(message)
		signedOut := false
		for _, w := range []string{"401", "unauthorized", "not logged in", "auth"} {
			signedOut = signedOut || strings.Contains(low, w)
		}
		state := "error"
		if signedOut {
			state = "signed_out"
		}
		detail := ""
		if message != "" {
			detail = clipRunes(strings.SplitN(message, "\n", 2)[0], 200)
		}
		return withBase(base, map[string]any{"state": state, "login": codexLogin, "detail": detail})
	}
	result, _ := limits["result"].(map[string]any)
	var snapshot map[string]any
	if by, ok := result["rateLimitsByLimitId"].(map[string]any); ok {
		snapshot, _ = by["codex"].(map[string]any)
	}
	if len(snapshot) == 0 {
		snapshot, _ = result["rateLimits"].(map[string]any)
	}
	windows := codexWindows(snapshot)
	if len(windows) == 0 {
		return withBase(base, map[string]any{"state": "error", "detail": "Codex returned no limits for this account."})
	}
	plan := ""
	if snapshot["planType"] != nil && snapshot["planType"] != "" {
		plan = pyStr(snapshot["planType"])
	}
	return withBase(base, map[string]any{"state": "ok", "plan": plan, "windows": windows})
}

var limitReaders = map[string]func() map[string]any{"chatgpt": chatgptLimits}

var limitInstallers = map[string]func() map[string]any{"chatgpt": installCodex}

// installLimits installs the program that reports service's limits, then forgets
// what was read before it was there.
func installLimits(service string) map[string]any {
	installer, ok := limitInstallers[service]
	if !ok {
		return map[string]any{"ok": false, "detail": "Nothing to install for this service."}
	}
	result := installer()
	limitsMu.Lock()
	delete(limitsCache, service)
	limitsMu.Unlock()
	return result
}

// readLimits is one service's limits, or nil when nothing can report them; cached
// for a minute unless fresh.
func readLimits(service string, fresh bool) map[string]any {
	reader, ok := limitReaders[service]
	if !ok {
		return nil
	}
	now := float64(time.Now().UnixNano()) / 1e9
	limitsMu.Lock()
	hit, ok := limitsCache[service]
	limitsMu.Unlock()
	if ok && !fresh && now-hit.at < limitsCacheS {
		return hit.value
	}
	value := withBase(reader(), map[string]any{"checked": now})
	limitsMu.Lock()
	limitsCache[service] = limitsHit{now, value}
	limitsMu.Unlock()
	return value
}

// limitsRows is a row per present credential whose service can report its limits.
func limitsRows(fresh bool) map[string]any {
	rows := []any{}
	acct, _ := auth.NewStore().Active()
	if acct != nil && acct.RefreshToken != "" {
		if found := readLimits("chatgpt", fresh); found != nil {
			rows = append(rows, withBase(found, map[string]any{"id": "chatgpt", "name": "ChatGPT"}))
		}
	}
	return map[string]any{"items": rows}
}

func orNil(v any) any {
	if !truthy(v) {
		return ""
	}
	return v
}

func isProgram(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
