package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/snapshots"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/one-vs/freehand-go/internal/usercommands"
	"github.com/tidwall/gjson"
)

// lineReader reads standard input a line at a time; it is also the reader of
// `-p -`.
type lineReader struct{ r *bufio.Reader }

func newLineReader(r io.Reader) *lineReader { return &lineReader{bufio.NewReader(r)} }

func (l *lineReader) Read(p []byte) (int, error) { return l.r.Read(p) }

// readLine is the next line without its end; io.EOF when there is none.
func (l *lineReader) readLine() (string, error) {
	s, err := l.r.ReadString('\n')
	if err != nil && s == "" {
		return "", err
	}
	return strings.TrimRight(s, "\r\n"), nil
}

// commandGroups are the line-mode commands as /help lists them.
var commandGroups = []struct {
	title string
	cmds  [][2]string
}{
	{"Conversation", [][2]string{
		{"/diff", "file changes since your last message (/diff all: since the first; /diff PATH: one file)"},
		{"/undo", "put the files back as they were before your last message"},
		{"/rewind", "go back to before one of your messages: the conversation, the files, or both (/rewind N)"},
		{"/copy", "show the model's last reply again (/copy 2: the one before it)"},
		{"/fork", "copy this conversation into a new session and go on there (also /branch)"},
		{"/context", "open the model's editable transcript in $EDITOR"},
		{"/export", "save this session as Markdown (/export notes.md)"},
	}},
	{"Session", [][2]string{
		{"/new", "start a new session in this directory"},
		{"/resume", "switch to an earlier session (/resume ID)"},
		{"/rename", "give this session a title"},
		{"/status", "model, credentials, context and cost of this session"},
		{"/quit", "leave (Ctrl-D also works)"},
	}},
	{"Model", [][2]string{
		{"/model", "switch the model"},
		{"/effort", "reasoning effort, among those the model takes"},
		{"/usage", "this session's tokens and cost"},
	}},
	{"Setup", [][2]string{
		{"/login", "sign in with ChatGPT, or save an API key (/login openai)"},
		{"/logout", "remove the ChatGPT sign-in or a saved API key"},
		{"/mcp", "your MCP servers and their tools"},
		{"/skills", "the skills a new session here is told about"},
		{"/thinking", "reasoning summaries (full interface only)"},
		{"/theme", "colours (full interface only)"},
		{"/vim", "vim keys (full interface only)"},
		{"/mouse", "mouse capture (full interface only)"},
		{"/help", "commands and keys"},
	}},
}

var aliases = map[string]string{"/exit": "/quit", "/clear": "/new", "/branch": "/fork"}

func replCommandNames() []string {
	var out []string
	for _, g := range commandGroups {
		for _, c := range g.cmds {
			out = append(out, c[0])
		}
	}
	return out
}

var slashName = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]*$`)

// repl is the line-mode interactive session.
type repl struct {
	a         *app
	cwd       string
	overrides *config.Doc
	dir       string
	ag        *agent.Agent
	snaps     *snapshots.Snapshots
	fresh     bool
	warned    bool
	r         *renderer

	mu            sync.Mutex
	cancel        func()
	lastInterrupt time.Time

	said   strings.Builder // reply text streamed since the last model call
	saidAt int
}

func (a *app) say(format string, v ...any) { fmt.Fprintf(a.stdout, format+"\n", v...) }

// ask reads a yes/no answer; no is the default.
func (r *repl) ask(question string) bool {
	fmt.Fprintf(r.a.stdout, "%s [y/N] ", question)
	line, _ := r.a.in.readLine()
	s := strings.ToLower(strings.TrimSpace(line))
	return s == "y" || s == "yes"
}

// choose reads a number from 1 to n; 0 when none was given.
func (r *repl) choose(prompt string, n int) int {
	fmt.Fprintf(r.a.stdout, "%s ", prompt)
	line, _ := r.a.in.readLine()
	k, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || k < 1 || k > n {
		return 0
	}
	return k
}

func (a *app) runInteractive(args *args, overrides *config.Doc, first string) int {
	r := &repl{a: a, cwd: a.cwd, overrides: overrides}
	var d string
	resumed := false
	if args.flag("cont") || args.has("resume") {
		d = r.pickSession(args.str("resume"), args.flag("cont"))
		resumed = d != ""
	}
	if d != "" && args.flag("fork") {
		before := filepath.Base(d)
		nd, err := session.Fork(d, nil, nil, -1)
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		d = nd
		a.errorf("Forked %s into %s.", before, filepath.Base(d))
	}
	if d == "" {
		if _, ok := session.Trust(a.cwd); !ok && a.terminal() {
			a.say("Do you trust the files in this folder?\n  %s\nIf you do, its AGENTS.md and project skills are loaded. "+
				"Either way, commands run with your permissions: Freehand has no sandbox.", session.ProjectKey(a.cwd))
			fmt.Fprint(a.stdout, "Trust this folder? [y/n] ")
			line, err := a.in.readLine()
			if err != nil {
				return 0
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes":
				_ = session.SetTrust(a.cwd, true)
			case "n", "no":
				_ = session.SetTrust(a.cwd, false)
			default:
				return 0
			}
		}
		var err error
		if d, err = session.Create(a.cwd, session.CreateOptions{Interactive: true, Overrides: overrides}); err != nil {
			a.errorf("%v", err)
			return 1
		}
	}
	if err := r.open(d); err != nil {
		a.errorf("%v", err)
		return 1
	}
	if resumed {
		kept, flags := splitBound(overrides)
		if len(flags) > 0 {
			a.errorf("Ignored for a resumed session: %s.", strings.Join(flags, ", "))
		}
		_ = r.ag.Config().Update(kept)
	}
	stop := r.watchInterrupts()
	defer stop()
	r.banner()
	if first != "" {
		if r.handle(first) {
			return r.goodbye()
		}
	}
	for {
		if a.terminal() {
			fmt.Fprint(a.stdout, "› ")
		}
		line, err := r.readMessage()
		if err != nil {
			r.mu.Lock()
			recent := time.Since(r.lastInterrupt) < time.Second
			r.mu.Unlock()
			if recent && a.terminal() {
				continue // a console read cut short by Ctrl-C
			}
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if r.handle(line) {
			break
		}
	}
	return r.goodbye()
}

// readMessage reads one message: a line, continued while it ends in "\".
func (r *repl) readMessage() (string, error) {
	var parts []string
	for {
		line, err := r.a.in.readLine()
		if err != nil {
			if len(parts) > 0 {
				return strings.Join(parts, "\n"), nil
			}
			return "", err
		}
		if strings.HasSuffix(line, "\\") {
			parts = append(parts, strings.TrimSuffix(line, "\\"))
			continue
		}
		parts = append(parts, line)
		return strings.Join(parts, "\n"), nil
	}
}

func (r *repl) watchInterrupts() func() {
	if r.a.interrupts == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-r.a.interrupts:
				r.mu.Lock()
				c := r.cancel
				r.lastInterrupt = time.Now()
				r.mu.Unlock()
				if c != nil {
					c()
				} else {
					fmt.Fprintln(r.a.stdout, "\n(Ctrl-D or /quit leaves)")
				}
			}
		}
	}()
	return func() { close(done) }
}

func (r *repl) pickSession(wanted string, latest bool) string {
	if wanted != "" {
		m := session.Matches(wanted)
		if len(m) != 1 {
			if len(m) == 0 {
				r.a.errorf("No single session matches '%s'.", wanted)
			} else {
				r.a.errorf("'%s' is ambiguous.", wanted)
			}
			return ""
		}
		return m[0]
	}
	found := session.ForCwd(r.cwd, true)
	if len(found) == 0 {
		r.a.errorf("No earlier session in this directory; starting a new one.")
		return ""
	}
	if latest || !r.a.terminal() {
		return found[0].Path
	}
	return r.pickFrom(found, "Resume which session? (number; Enter starts a new one)")
}

func (r *repl) pickFrom(found []session.Info, prompt string) string {
	for i, s := range found {
		if i >= 20 {
			break
		}
		r.a.say("  %2d  %s  %s  %s", i+1, s.Asked.Format("2006-01-02 15:04"), s.ID, session.Clip(orStr(s.Title, "(untitled)"), 60))
	}
	k := r.choose(prompt, min(len(found), 20))
	if k == 0 {
		return ""
	}
	return found[k-1].Path
}

func (r *repl) open(d string) error {
	ag, err := agent.New(d)
	if err != nil {
		return err
	}
	ag.LoginHint = "/login"
	r.r = &renderer{w: r.a.stdout}
	ag.Observer = r.observe
	r.a.attachHooks(ag, d)
	resumed, err := ag.Start()
	if err != nil {
		return err
	}
	// The executor starts with the session, so a broken WSL setup shows now
	// and not at the first command.
	if err := ag.StartExecutor(context.Background()); err != nil {
		return err
	}
	if r.ag != nil {
		_ = r.ag.Close()
	}
	r.dir, r.ag = d, ag
	r.fresh = !resumed || len(ag.Items()) == 0
	r.snaps = snapshots.New(d, workdirOf(ag, r.cwd))
	r.warned = false
	if r.snaps.Disabled == snapshots.NoGit || r.snaps.Disabled == snapshots.InDraft {
		r.a.say("%s", r.snaps.Disabled)
		r.warned = true
	}
	return nil
}

func (r *repl) observe(ev agent.Event) {
	switch ev.Kind {
	case "model_call":
		r.said.Reset()
		r.saidAt = len(r.ag.Items())
	case "stream":
		data := gjson.ParseBytes(ev.Data)
		if data.Get("event").String() == "response.output_text.delta" {
			r.said.WriteString(data.Get("data.delta").String())
		}
	}
	r.r.observe(ev)
}

func (r *repl) banner() {
	cfg := r.ag.Config()
	r.a.say("Freehand %s · %s · %s", Version, cfg.Get("model").String(), r.cwd)
	r.a.say("Type a message and press Enter. /help lists commands, !cmd runs a shell command, Ctrl-C stops the " +
		"model, Ctrl-D leaves.")
	if p := session.CredentialsProblem(cfg); p != "" {
		r.a.say("%s\n(/login sets it up from here.)", p)
	}
}

func (r *repl) goodbye() int {
	_ = r.ag.Close()
	m := metaOf(r.ag)
	parts := []string{"Session saved"}
	if m.Get("input_tokens").Int() > 0 {
		parts = append(parts, fmt.Sprintf("%s in · %s out", kfmt(m.Get("input_tokens").Float()),
			kfmt(m.Get("output_tokens").Float())))
	}
	parts = append(parts, fmt.Sprintf("freehand -c resumes it here (or --resume %s)", filepath.Base(r.dir)))
	r.a.say("%s", strings.Join(parts, " · "))
	return 0
}

func (r *repl) trusted() bool { return r.ag.Config().Get("project_instructions").Type != gjson.False }

// handle acts on one message or command; it reports whether to leave.
func (r *repl) handle(text string) bool {
	stripped := strings.TrimSpace(text)
	literal := text != "" && (text[0] == ' ' || text[0] == '\t')
	if !literal && strings.HasPrefix(stripped, "!") {
		r.shell(stripped)
		return false
	}
	cmd := ""
	if stripped != "" && !literal {
		cmd = strings.Fields(stripped)[0]
	}
	if to, ok := aliases[cmd]; ok {
		stripped = to + stripped[len(cmd):]
		cmd = to
	}
	if strings.HasPrefix(stripped, "/") && contains(replCommandNames(), cmd) {
		return r.command(stripped)
	}
	message := text
	if slashName.MatchString(cmd) {
		if exp, ok := usercommands.Expand(r.cwd, stripped, r.trusted(), replCommandNames()); ok {
			message = exp
		} else {
			r.a.say("No command %s.%s /help lists them; a space first sends it to the model.", cmd, nearest(cmd))
			return false
		}
	}
	if p := session.CredentialsProblem(r.ag.Config()); p != "" {
		r.a.say("%s\nUse /login, then send your message again.", p)
		return false
	}
	r.send(message)
	return false
}

func nearest(cmd string) string {
	best, bestD := "", 3
	for _, c := range replCommandNames() {
		if d := editDistance(cmd, c); d < bestD {
			best, bestD = c, d
		}
	}
	if best == "" {
		return ""
	}
	return " Did you mean " + best + "?"
}

func editDistance(a, b string) int {
	d := make([]int, len(b)+1)
	for j := range d {
		d[j] = j
	}
	for i := 1; i <= len(a); i++ {
		prev := d[0]
		d[0] = i
		for j := 1; j <= len(b); j++ {
			cur := d[j]
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[j] = min(d[j]+1, d[j-1]+1, prev+cost)
			prev = cur
		}
	}
	return d[len(b)]
}

// shell runs `!command` in the person's shell; the model gets the output with
// the next message. `!!command` only runs it.
func (r *repl) shell(text string) {
	share := !strings.HasPrefix(text, "!!")
	command := strings.TrimSpace(strings.TrimPrefix(text, "!"))
	if !share {
		command = strings.TrimSpace(text[2:])
	}
	if command == "" {
		return
	}
	var sh proc.Shell
	if s := r.ag.ResolvedShell(); s != nil {
		sh = *s
	} else if s, err := proc.FindAuto(); err == nil {
		sh = s
	} else {
		r.a.say("%v", err)
		return
	}
	argv := sh.Argv("-lc", command)
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.cancel = nil
		r.mu.Unlock()
		cancel()
	}()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = workdirOf(r.ag, r.cwd)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	code, killed, err := proc.Run(ctx, cmd)
	if err != nil {
		r.a.say("%v", err)
		return
	}
	if killed {
		r.a.say("stopped: %s", firstLines(command, 1)[0])
		return
	}
	limit := int(r.ag.Config().Get("tool_output_max_chars").Int())
	if limit <= 0 {
		limit = 40000
	}
	output := truncateMiddle(out.String(), limit)
	fmt.Fprint(r.a.stdout, output)
	if output != "" && !strings.HasSuffix(output, "\n") {
		fmt.Fprintln(r.a.stdout)
	}
	r.a.say("[exit %d]", code)
	if !share {
		return
	}
	shared := fmt.Sprintf("I ran this command myself:\n$ %s\n%s\n[exit %d]", command, strings.TrimRight(output, " \t\r\n"), code)
	if err := r.ag.AddUserContext(shared); err != nil {
		r.a.say("%v", err)
		return
	}
	r.a.say("The model will see this output with your next message (!! runs without sharing).")
}

func truncateMiddle(s string, limit int) string {
	rs := []rune(s)
	if len(rs) <= limit {
		return s
	}
	half := limit / 2
	return string(rs[:half]) + fmt.Sprintf("\n…[%d characters omitted]…\n", len(rs)-limit) + string(rs[len(rs)-half:])
}

// send runs one turn.
func (r *repl) send(text string) {
	r.ag.Sync()
	at := len(r.ag.Items())
	label := strings.TrimSpace(text)
	if i := strings.IndexByte(label, '\n'); i >= 0 {
		label = label[:i]
	}
	label = fit(label, 80)
	var commit *string
	if c := r.snaps.Checkpoint(label); c != "" {
		commit = &c
	}
	recs := append(session.Messages(r.dir), session.Message{Items: at, Commit: commit, Text: session.Clip(text, 4000),
		Time: session.Now()})
	_ = session.SaveMessages(r.dir, recs)
	if r.fresh {
		text = session.ContextBlock(r.cwd, 0, r.trusted(), nil) + text
		r.fresh = false
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.cancel = nil
		r.mu.Unlock()
		cancel()
	}()
	r.r.streamed = false
	t0 := time.Now()
	status, summary, err := r.ag.Submit(ctx, text, nil)
	r.r.endLine()
	if err != nil && ctx.Err() != nil {
		r.interrupted()
		return
	}
	if errors.Is(err, agent.ErrSessionBusy) {
		r.a.say("%v", err)
		return
	}
	if err != nil {
		r.a.say("error: %v", err)
		return
	}
	_ = r.snaps.FinishLast()
	if r.snaps.Disabled != "" && !r.warned {
		r.a.say("%s", r.snaps.Disabled)
		r.warned = true
	}
	elapsed := time.Since(t0)
	runHookEvent("post_turn", []tool.Field{{Key: "session", Value: filepath.Base(r.dir)}, {Key: "cwd", Value: r.cwd},
		{Key: "status", Value: status}, {Key: "elapsed_s", Value: float64(elapsed.Milliseconds()/100) / 10}}, r.cwd, false)
	switch status {
	case agent.StatusReplied, agent.StatusDone:
		if !r.r.streamed && summary != "" {
			r.a.say("%s", summary)
		}
		r.a.say("✓ Worked for %s", duration(elapsed))
	case agent.StatusContextFull:
		r.a.say("The conversation no longer fits: %s. /context opens the transcript so you can cut it down (the "+
			"model's own edits work the same way), /new starts a fresh session, /model can switch to a model with "+
			"a larger window.", summary)
	default:
		r.a.say("%s: %s", status, summary)
	}
	m := metaOf(r.ag)
	if w := r.ag.Config().Get("context_window").Float(); w > 0 && status != agent.StatusContextFull {
		if used := m.Get("last_context_tokens").Float(); used >= 0.85*w {
			r.a.say("The context is %.0f%% full. The model sees this too and can trim its transcript; /context lets "+
				"you do it.", 100*used/w)
		}
	}
}

// interrupted closes a turn the person stopped; what they read of a stopped
// reply is what the model goes on from.
func (r *repl) interrupted() {
	cut := strings.TrimSpace(r.said.String())
	var kept json.RawMessage
	if cut != "" && len(r.ag.Items()) == r.saidAt {
		kept = saidItem(r.ag.Format(), cut)
		if kept != nil {
			appendJournal(r.dir, int(metaOf(r.ag).Get("turn").Int()), "assistant", "text", cut)
		}
	}
	_ = r.ag.Interrupted()
	if kept != nil {
		r.ag.SetItems(append(r.ag.Items(), kept))
		_ = r.ag.SaveTranscript()
		_ = r.ag.SaveMeta()
	}
	r.said.Reset()
	r.a.say("⏹ interrupted")
}

func saidItem(format, text string) json.RawMessage {
	t, _ := json.Marshal(text)
	switch format {
	case config.ProviderResponses:
		return json.RawMessage(`{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": ` + string(t) + `}]}`)
	case config.ProviderChat:
		return json.RawMessage(`{"role": "assistant", "content": ` + string(t) + `}`)
	case config.ProviderAnthropic:
		return json.RawMessage(`{"role": "assistant", "content": [{"type": "text", "text": ` + string(t) + `}]}`)
	}
	return nil
}

// appendJournal adds a record to the session's journal.
func appendJournal(d string, turn int, kind string, kv ...any) {
	doc := config.NewDoc()
	_ = doc.SetRaw("ts", []byte(strconv.FormatFloat(float64(time.Now().UnixMilli())/1000, 'f', -1, 64)))
	_ = doc.Set("turn", turn)
	_ = doc.Set("kind", kind)
	for i := 0; i+1 < len(kv); i += 2 {
		_ = doc.Set(kv[i].(string), kv[i+1])
	}
	line := asciiJSON(pySpaced(doc.Bytes()))
	f, err := os.OpenFile(home.Session(d).Journal(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// asciiJSON escapes non-ASCII characters of a JSON text as \uXXXX.
func asciiJSON(b []byte) []byte {
	var out []byte
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			out = append(out, byte(r))
		case r > 0xFFFF:
			r -= 0x10000
			out = append(out, fmt.Sprintf(`\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))...)
		default:
			out = append(out, fmt.Sprintf(`\u%04x`, r)...)
		}
	}
	return out
}

func duration(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	if s < 3600 {
		return fmt.Sprintf("%dm %ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
}

func fit(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// setSessionConfig changes a key of this session's config (in memory and in its config.json).
func (r *repl) setSessionConfig(key string, v any) {
	_ = r.ag.Config().Set(key, v)
	path := filepath.Join(r.dir, "config.json")
	raw, err := home.ReadFile(path)
	if err != nil {
		return
	}
	d, err := config.ParseDoc(raw)
	if err != nil {
		return
	}
	_ = d.Set(key, v)
	_ = session.WriteJSON(path, d.Bytes())
}

// setConfig changes a key of this session and, when the session uses the
// connection new sessions use, the default for new sessions.
func (r *repl) setConfig(key string, v any) {
	r.setSessionConfig(key, v)
	cfg := r.ag.Config()
	_ = home.WithLock(home.ConfigLockPath(), func() error {
		d, err := config.ReadSettings()
		if err != nil {
			return err
		}
		if ac := d.Get("active_connection").String(); ac != "" && cfg.Get("connection_id").String() != ac {
			return nil
		}
		if cfg.Get("gateway").Raw != d.Get("gateway").Raw && !(isNull(cfg.Get("gateway")) && isNull(d.Get("gateway"))) {
			return nil
		}
		if isNull(cfg.Get("gateway")) && config.IdentityOf(cfg) != config.IdentityOf(d) {
			return nil
		}
		_ = d.Set(key, v)
		_ = config.SyncConnection(d)
		return config.WriteSettings(d)
	})
	if r.overrides.Has(key) {
		_ = r.overrides.Set(key, v)
	}
}

func isNull(g gjson.Result) bool { return !g.Exists() || g.Type == gjson.Null }

// command runs one of Freehand's own commands; it reports whether to leave.
func (r *repl) command(text string) bool {
	cmd, arg, _ := strings.Cut(text, " ")
	arg = strings.TrimSpace(arg)
	say := r.a.say
	switch cmd {
	case "/quit":
		return true
	case "/help":
		for _, g := range commandGroups {
			say("%s", g.title)
			for _, c := range g.cmds {
				say("  %-10s %s", c[0], c[1])
			}
		}
		say("Keys\n  !cmd       run a shell command; the model sees its output with your next message (!!cmd: not shared)" +
			"\n  \\ Enter   new line\n  Ctrl-C     stop the model\n  Ctrl-D     leave")
		if mine := usercommands.Available(r.cwd, r.trusted(), replCommandNames()); len(mine) > 0 {
			say("Your commands")
			for _, c := range mine {
				say("  /%-9s %s", c.Name, c.Description)
			}
		}
	case "/undo":
		r.undo()
	case "/rewind":
		r.rewind(arg)
	case "/diff":
		r.diff(arg)
	case "/copy":
		r.copyReply(arg)
	case "/fork":
		if len(r.ag.Items()) == 0 {
			say("Nothing to fork yet: send a message first.")
			break
		}
		before := filepath.Base(r.dir)
		raw, _ := json.Marshal(session.Messages(r.dir))
		if session.Messages(r.dir) == nil {
			raw = []byte("[]")
		}
		nd, err := session.Fork(r.dir, r.ag.Items(), raw, -1)
		if err != nil {
			say("%v", err)
			break
		}
		if err := r.open(nd); err != nil {
			say("%v", err)
			break
		}
		say("Forked into %s; the conversation goes on here. %s is kept as it was: /resume or freehand --resume %s.",
			filepath.Base(nd), before, before)
	case "/context":
		editor := orStr(os.Getenv("VISUAL"), orStr(os.Getenv("EDITOR"), "vi"))
		path := filepath.Join(r.dir, "transcript.json")
		before, _ := home.ReadFile(path)
		parts := strings.Fields(editor)
		c := exec.Command(parts[0], append(parts[1:], path)...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			say("/context failed: %v", err)
			break
		}
		after, _ := home.ReadFile(path)
		if string(after) == string(before) {
			say("The context is unchanged.")
		} else {
			say("Your edits are sent with the next message (an invalid edit is reported and ignored).")
		}
	case "/export":
		target := arg
		if target == "" {
			target = filepath.Join(r.cwd, "freehand-"+filepath.Base(r.dir)+".md")
		}
		if err := os.WriteFile(target, []byte(session.ExportMarkdown(r.dir, 0)), 0o644); err != nil {
			say("/export failed: %v", err)
			break
		}
		say("Saved %s", target)
	case "/new":
		ov, _ := config.ParseDoc(r.overrides.Bytes())
		_ = ov.SetRaw("project_instructions", []byte(orRaw(r.ag.Config().Get("project_instructions"), "true")))
		d, err := session.Create(r.cwd, session.CreateOptions{Interactive: true, Overrides: ov})
		if err == nil {
			err = r.open(d)
		}
		if err != nil {
			say("%v", err)
			break
		}
		say("New session %s", filepath.Base(d))
	case "/resume":
		d := ""
		if arg != "" {
			d = r.pickSession(arg, false)
		} else {
			var found []session.Info
			for _, s := range session.ForCwd(r.cwd, true) {
				if s.Path != r.dir {
					found = append(found, s)
				}
			}
			if len(found) == 0 {
				say("No other session in this directory.")
				break
			}
			d = r.pickFrom(found, "Switch to which session? (number)")
		}
		if d == "" {
			break
		}
		if err := r.open(d); err != nil {
			say("%v", err)
			break
		}
		say("Resumed %s (%d items)", filepath.Base(d), len(r.ag.Items()))
	case "/rename":
		if arg == "" {
			say("Usage: /rename <title>")
			break
		}
		if err := session.SetTitle(r.dir, arg); err != nil {
			say("%v", err)
			break
		}
		say("Renamed: %s", arg)
	case "/status":
		r.status()
	case "/usage":
		m := metaOf(r.ag)
		cached := ""
		if in := m.Get("input_tokens").Float(); in > 0 {
			cached = fmt.Sprintf(" (%.0f%% cached)", 100*m.Get("cached_tokens").Float()/in)
		}
		calls := m.Get("model_calls").Int()
		s := ""
		if calls != 1 {
			s = "s"
		}
		say("This session: %d model call%s · in %s%s · out %s · %s", calls, s, groupInt(m.Get("input_tokens").Int()),
			cached, groupInt(m.Get("output_tokens").Int()), costText(m))
		if m.Get("auth").String() == "chatgpt" {
			say("Your ChatGPT plan's usage: %s", auth.UsageURL)
		}
	case "/model":
		r.model(arg)
	case "/effort":
		r.effort(arg)
	case "/skills":
		found := session.Skills(r.cwd, r.trusted())
		if len(found) == 0 {
			say("No skills: `freehand skills` says where they go.")
		}
		for _, s := range found {
			say("  %s  %s", s.Name, s.Description)
		}
	case "/login":
		r.login(arg)
	case "/logout":
		svc := orStr(arg, "chatgpt")
		r.a.runSub([]string{"logout", svc})
	case "/mcp":
		names := session.MCPServers(config.LoadSettings())
		if len(names) == 0 {
			say("No MCP servers.")
		} else {
			say("MCP servers: %s", strings.Join(names, ", "))
		}
	case "/thinking", "/theme", "/vim", "/mouse":
		say("%s belongs to the full-screen interface; this line mode has no such setting.", cmd)
	}
	return false
}

func orRaw(r gjson.Result, def string) string {
	if !r.Exists() {
		return def
	}
	return r.Raw
}

func groupInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 && c != '-' {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func costText(m gjson.Result) string {
	if ck := m.Get("cost_known"); ck.Exists() && !ck.Bool() {
		return "cost unknown"
	}
	return fmt.Sprintf("$%.2f at API prices", m.Get("cost_usd").Float())
}

// runSub runs a subcommand as if typed on the command line.
func (a *app) runSub(argv []string) int {
	args, err := a.root.parse(argv)
	if err != nil {
		a.say("%v", err)
		return 2
	}
	return args.command.run(args)
}

func (r *repl) login(arg string) {
	argv := []string{"login"}
	if arg != "" {
		argv = append(argv, strings.Fields(arg)...)
	}
	if r.a.runSub(argv) == 0 {
		cfg := r.ag.Config()
		if p := session.CredentialsProblem(cfg); p == "" {
			r.a.say("Signed in; your next message is sent with it.")
		}
	}
}

func (r *repl) status() {
	m, cfg := metaOf(r.ag), r.ag.Config()
	say := r.a.say
	say("Model        %s · %s · %s", cfg.Get("model").String(), cfg.Get("reasoning_effort").String(),
		orStr(cfg.Get("provider").String(), config.ProviderResponses))
	var creds []string
	store := auth.NewStore()
	if acct, _ := store.Active(); acct != nil && acct.RefreshToken != "" {
		creds = append(creds, "ChatGPT sign-in ("+orStr(acct.Email, acct.Subject)+")")
	}
	saved := store.APIKeys()
	names := keyEnvNames()
	for n := range saved {
		if !contains(names, n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	env := cfg.Get("api_key_env").String()
	for _, n := range names {
		used := ""
		if n == env {
			used = " (in use)"
		}
		if os.Getenv(n) != "" {
			creds = append(creds, n+" in the environment"+used)
		} else if saved[n] != "" {
			creds = append(creds, n+" saved"+used)
		}
	}
	say("Credentials  %s", orStr(strings.Join(creds, " · "), "none: /login"))
	used := m.Get("last_context_tokens").Int()
	ctxLine := groupInt(used) + " tokens"
	if w := cfg.Get("context_window").Int(); w > 0 {
		ctxLine += fmt.Sprintf(" of %s (%.0f%%)", groupInt(w), 100*float64(used)/float64(w))
	}
	say("Context      %s", ctxLine)
	say("This session model calls %d · tool calls %d · context edits %d", m.Get("model_calls").Int(),
		m.Get("tool_calls").Int(), m.Get("transcript_edits").Int())
	say("Tokens       in %s · out %s · %s", groupInt(m.Get("input_tokens").Int()), groupInt(m.Get("output_tokens").Int()),
		costText(m))
	say("Session      %s", r.dir)
}

func (r *repl) model(arg string) {
	cfg := r.ag.Config()
	if arg == "" {
		r.a.say("Model: %s (/model NAME switches to another model)", cfg.Get("model").String())
		return
	}
	if gw := cfg.Get("gateway"); gw.IsObject() {
		route := session.GatewayRoute(arg, gw)
		if route.String("provider") != r.ag.Format() {
			r.a.say("%s takes another API than this session; start a new session (/new) to use it.", arg)
			return
		}
	}
	effort := cfg.Get("reasoning_effort").String()
	r.setConfig("model", arg)
	changes := session.ModelChanges(cfg, arg)
	for _, k := range changes.Keys() {
		var v any
		_ = json.Unmarshal([]byte(changes.Get(k).Raw), &v)
		r.setSessionConfig(k, v)
	}
	offered := session.ModelEfforts(cfg, "")
	if now := cfg.Get("reasoning_effort").String(); now != effort && len(offered) > 0 {
		r.a.say("Reasoning effort: %s → %s (%s takes %s)", effort, now, arg, strings.Join(offered, ", "))
	}
	r.a.say("Model: %s", cfg.Get("model").String())
}

func (r *repl) effort(arg string) {
	cfg := r.ag.Config()
	offered := session.ModelEfforts(cfg, "")
	model := cfg.Get("model").String()
	if len(offered) == 0 {
		r.a.say("The reasoning effort of %s cannot be set.", model)
		return
	}
	if arg == "off" || (arg == "on" && strings.Join(offered, " ") == "none high") {
		if arg == "off" {
			arg = "none"
		} else {
			arg = "high"
		}
	}
	if arg != "" {
		if contains(offered, arg) {
			r.setConfig("reasoning_effort", arg)
		} else {
			r.a.say("%s takes the effort %s", model, strings.Join(offered, ", "))
		}
	}
	r.a.say("Reasoning effort: %s (offered: %s)", cfg.Get("reasoning_effort").String(), strings.Join(offered, ", "))
}

func (r *repl) copyReply(arg string) {
	var replies []string
	for _, ev := range session.Journal(r.dir) {
		if ev.Get("kind").String() == "assistant" && strings.TrimSpace(ev.Get("text").String()) != "" {
			replies = append(replies, ev.Get("text").String())
		}
	}
	n := 1
	if arg != "" {
		k, err := strconv.Atoi(arg)
		if err != nil || k < 1 {
			r.a.say("Use /copy or /copy N (the Nth reply from the end).")
			return
		}
		n = k
	}
	if n > len(replies) {
		r.a.say("No reply to show yet.")
		return
	}
	r.a.say("%s", replies[len(replies)-n])
}

func labelText(e snapshots.Entry) string {
	if len([]rune(e.Label)) >= 80 && !strings.HasSuffix(e.Label, "…") {
		return e.Label + "…"
	}
	return e.Label
}

func listing(paths []string) string {
	s := strings.Join(paths[:min(len(paths), 20)], ", ")
	if len(paths) > 20 {
		s += fmt.Sprintf(" and %d more", len(paths)-20)
	}
	return s
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (r *repl) overwriteOK(err error) bool {
	r.a.say("%v", err)
	return r.ask("Overwrite those changes too? (/undo right after puts them back)")
}

func (r *repl) undo() {
	if r.snaps.Disabled != "" {
		r.a.say("%s", r.snaps.Disabled)
		return
	}
	if ow := r.snaps.Overwritten; ow != nil {
		r.snaps.Overwritten = nil
		if r.ask(fmt.Sprintf("Put back your changes to %s that the rewind replaced?", listing(ow.Paths))) {
			done, err := r.snaps.RestorePaths(ow.Commit, ow.Paths)
			if err != nil {
				r.a.say("The files could not be restored: %v", err)
				return
			}
			var ps []string
			for _, c := range done {
				ps = append(ps, c.Path)
			}
			if len(ps) > 0 {
				r.ag.AddNote("[harness] the user put back their own changes to these files: " + listing(ps) + ".")
			}
			r.a.say("Put back %s.", plural(len(done), "file"))
			return
		}
	}
	entries := r.snaps.Entries()
	if len(entries) == 0 {
		r.a.say("Nothing to undo in this session.")
		return
	}
	last := entries[len(entries)-1]
	changes, err := r.snaps.ChangesSince(last.Commit)
	if err != nil {
		r.a.say("The files could not be compared: %v", err)
		return
	}
	if len(changes) == 0 {
		_ = r.snaps.Drop(len(entries) - 1)
		r.a.say("No file changes since before “%s”. /undo again to go further back.", labelText(last))
		return
	}
	names := map[string]string{"A": "remove (added)", "M": "restore", "D": "restore (deleted)"}
	r.a.say("Restore the files to how they were before “%s”:", labelText(last))
	for i, c := range changes {
		if i >= 30 {
			r.a.say("  … %d more", len(changes)-30)
			break
		}
		r.a.say("  %-18s %s", orStr(names[c.Status], c.Status), c.Path)
	}
	if !r.ask("Undo these changes?") {
		r.a.say("Kept.")
		return
	}
	_, done, _, err := r.snaps.Undo(false, false)
	var conflict *snapshots.Conflict
	if errors.As(err, &conflict) {
		if !r.overwriteOK(err) {
			return
		}
		_, done, _, err = r.snaps.Undo(false, true)
	}
	if err != nil {
		r.a.say("The files could not be restored: %v", err)
		return
	}
	var ps []string
	for _, c := range done {
		ps = append(ps, c.Path)
	}
	r.ag.AddNote(fmt.Sprintf("[harness] the user undid the file changes made since their message “%s”; these files are "+
		"back to their earlier state: %s.", last.Label, listing(ps)))
	r.a.say("Undone: %s restored. The model will be told with your next message.", plural(len(done), "file"))
}

func userItemText(it json.RawMessage) string {
	g := gjson.ParseBytes(it)
	if g.Get("role").String() != "user" {
		return ""
	}
	c := g.Get("content")
	if c.Type == gjson.String {
		return c.Str
	}
	var parts []string
	for _, b := range c.Array() {
		if b.IsObject() {
			parts = append(parts, b.Get("text").String())
		}
	}
	return strings.Join(parts, " ")
}

// cutPoint is where the transcript goes back to for a message: before its item
// (and any notes sent with it); -1 when a context edit took it out.
func cutPoint(items transcript.Items, rec *session.Message, text string, nth int) int {
	snippet := session.Clip(strings.TrimSpace(text), 200)
	var found []int
	for i, it := range items {
		if snippet != "" && strings.Contains(userItemText(it), snippet) {
			found = append(found, i)
		}
	}
	if rec != nil {
		for _, i := range found {
			if rec.Items <= i && i <= rec.Items+2 {
				return rec.Items
			}
		}
	}
	if len(found) == 0 {
		return -1
	}
	return found[min(nth, len(found)-1)]
}

// rewind goes back to before one of the person's messages: the conversation,
// the files or both; the message is shown again to send anew.
func (r *repl) rewind(arg string) {
	var shown []session.UserMessage
	for _, m := range session.UserMessages(r.dir) {
		if !m.Queued {
			shown = append(shown, m)
		}
	}
	if len(shown) == 0 {
		r.a.say("Nothing to rewind yet.")
		return
	}
	records := session.Messages(r.dir)
	offset := len(shown) - len(records)
	firsts := make([]string, len(shown))
	for i, m := range shown {
		firsts[i], _, _ = strings.Cut(strings.TrimSpace(m.Text), "\n")
	}
	pick := -1
	if k, err := strconv.Atoi(arg); err == nil && k >= 1 && k <= len(shown) {
		pick = k - 1
	} else {
		for i, f := range firsts {
			r.a.say("  %2d  %s", i+1, fit(f, 70))
		}
		k := r.choose("Rewind to before which message? (number)", len(shown))
		if k == 0 {
			return
		}
		pick = k - 1
	}
	var rec *session.Message
	if j := pick - offset; j >= 0 && j < len(records) {
		rec = &records[j]
	}
	text := shown[pick].Text
	nth := 0
	for _, f := range firsts[:pick] {
		if f == firsts[pick] {
			nth++
		}
	}
	items := r.ag.Items()
	cut := cutPoint(items, rec, text, nth)
	var changes []snapshots.Change
	if rec != nil && rec.Commit != nil && r.snaps.Disabled == "" {
		changes, _ = r.snaps.ChangesSince(*rec.Commit)
	}
	files := plural(len(changes), "file")
	type option struct{ what, about string }
	var opts []option
	if len(changes) > 0 && cut >= 0 {
		opts = append(opts, option{"Restore code and conversation", files + " and everything from this message on"})
	}
	if cut >= 0 {
		opts = append(opts, option{"Restore conversation", "keep the files as they are"})
	}
	if len(changes) > 0 {
		opts = append(opts, option{"Restore code", files + "; keep the conversation"})
	}
	if len(opts) == 0 {
		r.a.say("Nothing to restore: the files have not changed since, and a context edit took this message out of " +
			"the transcript.")
		return
	}
	r.a.say("Rewind to before “%s”:", fit(firsts[pick], 50))
	for i, o := range opts {
		r.a.say("  %d  %s — %s", i+1, o.what, o.about)
	}
	k := r.choose("Which? (number; Enter: never mind)", len(opts))
	if k == 0 {
		return
	}
	what := opts[k-1].what
	var paths []string
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	if strings.Contains(what, "code") && rec != nil && rec.Commit != nil {
		_, err := r.snaps.RestoreTo(*rec.Commit, false, false)
		var conflict *snapshots.Conflict
		if errors.As(err, &conflict) {
			if !r.overwriteOK(err) {
				return
			}
			_, err = r.snaps.RestoreTo(*rec.Commit, false, true)
		}
		if err != nil {
			r.a.say("The files could not be restored: %v", err)
			return
		}
	}
	if strings.Contains(what, "conversation") && cut >= 0 {
		r.ag.SetItems(items[:cut])
		_ = r.ag.SaveTranscript()
		appendJournal(r.dir, int(metaOf(r.ag).Get("turn").Int()), "rewind", "users", pick)
		_ = r.ag.SaveMeta()
		_ = session.SaveMessages(r.dir, records[:max(0, min(pick-offset, len(records)))])
		r.fresh = r.fresh || cut == 0
		if !strings.Contains(what, "code") && len(changes) > 0 {
			r.ag.AddNote("[harness] the user rewound the conversation to before one of their messages; the files " +
				"kept the changes made after it: " + listing(paths) + ".")
		}
		r.a.say("Your message was: %s", text)
	} else if strings.Contains(what, "code") {
		r.ag.AddNote(fmt.Sprintf("[harness] the user put the files back as they were before their message “%s”: %s.",
			session.Clip(firsts[pick], 80), listing(paths)))
	}
	done := map[string]string{"Restore code and conversation": "the conversation and " + files,
		"Restore conversation": "the conversation; the files stay as they are",
		"Restore code":         files + "; the conversation stays"}[what]
	r.a.say("Rewound to before “%s”: %s.", fit(firsts[pick], 60), done)
}

func (r *repl) diff(arg string) {
	if r.snaps.Disabled != "" {
		r.a.say("%s", strings.Replace(r.snaps.Disabled, "undo is off", "there are no file checkpoints", 1))
		return
	}
	entries := r.snaps.Entries()
	if len(entries) == 0 {
		r.a.say("Nothing to compare with yet: the files are recorded when you send a message.")
		return
	}
	every := arg == "all" || strings.HasPrefix(arg, "all ")
	path := arg
	base := entries[len(entries)-1]
	if every {
		path = strings.TrimSpace(arg[3:])
		base = entries[0]
	}
	res, err := r.snaps.Diff(base.Commit, "", 400_000, path)
	if err != nil {
		r.a.say("Could not compare the files: %v", err)
		return
	}
	which := "your last message"
	if every && len(entries) > 1 {
		which = "your first message"
	}
	since := fmt.Sprintf("since %s, “%s”", which, fit(labelText(base), 50))
	if !every && len(entries) > 1 {
		since += " (/diff all: the whole session)"
	}
	if len(res.Files) == 0 {
		if path != "" {
			r.a.say("No file changes %s in %s.", since, path)
		} else {
			r.a.say("No file changes %s.", since)
		}
		return
	}
	r.a.say("Changes %s:", since)
	for _, f := range res.Files {
		if f.Binary {
			r.a.say("  %s %s (binary)", f.Status, f.Path)
		} else {
			r.a.say("  %s %s +%d -%d", f.Status, f.Path, f.Added, f.Deleted)
		}
	}
	lines := strings.Split(strings.TrimRight(res.Patch, "\n"), "\n")
	if len(lines) > 400 {
		lines = append(lines[:400], fmt.Sprintf("… %d more lines (/diff PATH shows one file)", len(lines)-400))
	}
	fmt.Fprintln(r.a.stdout, strings.Join(lines, "\n"))
}
