package main

import (
	"context"
	"runtime"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/tool"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/proc"
)

// shellRows reports each shell freehand can run commands in, with a hint for
// the missing ones, and the shell the configuration selects. Only a missing
// selected shell is a failure.
func (a *app) shellRows(row func(passed *bool, label, detail string), cfg *config.Doc) {
	yes, no := true, false
	if runtime.GOOS == "windows" {
		for _, c := range []struct {
			label string
			find  func() (proc.Shell, error)
			hint  string
		}{
			{"bash (Git Bash)", proc.FindGitBash, "not found — install Git for Windows (https://git-scm.com) for bash and git"},
			{"WSL", proc.FindWSL, "not found — `wsl --install` gives a Linux bash"},
			{"pwsh", proc.FindPwsh, "not found — install PowerShell 7 (`winget install Microsoft.PowerShell`)"},
			{"powershell", proc.FindPowerShell, `not found — Windows PowerShell 5.1 is part of Windows; check %SystemRoot%\System32\WindowsPowerShell`},
		} {
			if sh, err := c.find(); err == nil {
				row(&yes, c.label, sh.Path)
			} else {
				row(nil, c.label, c.hint)
			}
		}
	}
	name := ""
	if cfg != nil {
		name = strings.ToLower(strings.TrimSpace(cfg.String("shell")))
	}
	sel := name
	if sel == "" {
		sel = "auto"
	}
	if sh, err := proc.FindShellNamed(name); err == nil {
		row(&yes, "shell", sh.Path+" ("+sh.Kind.Label()+`; "shell": "`+sel+`")`)
	} else {
		row(&no, "shell", err.Error()+` ("shell": "`+sel+`")`)
	}
}

// executorRow reports the executor the configuration selects; for wsl it
// starts it, which checks WSL, the sandbox host and bwrap.
func (a *app) executorRow(row func(passed *bool, label, detail string), cfg *config.Doc) {
	yes, no := true, false
	if cfg == nil {
		return
	}
	cfg = workspaceConfig(cfg) // the executor keys of config.json, which a new session's config lacks
	ex, err := agent.NewExecutor(cfg)
	if err != nil {
		row(&no, "executor", err.Error())
		return
	}
	if ex == nil {
		row(&yes, "executor", `local ("executor": "local")`)
		return
	}
	wd := cfg.String("workdir")
	if wd == "" {
		wd = a.cwd
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := ex.Start(ctx, tool.SessionEnv{Workdir: wd}); err != nil {
		row(&no, "executor", `wsl: `+err.Error())
		return
	}
	defer ex.Close()
	row(&yes, "executor", "wsl: "+ex.Describe().Note)
}
