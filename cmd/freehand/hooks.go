package main

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/tool"
)

// hooksFor is the person's hooks for event (config.json "hooks"; never a
// repository's).
func hooksFor(event string) []tool.Hook {
	raw := config.LoadSettings().GetPath(config.Path("hooks", event))
	if !raw.Exists() {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(raw.Raw), &v) != nil {
		return nil
	}
	return tool.ParseHooks(v)
}

func runHookEvent(event string, payload []tool.Field, cwd string, blocking bool) string {
	hooks := hooksFor(event)
	if len(hooks) == 0 {
		return ""
	}
	return tool.RunHooks(context.Background(), hooks, event, payload, cwd, blocking)
}

// attachHooks wires the person's pre_bash and post_bash hooks onto ag and runs
// on_session_start.
func (a *app) attachHooks(ag *agent.Agent, d string) {
	sid := filepath.Base(d)
	cwd := workdirFromConfig(d, a.cwd)
	ag.PreBash = func(ctx context.Context, command string) string {
		return tool.RunHooks(ctx, hooksFor("pre_bash"), "pre_bash",
			[]tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd}, {Key: "command", Value: command}}, cwd, true)
	}
	ag.PostBash = func(ctx context.Context, command string, exitCode int, dur time.Duration) {
		runHookEvent("post_bash", []tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd},
			{Key: "command", Value: command}, {Key: "exit_code", Value: exitCode},
			{Key: "duration_s", Value: math.Round(dur.Seconds()*1000) / 1000}}, cwd, false)
	}
	runHookEvent("on_session_start", []tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd}}, cwd, false)
}

func workdirFromConfig(d, def string) string {
	cfg, _, err := config.LoadSessionConfig(filepath.Join(d, "config.json"))
	if err == nil {
		if w := cfg.Get("workdir").String(); w != "" {
			return w
		}
	}
	return def
}
