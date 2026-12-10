package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/tidwall/gjson"
)

// VGNote is the fixed note of the vg workspace.
const VGNote = "The working directory is a Virtual Git draft, not a git repository: git commands fail there, " +
	"and you do not commit, branch or push. Edit the files in place; the harness hands the draft in when you finish."

// Defaults of the vg workspace.
const (
	DefaultVGBin     = "vg"
	DefaultVGLease   = 1800
	DefaultVGTimeout = 9 * time.Minute
)

// vgDraftsScript prints the directory drafts go to when none is configured:
// $PW_WORK, else $VG_SCRATCH_DIR/work, else ~/vg-work. It runs behind the
// wrapper, where these variables are set.
const vgDraftsScript = `if [ -n "$PW_WORK" ]; then printf '%s\n' "$PW_WORK"; ` +
	`elif [ -n "$VG_SCRATCH_DIR" ]; then printf '%s\n' "$VG_SCRATCH_DIR/work"; ` +
	`else printf '%s\n' "$HOME/vg-work"; fi`

// Exit codes of `vg task next`.
const (
	vgExitNoWork   = 4 // no task became ready in time
	vgExitFinished = 6 // the goal is finished or cancelled
	vgExitHeld     = 7 // the named task is held by another worker or closed
)

// vgSubmitDone starts the `next` line of a submission whose checks passed.
const vgSubmitDone = "submitted; all checks passed"

// vgChecksFailed starts the `next` line of a submission whose checks failed.
const vgChecksFailed = "checks failed:"

// errStaleLease is the error code of a submission under a lost lease.
const errStaleLease = "STALE_LEASE"

// VG leases Virtual Git tasks and works in their drafts through the `vg`
// command line tool. Every call is one command line run by Exec, prefixed by
// the wrapper Run (for example `vg-pult run`) that supplies the tool's
// environment and token; the harness neither reads nor passes that
// environment. VG runs no git command.
type VG struct {
	// Exec runs the vg command lines, outside any sandbox; it must be started.
	Exec tool.Executor
	// Run is the wrapper command put before the tool, for example
	// ["vg-pult", "run"]; empty runs the tool directly.
	Run []string
	// Bin is the tool (default "vg").
	Bin string
	// Addr is the task address used when a Task names none.
	Addr string
	// Goal (project/goal) lets `vg task next` pick any ready task of the goal
	// when neither the Task nor Addr names one.
	Goal string
	// Lease is the lease in seconds (default DefaultVGLease).
	Lease int
	// Timeout bounds waiting for a task (default DefaultVGTimeout).
	Timeout time.Duration
	// Drafts is the directory, as Exec sees it, that holds the drafts; a
	// leading ~/ is the home directory there. Empty asks the wrapper's
	// environment (see vgDraftsScript).
	Drafts string
	// SessionEnv names the variable the wrapper reads to tell agents apart;
	// when set, every call of one task carries the same 12-character value
	// in it, so the lease and the submission come from one subject.
	SessionEnv string
	// RunID names the run's subdirectory of Drafts.
	RunID string
	// HostPath maps a directory as Exec sees it to the host; nil keeps it.
	HostPath func(string) string
	// Secrets are values never let out of a vg call's output (default: the
	// values of this process's variables named like a token or a key).
	Secrets []string
	// Log, when set, receives one line per call (the command and its exit
	// code, secrets removed).
	Log func(string)

	once    sync.Once
	secrets []string
}

var _ Workspace = (*VG)(nil)

// Kind is KindVG.
func (v *VG) Kind() string { return KindVG }

// Note is VGNote.
func (v *VG) Note() string { return VGNote }

// call is one finished vg command.
type call struct {
	exit int
	doc  gjson.Result // the JSON document the tool printed; Type Null when none
	text string       // the whole output, secrets removed
}

// Open leases the task (`vg task next`) and opens its draft (`vg draft open`)
// from the lease's base. Exit codes 4 and 6 are ErrNothing, 7 ErrHeld.
func (v *VG) Open(ctx context.Context, t Task) (Handle, error) {
	addr := strings.TrimSpace(t.Addr)
	if addr == "" {
		addr = strings.TrimSpace(v.Addr)
	}
	args := []string{"task", "next"}
	switch {
	case addr != "":
		args = append(args, "--addr", addr)
	case v.Goal != "":
		args = append(args, "--goal", v.Goal)
	}
	lease := v.Lease
	if lease <= 0 {
		lease = DefaultVGLease
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = DefaultVGTimeout
	}
	args = append(args, "--lease", strconv.Itoa(lease), "--timeout", timeout.String())
	h := Handle{Label: addr, Session: v.session(Name(t))}
	c, err := v.call(ctx, h.Session, args...)
	if err != nil {
		return h, err
	}
	switch c.exit {
	case 0:
	case vgExitNoWork, vgExitFinished:
		return h, fmt.Errorf("%w: %s", ErrNothing, idleText(c))
	case vgExitHeld:
		return h, fmt.Errorf("%w: %s", ErrHeld, idleText(c))
	default:
		return h, c.err("task next")
	}
	if !c.doc.Get("work").Bool() {
		return h, fmt.Errorf("%w: %s", ErrNothing, idleText(c))
	}
	h.Addr = c.doc.Get("addr").String()
	if h.Addr == "" {
		h.Addr = addr
	}
	h.Label = h.Addr
	h.Generation = c.doc.Get("generation").Int()
	h.Base = c.doc.Get("open.base").String()
	h.Title = c.doc.Get("title").String()
	h.Text = taskText(c.doc)
	if h.Base == "" || !c.doc.Get("generation").Exists() {
		return h, fmt.Errorf("vg task next: no generation or open.base in %s", clip(c.text, 400))
	}
	dir, err := v.draftDir(ctx, h.Session, Name(t))
	if err != nil {
		return h, err
	}
	c, err = v.callRaw(ctx, h.Session, "draft open", []string{"draft", "open", "--base", h.Base, "--dir"}, dir)
	if err != nil {
		return h, err
	}
	if c.exit != 0 {
		return h, c.err("draft open")
	}
	h.ExecDir = c.doc.Get("dir").String()
	if h.ExecDir == "" {
		return h, fmt.Errorf("vg draft open: no dir in %s", clip(c.text, 400))
	}
	h.Dir = h.ExecDir
	if v.HostPath != nil {
		h.Dir = v.HostPath(h.ExecDir)
	}
	return h, nil
}

// Submit hands the draft in (`vg task submit`) under the lease's generation.
func (v *VG) Submit(ctx context.Context, h Handle, r Result) (Outcome, error) {
	title := strings.TrimSpace(firstLine(r.Title))
	if title == "" {
		title = strings.TrimSpace(firstLine(h.Title))
	}
	if title == "" {
		title = "Work on " + h.Addr
	}
	result, _ := json.Marshal(map[string]string{"summary": clip(strings.TrimSpace(r.Summary), 1000)})
	c, err := v.call(ctx, h.Session, "task", "submit", "--addr", h.Addr, "--generation", strconv.FormatInt(h.Generation, 10),
		"--dir", h.ExecDir, "--title", clip(title, 120), "--result", string(result))
	if err != nil {
		return Outcome{}, err
	}
	if code := c.doc.Get("error.code").String(); code != "" {
		if code == errStaleLease {
			return Outcome{Kind: Stale, Next: code + ": " + c.doc.Get("error.message").String()}, nil
		}
		return Outcome{}, c.err("task submit")
	}
	o := Outcome{Next: c.doc.Get("next").String(), Revision: c.doc.Get("revision").String(),
		Relet: c.doc.Get("relet").Bool()}
	switch {
	case strings.HasPrefix(o.Next, vgSubmitDone):
		o.Kind = Done
		return o, nil
	case strings.HasPrefix(o.Next, vgChecksFailed):
		o.Kind = Fix
		o.Diagnostics = diagnostics(c.doc, o.Next)
		return o, nil
	case c.exit == 0 && c.doc.Get("completed").Bool():
		o.Kind = Done
		return o, nil
	}
	return o, c.err("task submit")
}

// Close keeps the draft: after a stale lease or failed checks the work stays
// where it is.
func (v *VG) Close(context.Context, Handle) error { return nil }

// Version is the output of `vg version` (the contract version), for doctor.
func (v *VG) Version(ctx context.Context) (string, error) {
	c, err := v.call(ctx, v.session(""), "version")
	if err != nil {
		return "", err
	}
	if c.exit != 0 {
		return "", c.err("version")
	}
	if cv := c.doc.Get("contract_version").String(); cv != "" {
		return cv, nil
	}
	return clip(strings.TrimSpace(c.text), 200), nil
}

// session is the value of SessionEnv for the task named name: 12 hex
// characters, distinct per run and task.
func (v *VG) session(name string) string {
	if v.SessionEnv == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(v.RunID + "/" + name))
	return hex.EncodeToString(sum[:6])
}

// draftDir is the draft directory of the task named name.
func (v *VG) draftDir(ctx context.Context, session, name string) (string, error) {
	d := strings.TrimRight(v.Drafts, "/")
	if d == "" {
		words := append(append([]string{}, v.Run...), "sh", "-c", vgDraftsScript)
		c, err := v.run(ctx, session, "drafts directory", quoteAll(words))
		if err != nil {
			return "", err
		}
		lines := strings.Split(strings.TrimSpace(c.text), "\n")
		d = strings.TrimRight(strings.TrimSpace(lines[len(lines)-1]), "/")
		if c.exit != 0 || !strings.HasPrefix(d, "/") {
			return "", fmt.Errorf("vg drafts directory: exit %d: %s", c.exit, clip(strings.TrimSpace(c.text), 400))
		}
	}
	if v.RunID != "" {
		d += "/" + v.RunID
	}
	return d + "/" + name, nil
}

// call runs the tool with args.
func (v *VG) call(ctx context.Context, session string, args ...string) (call, error) {
	return v.callRaw(ctx, session, strings.Join(args[:min(2, len(args))], " "), args, "")
}

// callRaw runs the tool with args and, when path is set, a last argument
// path in which a leading ~/ is the home directory of the shell.
func (v *VG) callRaw(ctx context.Context, session, what string, args []string, path string) (call, error) {
	bin := v.Bin
	if bin == "" {
		bin = DefaultVGBin
	}
	words := append(append(append([]string{}, v.Run...), bin), args...)
	line := quoteAll(words)
	if path != "" {
		line += " " + quotePath(path)
	}
	return v.run(ctx, session, what, line)
}

// run runs one command line, with the task's session value in SessionEnv.
func (v *VG) run(ctx context.Context, session, what, line string) (call, error) {
	if v.Exec == nil {
		return call{}, errors.New("vg: no executor to run the vg tool")
	}
	if v.SessionEnv != "" && session != "" {
		line = v.SessionEnv + "=" + quote(session) + " " + line
	}
	var out bytes.Buffer
	exit, killed, err := v.Exec.Exec(ctx, tool.ExecRequest{Command: line, Out: &out})
	text := v.scrub(out.String())
	if v.Log != nil {
		v.Log(fmt.Sprintf("vg %s: exit %d", what, exit))
	}
	if err != nil {
		return call{}, fmt.Errorf("vg %s: %v", what, v.scrub(err.Error()))
	}
	if killed {
		if ctx.Err() != nil {
			return call{}, ctx.Err()
		}
		return call{}, fmt.Errorf("vg %s: killed", what)
	}
	return call{exit: exit, doc: v.scrubDoc(lastDoc(text)), text: text}, nil
}

// scrubDoc is doc with known secret values removed from its decoded strings:
// a secret the tool printed with JSON escapes only shows once decoded.
func (v *VG) scrubDoc(doc gjson.Result) gjson.Result {
	if raw, changed := v.scrubJSON(doc); changed {
		return gjson.Parse(raw)
	}
	return doc
}

// scrubJSON is the JSON text of r with every decoded string (keys included)
// scrubbed, and whether any of them changed.
func (v *VG) scrubJSON(r gjson.Result) (string, bool) {
	switch {
	case r.Type == gjson.String:
		s := v.scrub(r.Str)
		if s == r.Str {
			return r.Raw, false
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		return strings.TrimSuffix(b.String(), "\n"), true
	case r.IsObject(), r.IsArray():
		var b strings.Builder
		obj, changed, first := r.IsObject(), false, true
		open, end := "[", "]"
		if obj {
			open, end = "{", "}"
		}
		b.WriteString(open)
		r.ForEach(func(k, x gjson.Result) bool {
			if !first {
				b.WriteByte(',')
			}
			first = false
			if obj {
				ks, c := v.scrubJSON(k)
				b.WriteString(ks + ":")
				changed = changed || c
			}
			xs, c := v.scrubJSON(x)
			b.WriteString(xs)
			changed = changed || c
			return true
		})
		b.WriteString(end)
		return b.String(), changed
	}
	return r.Raw, false
}

func (c call) err(what string) error {
	if code := c.doc.Get("error.code").String(); code != "" {
		return fmt.Errorf("vg %s: exit %d: %s: %s", what, c.exit, code, c.doc.Get("error.message").String())
	}
	if n := c.doc.Get("next").String(); n != "" {
		return fmt.Errorf("vg %s: exit %d: %s", what, c.exit, n)
	}
	return fmt.Errorf("vg %s: exit %d: %s", what, c.exit, clip(strings.TrimSpace(c.text), 600))
}

// lastDoc is the last line of out that is a JSON object: the tool prints its
// document as one line on stdout, which the executor mixes with stderr.
func lastDoc(out string) gjson.Result {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "{") && gjson.Valid(l) {
			return gjson.Parse(l)
		}
	}
	return gjson.Result{}
}

func idleText(c call) string {
	parts := []string{fmt.Sprintf("exit %d", c.exit)}
	for _, k := range []string{"reason", "state", "holder", "error.code", "error.message"} {
		if s := c.doc.Get(k).String(); s != "" {
			parts = append(parts, k+" "+s)
		}
	}
	return strings.Join(parts, ", ")
}

// taskText is the task statement a lease document carries: its title and
// criterion.
func taskText(doc gjson.Result) string {
	var b strings.Builder
	if t := doc.Get("title").String(); t != "" {
		b.WriteString(t + "\n")
	}
	if c := doc.Get("criterion"); c.Exists() {
		if c.Type == gjson.String {
			b.WriteString("\n" + c.String() + "\n")
		} else {
			b.WriteString("\nCriterion: " + c.Raw + "\n")
		}
	}
	return strings.TrimSpace(b.String())
}

// diagnostics is the text the model gets when the checks failed.
func diagnostics(doc gjson.Result, next string) string {
	var b strings.Builder
	b.WriteString("[harness] vg task submit: " + next + "\n")
	if bc := doc.Get("broken_consumers").Array(); len(bc) > 0 {
		names := make([]string, len(bc))
		for i, x := range bc {
			names[i] = x.String()
		}
		b.WriteString("Broken consumers: " + strings.Join(names, ", ") + "\n")
	}
	if ds := doc.Get("diagnostics").Array(); len(ds) > 0 {
		b.WriteString("Diagnostics:\n")
		for _, d := range ds {
			b.WriteString("- " + d.String() + "\n")
		}
	}
	if n := doc.Get("more").Int(); n > 0 {
		fmt.Fprintf(&b, "(%d more diagnostics)\n", n)
	}
	if r := doc.Get("repro").String(); r != "" {
		b.WriteString("Repro: " + r + "\n")
	}
	b.WriteString("Fix the files in the working directory. When you finish, the harness submits the draft again.")
	return b.String()
}

// scrub removes known secret values from s.
func (v *VG) scrub(s string) string {
	v.once.Do(func() {
		v.secrets = v.Secrets
		if v.secrets == nil {
			v.secrets = EnvSecrets(os.Environ())
		}
		// a secret that is part of a longer one must not be replaced first
		v.secrets = slices.Clone(v.secrets)
		slices.SortStableFunc(v.secrets, func(a, b string) int { return len(b) - len(a) })
	})
	for _, sec := range v.secrets {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, "[secret]")
		}
	}
	return s
}

var secretName = regexp.MustCompile(`(?i)(TOKEN|KEY)`)

// EnvSecrets are the values of the variables in env whose names contain
// TOKEN or KEY.
func EnvSecrets(env []string) []string {
	var out []string
	for _, kv := range env {
		k, val, ok := strings.Cut(kv, "=")
		if ok && val != "" && secretName.MatchString(k) {
			out = append(out, val)
		}
	}
	return out
}

// quoteAll joins words as POSIX shell words, each in single quotes when it
// needs any.
func quoteAll(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = quote(w)
	}
	return strings.Join(q, " ")
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

func quote(w string) string {
	if plainWord.MatchString(w) {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// quotePath quotes p, keeping a leading ~/ as the home directory.
func quotePath(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return `"$HOME"/` + quote(rest)
	}
	return quote(p)
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimPrefix(strings.TrimSpace(l), "# ")
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
