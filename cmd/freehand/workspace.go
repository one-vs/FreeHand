package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/tidwall/gjson"
)

// errVGLocalWindows: on Windows vg and its drafts live in WSL.
var errVGLocalWindows = errors.New(`the vg workspace on Windows runs through WSL: set "executor": "wsl" in config.json ` +
	`(vg, its wrapper and the drafts live in the WSL distribution)`)

// workspaceKind is the workspace the command line (flag) or the config
// (key "workspace") selects; "worktree" when neither does.
func workspaceKind(flag string, cfg *config.Doc) (string, error) {
	k := strings.ToLower(strings.TrimSpace(flag))
	if k == "" && cfg != nil {
		k = strings.ToLower(strings.TrimSpace(cfg.String("workspace")))
	}
	switch k {
	case "", workspace.KindWorktree:
		return workspace.KindWorktree, nil
	case workspace.KindVG:
		return workspace.KindVG, nil
	}
	return "", fmt.Errorf("unknown workspace %q: use worktree or vg", k)
}

// vgWords is the wrapper command of vg.run: a string split at spaces, or an
// array of words.
func vgWords(r gjson.Result) []string {
	if r.IsArray() {
		var out []string
		for _, w := range r.Array() {
			out = append(out, w.String())
		}
		return out
	}
	return strings.Fields(r.String())
}

// newVG builds the vg workspace from the config keys vg.*: the tool runs
// through a WSL executor outside the sandbox on Windows ("executor": "wsl"
// is required there) and through bash elsewhere. The returned func releases
// the executor.
func newVG(ctx context.Context, cfg *config.Doc, runID string) (*workspace.VG, func(), error) {
	v := &workspace.VG{
		Run:     vgWords(cfg.GetPath(config.Path("vg", "run"))),
		Bin:     cfg.GetPath(config.Path("vg", "bin")).String(),
		Addr:    cfg.GetPath(config.Path("vg", "addr")).String(),
		Goal:    cfg.GetPath(config.Path("vg", "goal")).String(),
		Lease:   int(cfg.GetPath(config.Path("vg", "lease")).Int()),
		Timeout: time.Duration(cfg.GetPath(config.Path("vg", "timeout_s")).Float() * float64(time.Second)),
		Drafts:  cfg.GetPath(config.Path("vg", "drafts")).String(),
		RunID:   runID,

		SessionEnv: cfg.GetPath(config.Path("vg", "session_env")).String(),
	}
	kind := strings.ToLower(strings.TrimSpace(cfg.String("executor")))
	if runtime.GOOS != "windows" {
		sh, err := proc.FindShellNamed("bash")
		if err != nil {
			return nil, nil, fmt.Errorf("vg workspace: %v", err)
		}
		v.Exec = &tool.Local{Shell: sh}
		return v, func() {}, nil
	}
	if kind != agent.ExecutorWSL {
		return nil, nil, errVGLocalWindows
	}
	w := &sandbox.WSL{Distro: cfg.GetPath(config.Path("wsl", "distro")).String(), NoSandbox: true,
		MaxParallel: int(cfg.GetPath(config.Path("wsl", "max_parallel")).Int())}
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := w.Start(sctx, tool.SessionEnv{Workdir: "/"}); err != nil {
		return nil, nil, fmt.Errorf("vg workspace: %v", err)
	}
	distro := w.Distro
	v.Exec = w
	v.HostPath = func(p string) string { return wslHostPath(distro, p) }
	return v, func() { _ = w.Close() }, nil
}

// wslHostPath is the Windows path of the path p inside distribution distro.
func wslHostPath(distro, p string) string {
	if !strings.HasPrefix(p, "/") {
		return p
	}
	return `\\wsl.localhost\` + distro + strings.ReplaceAll(p, "/", `\`)
}

// maxResubmits is vg.max_resubmits, workspace.DefaultMaxResubmits when unset.
func maxResubmits(cfg *config.Doc) int {
	r := cfg.GetPath(config.Path("vg", "max_resubmits"))
	if !r.Exists() || r.Type == gjson.Null {
		return workspace.DefaultMaxResubmits
	}
	if n := int(r.Int()); n > 0 {
		return n
	}
	return -1
}

// vgRun is the vg workspace of a headless run: the leased task and its draft.
type vgRun struct {
	ws  *workspace.VG
	h   workspace.Handle
	max int
}

// openVGRun leases the task of a new headless session d (vg.addr or any ready
// task of vg.goal), opens its draft and points the session's workdir at it.
// It returns the task statement the lease carries. ok is false when the
// agent must not start; rc is then the exit code.
func (a *app) openVGRun(ctx context.Context, d, task string) (text string, rc int, ok bool) {
	path := filepath.Join(d, "config.json")
	_, raw, err := config.LoadSessionConfig(path)
	if err != nil {
		a.errorf("%v", err)
		return "", 1, false
	}
	doc, err := config.ParseDoc(raw)
	if err != nil {
		a.errorf("%v", err)
		return "", 1, false
	}
	wcfg := workspaceConfig(doc)
	v, closeVG, err := newVG(ctx, wcfg, filepath.Base(d))
	if err != nil {
		a.errorf("%v", err)
		return "", 2, false
	}
	h, err := v.Open(ctx, workspace.Task{Title: firstWords(task)})
	switch {
	case errors.Is(err, workspace.ErrNothing):
		closeVG()
		a.errorf("vg: %v; the agent did not start.", err)
		return "", 0, false
	case errors.Is(err, workspace.ErrHeld):
		closeVG()
		a.errorf("vg: %v; the agent did not start.", err)
		return "", 1, false
	case err != nil:
		closeVG()
		a.errorf("%v", err)
		return "", 1, false
	}
	_ = doc.Set("workdir", h.Dir)
	setVGSession(doc, wcfg)
	if err := config.WriteSessionConfig(path, doc); err != nil {
		closeVG()
		a.errorf("%v", err)
		return "", 1, false
	}
	a.vg = &vgRun{ws: v, h: h, max: maxResubmits(wcfg)}
	a.vgClose = closeVG
	a.errorf("vg: leased %s (generation %d), draft %s", h.Addr, h.Generation, h.Dir)
	return h.Text, 0, true
}

// firstWords is the first line of s, at most 6 words, for a directory name.
func firstWords(s string) string {
	f := strings.Fields(firstLineOf(s))
	if len(f) > 6 {
		f = f[:6]
	}
	return strings.Join(f, " ")
}

func firstLineOf(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

// workspaceRow reports the workspace the configuration selects; for vg it
// runs `vg version` through the wrapper, which checks the tool, the wrapper
// and (on Windows) WSL.
func (a *app) workspaceRow(row func(passed *bool, label, detail string), cfg *config.Doc) {
	yes, no := true, false
	if cfg == nil {
		return
	}
	cfg = workspaceConfig(cfg)
	kind, err := workspaceKind("", cfg)
	if err != nil {
		row(&no, "workspace", err.Error())
		return
	}
	if kind == workspace.KindWorktree {
		row(&yes, "workspace", `worktree ("workspace": "worktree"; swarm: a git worktree and branch per agent)`)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	v, closeVG, err := newVG(ctx, cfg, "")
	if err != nil {
		row(&no, "workspace", "vg: "+err.Error())
		return
	}
	defer closeVG()
	wrapper := strings.Join(v.Run, " ")
	if wrapper == "" {
		wrapper = "none"
	}
	ver, err := v.Version(ctx)
	if err != nil {
		row(&no, "workspace", fmt.Sprintf("vg: wrapper %s: %v", wrapper, err))
		return
	}
	row(&yes, "workspace", fmt.Sprintf("vg: contract %s, wrapper %s", ver, wrapper))
}

// workspaceKeys are the settings the workspace is chosen and built from.
var workspaceKeys = []string{"workspace", "vg", "executor", "wsl"}

// workspaceConfig is cfg completed with the workspace keys of the user's
// settings (config.json) that cfg lacks: session configs carry only the
// keys a session runs with, and these are read before any session exists.
func workspaceConfig(cfg *config.Doc) *config.Doc {
	out := config.NewDoc()
	if cfg != nil {
		if d, err := config.ParseDoc(cfg.Bytes()); err == nil {
			out = d
		}
	}
	settings := config.LoadSettings()
	for _, k := range workspaceKeys {
		if r := settings.Get(k); r.Exists() && !out.Get(k).Exists() {
			_ = out.SetRaw(k, []byte(r.Raw))
		}
	}
	return out
}

// setVGSession records the vg workspace in a session config doc: the
// workspace, and the executor the agent needs in the draft.
func setVGSession(doc, wcfg *config.Doc) {
	_ = doc.Set("workspace", workspace.KindVG)
	setExecutor(doc, wcfg)
}

// setExecutor copies the executor keys of wcfg (executor, wsl) into a
// session config doc: they are not among the settings a new session takes.
func setExecutor(doc, wcfg *config.Doc) {
	for _, k := range []string{"executor", "wsl"} {
		if r := wcfg.Get(k); r.Exists() {
			_ = doc.SetRaw(k, []byte(r.Raw))
		}
	}
}
