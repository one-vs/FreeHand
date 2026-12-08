// Package tool implements the bash tool: it runs one shell command with a
// timeout, streams its output to a file and returns the text the model sees.
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/proc"
)

const (
	// DefaultTimeoutS is the bash timeout when neither the call nor the
	// configuration sets one.
	DefaultTimeoutS = 120
	// MaxTimeoutS is the largest accepted timeout.
	MaxTimeoutS = 86400
	// DefaultMaxChars is the default tool_output_max_chars.
	DefaultMaxChars = 40000
	// DefaultWorkdir is the working directory when none is configured.
	DefaultWorkdir = "/app"

	readWhole = 4_000_000
	readPart  = 2_000_000
)

// OutPath returns the file a call's full output is written to:
// dir/tNNN_cK.txt for turn NNN and call K.
func OutPath(dir string, turn, k int) string {
	return filepath.Join(dir, fmt.Sprintf("t%03d_c%d.txt", turn, k))
}

// BashRequest describes one bash tool call.
type BashRequest struct {
	// Command is the shell script, run with "bash -lc" (or pwsh -Command).
	Command string
	// Timeout is the call's timeout_s as decoded from JSON (number or
	// numeric string); nil means DefaultTimeoutS (or ConfigTimeoutS).
	Timeout any
	// ConfigTimeoutS is the configured bash_timeout_s; 0 means unset.
	ConfigTimeoutS float64
	// Workdir is the working directory, created if missing; empty means
	// DefaultWorkdir.
	Workdir string
	// OutFile receives "$ command\n" followed by the combined output.
	OutFile string
	// Env is the base environment; nil means os.Environ().
	Env []string
	// EnvPolicy filters Env; nil keeps it whole.
	EnvPolicy *EnvPolicy
	// SessionDir is exported to the command as FREEHAND_SESSION.
	SessionDir string
	// MaxChars is tool_output_max_chars; 0 means DefaultMaxChars, negative
	// disables truncation.
	MaxChars int
	// PreBash, if set, runs before the command; a non-empty result blocks
	// the command and is reported as the reason.
	PreBash func(ctx context.Context, command string) string
	// PostBash, if set, runs after the command finished.
	PostBash func(ctx context.Context, command string, exitCode int, dur time.Duration)
	// Shell overrides the located shell.
	Shell *proc.Shell
	// ShellName selects the shell when Shell is nil: "" or "bash" (the
	// default) or "pwsh".
	ShellName string
	// Filter turns the output into the shown text; nil means
	// Chain{Clean{}, Middle{MaxChars}}.
	Filter OutputFilter
}

// KilledExitCode is the exit code recorded for a command killed on timeout or cancel.
const KilledExitCode = -9

// BashResult is the outcome of a bash call.
type BashResult struct {
	// Text is what the model sees.
	Text string
	// Ran reports whether the command was started at all.
	Ran      bool
	ExitCode int
	Killed   bool
	Duration time.Duration
	// Chars is the length in characters of the output read back, before
	// middle truncation.
	Chars   int
	OutFile string
}

// Bash runs req.Command. Invalid arguments, a blocking hook or a missing
// shell are reported in Result.Text with Ran false and a nil error. When ctx
// is cancelled the command's whole process tree is killed and ctx.Err() is
// returned; the output is not shown. When the timeout fires the tree is
// killed and the result says so.
func Bash(ctx context.Context, req BashRequest) (BashResult, error) {
	timeout, msg := parseTimeout(req.Timeout, req.ConfigTimeoutS)
	if msg != "" {
		return BashResult{Text: msg}, nil
	}
	cwd := req.Workdir
	if cwd == "" {
		cwd = DefaultWorkdir
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return BashResult{}, err
	}
	var sh proc.Shell
	if req.Shell != nil {
		sh = *req.Shell
	} else {
		s, err := proc.FindShellNamed(req.ShellName)
		if err != nil {
			return BashResult{Text: "bash: " + err.Error() + "; the command was not run"}, nil
		}
		sh = s
	}
	env := req.Env
	if env == nil {
		env = os.Environ()
	}
	env = FilterEnv(env, req.EnvPolicy)
	env = SetEnv(env, "FREEHAND_SESSION", sh.HostPath(req.SessionDir))
	if sh.Kind == proc.KindWSL {
		env = SetEnv(env, "WSLENV", appendWSLENV(env, "FREEHAND_SESSION"))
	}
	if req.PreBash != nil {
		if blocked := req.PreBash(ctx, req.Command); blocked != "" {
			return BashResult{Text: "bash: blocked by hook: " + blocked}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return BashResult{}, err
	}

	t1 := time.Now()
	code, killed, err := runToFile(ctx, sh, req.Command, cwd, env, req.OutFile, timeout)
	if err != nil {
		return BashResult{}, err
	}
	if killed || ctx.Err() != nil {
		// A killed command reports the SIGKILL status on every platform.
		code = KilledExitCode
	}
	if err := ctx.Err(); err != nil {
		return BashResult{Ran: true, ExitCode: code, Killed: true, OutFile: req.OutFile}, err
	}
	dur := time.Since(t1)
	if req.PostBash != nil {
		req.PostBash(ctx, req.Command, code, dur)
	}

	text, err := readOutput(req.OutFile)
	if err != nil {
		return BashResult{}, err
	}
	text = strings.TrimPrefix(text, "$ "+req.Command+"\n")
	filter := req.Filter
	if filter == nil {
		limit := req.MaxChars
		if limit == 0 {
			limit = DefaultMaxChars
		}
		filter = Chain{Clean{}, Middle{MaxChars: limit}}
	}
	shown := filter.Filter(ctx, text, req.OutFile)
	var tail string
	if killed {
		tail = fmt.Sprintf("[killed after %ds timeout]", timeout)
	} else {
		tail = fmt.Sprintf("[exit %d, %.1fs]", code, dur.Seconds())
	}
	out := tail
	if strings.TrimSpace(shown) != "" {
		out = strings.TrimRight(shown, "\n") + "\n" + tail
	}
	return BashResult{
		Text: out, Ran: true, ExitCode: code, Killed: killed, Duration: dur,
		Chars: runeLen(text), OutFile: req.OutFile,
	}, nil
}

func runToFile(ctx context.Context, sh proc.Shell, command, cwd string, env []string, outFile string, timeout int) (int, bool, error) {
	f, err := os.Create(outFile)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	if _, err := f.WriteString("$ " + command + "\n"); err != nil {
		return 0, false, err
	}
	argv := sh.Argv("-lc", command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = f
	// cmd.Stdin stays nil: the command reads from the null device.
	tctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	code, killed, err := proc.Run(tctx, cmd)
	if err != nil {
		return 0, false, err
	}
	return code, killed, nil
}

// readOutput reads the output file whole when it is at most 4,000,000
// bytes, otherwise its first and last 2,000,000 bytes around a marker.
func readOutput(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := st.Size()
	if size <= readWhole {
		b, err := io.ReadAll(f)
		return decodeReplace(b), err
	}
	marker := fmt.Sprintf("\n…[%d bytes omitted here; full output: %s]…\n", size-readWhole, path)
	buf := make([]byte, 2*readPart+len(marker))
	if _, err := io.ReadFull(f, buf[:readPart]); err != nil {
		return "", err
	}
	copy(buf[readPart:], marker)
	if _, err := f.ReadAt(buf[readPart+len(marker):], size-readPart); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return decodeReplace(buf), nil
}

// parseTimeout validates timeout_s and returns whole seconds, or the
// message shown to the model when it is invalid.
func parseTimeout(raw any, configured float64) (int, string) {
	if raw == nil {
		if configured != 0 {
			raw = configured
		} else {
			raw = float64(DefaultTimeoutS)
		}
	}
	f, ok := toFloat(raw)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		js, _ := json.Marshal(raw)
		s := string(js)
		if len(s) > 200 {
			s = s[:200]
		}
		return 0, fmt.Sprintf("bash: timeout_s must be a number of seconds, got %s; the command was not run", s)
	}
	t := math.Trunc(f)
	if t < 1 || t > MaxTimeoutS {
		return 0, "bash: timeout_s must be between 1 and 86400 seconds, got " + strconv.FormatFloat(t, 'f', 0, 64) + "; the command was not run"
	}
	return int(t), ""
}

func appendWSLENV(env []string, name string) string {
	for _, kv := range env {
		if k, v := splitEnv(kv); strings.EqualFold(k, "WSLENV") && v != "" {
			return v + ":" + name
		}
	}
	return name
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }
