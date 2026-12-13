// Package agent runs the loop of a Freehand session: it sends the transcript to the
// model, runs the bash calls the model makes, appends their results, and repeats
// until the model replies without a tool call or a stop condition is reached.
//
// A session lives in a directory:
//
//	prompt.md         system prompt; loaded at start
//	config.json       runtime settings; loaded at start
//	task.md           the task statement of a headless run (first user message)
//	transcript.json   the items sent to the model, rewritten after every turn; an edited
//	                  file replaces the in-memory transcript before the next call (and is
//	                  reverted, with the error shown, if the API rejects it)
//	log/              journal.jsonl (every call/tool/note), harness.log, outputs/, result.md
//	.state/           meta.json (counters, hashes), transcript.last_good.json, session.lock
//
// The call trace (calltrace) is kept outside this tree, where the model does not look
// for the context it removed.
//
// One Agent belongs to one goroutine (the session's actor): Start, Run, Submit,
// RunTurn, Interrupted and the other state-changing methods must not be called
// concurrently. Cancel and QueueMessage may be called from any goroutine.
package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/assets"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/calltrace"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// Version is the harness version recorded in meta.json and sent as the user agent.
const Version = "0.1.3"

// Turn statuses returned by RunTurn, Run and Submit.
const (
	StatusDone        = "done"    // headless: the model replied without a tool call
	StatusReplied     = "replied" // interactive: the model replied without a tool call
	StatusError       = "error"
	StatusContextFull = "context_full"
	StatusMaxTurns    = "stopped_max_turns"
	StatusMaxCost     = "stopped_max_cost"
	StatusRefusal     = "stopped_refusal"
	StatusUsageLimit  = "stopped_usage_limit"
	// StatusKVExhausted: the engine's KV cache stayed exhausted right after a
	// checkpoint (or no checkpoint is possible in this profile).
	StatusKVExhausted = "kv_exhausted"
)

// Harness texts the model sees.
const (
	interruptedResult = "[interrupted by the user before this finished]"
	retryDelay        = 200 * time.Millisecond
)

// ErrSessionBusy: another process is running a turn in this session directory.
var ErrSessionBusy = errors.New("agent: the session is already running in another Freehand process")

// Event is something a display shows: model calls, stream events, tools, edits,
// retries, logs. Data is a JSON object.
//
// Kinds: "log" {message}; "stream" {event, data}; "retry" {reason, status, wait_s,
// attempt, detail, layer, max_retries, retry_at, waiting_for_network};
// "transport_fallback" {message, detail}; "delivered" {text, images | steered};
// "transcript_edit" {when, before, after, bytes_before, bytes_after, tokens_before,
// tokens_after_est, images_before, images_after, viewed}; "compaction_start"
// {tokens_before, reason}; "compaction" / "compaction_failed" (as journaled);
// "model_call" {turn}; "tool_start" {name, args, output}; "tool_end" {name, args, result}.
type Event struct {
	Kind string
	Data json.RawMessage
}

type queued struct {
	text   string
	images []json.RawMessage
}

// Agent is one session's loop.
type Agent struct {
	// Dir is the session directory.
	Dir string
	// Profile selects transcript handling. The zero value is chosen by Start from
	// the session config key "profile" ("cloud", the default, or "local-engine");
	// a Profile with a Name is used as given.
	Profile Profile
	// Prefix are items shared by several sessions: a new headless run starts with
	// them before the task, and a checkpoint keeps them at the start of the new
	// chain.
	Prefix transcript.Items
	// LoraAdapter names the LoRA adapter of the engine for this agent; empty
	// falls back to the config key "lora_adapter".
	LoraAdapter string
	// WorkspaceNote is a fixed sentence about the working directory added to
	// the bash tool description and the system prompt (empty: nothing added).
	// It must not depend on the session, so a shared prefix stays the same.
	WorkspaceNote string
	// User is the account named in the bash tool description (default: the
	// current user).
	User string
	// PromptSessionDir is how the prompt names the session directory (default Dir),
	// for a session the model's shell reaches under another path.
	PromptSessionDir string
	// Steerable: someone types into this session, so a Responses call may go over
	// the WebSocket mode where queued messages reach the running response.
	Steerable bool
	// LoginHint is how the person signs in again where they are.
	LoginHint string
	// Credentials overrides how a call is authorized.
	Credentials func(ctx context.Context, force bool) (provider.Credentials, error)
	// NewProvider creates the provider of an API format (default provider.New).
	NewProvider func(format string) (provider.Provider, error)
	// Observer sees every Event; it runs on the loop's goroutine and must not block.
	Observer func(Event)
	// PreBash may block a command (non-empty reason); PostBash sees each finished one.
	PreBash  func(ctx context.Context, command string) string
	PostBash func(ctx context.Context, command string, exitCode int, dur time.Duration)
	// Log receives the harness log lines too (they always go to log/harness.log).
	Log io.Writer
	// Shell overrides the located shell for bash.
	Shell *proc.Shell
	// Executor overrides the executor the config key "executor" selects; it
	// is started by StartExecutor and closed by Close.
	Executor tool.Executor
	// Now is the clock (default time.Now).
	Now func() time.Time
	// RetrySleep and RetryDelay replace the backoff waits of model calls and of the
	// empty-reply retry.
	RetrySleep func(ctx context.Context, d time.Duration) error
	RetryDelay func(n int) time.Duration

	session home.Session
	cfg     *config.Doc
	// shellSel is the shell located for the config value shellKey.
	shellSel *proc.Shell
	shellKey string
	// exec is the started executor; nil runs bash on the host.
	exec        tool.Executor
	execStarted bool
	prompt      string
	prov        provider.Provider
	format      string
	file        *transcript.File
	items       transcript.Items

	editedPending bool
	contextEst    *int64
	notes         []string
	meta          *obj
	trace         *calltrace.Trace

	// per model call
	reqN       int
	sentAt     time.Time
	summary    string
	summaries  []string
	chain      []gjson.Result // completed responses of a WebSocket chain
	compacting bool

	filter        tool.OutputFilter // nil: the default filter of tool.Bash
	checkpointing bool              // a checkpoint summary call is in flight
	checkpointed  bool              // a checkpoint was made and no call succeeded since
	trainLogged   int               // items of the current chain written to train.jsonl

	mu      sync.Mutex
	inbox   []queued
	calling provider.Provider // the provider of the call in flight
	cancel  context.CancelFunc
}

// New returns the agent of the session directory dir, creating its log and state
// directories. Call Start (or Run / Submit, which need Start first) before use.
func New(dir string) (*Agent, error) {
	s := home.Session(dir)
	for _, d := range []string{s.LogDir(), s.StateDir(), filepath.Join(s.LogDir(), "outputs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	a := &Agent{Dir: dir, session: s, file: transcript.ForSession(s), LoginHint: "`freehand login`"}
	a.meta = newObj(
		"turn", int64(0), "t0", a.unix(), "status", "running", "finish_summary", nil, "model_calls", int64(0),
		"input_tokens", int64(0), "cached_tokens", int64(0), "cache_write_tokens", int64(0), "output_tokens", int64(0),
		"reasoning_tokens", int64(0), "cost_usd", 0.0,
		"last_context_tokens", int64(0), "model_latency_s", 0.0, "throttle_waits", int64(0), "throttle_wait_s", 0.0,
		"tool_calls", int64(0), "bash_calls", int64(0), "patches", int64(0), "images", int64(0),
		"restarts", int64(0), "crashes", int64(0), "transcript_edits", int64(0), "config_reloads", int64(0),
		"prompt_reloads", int64(0), "src_hash", "", "transcript_sha", "", "version", Version, "cost_known", true,
		"session_id", randomHex(16), "auth", nil,
	)
	if tr, err := calltrace.Open(calltrace.Dir(dir)); err == nil {
		a.trace = tr
	}
	return a, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func trimSpace(s string) string { return strings.TrimSpace(s) }

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Agent) unix() float64 { return float64(a.now().UnixNano()) / 1e9 }

// ---- meta ------------------------------------------------------------------------------------------------------ //

func (a *Agent) mInt(k string) int64 {
	switch v := a.meta.vals[k].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

func (a *Agent) mFloat(k string) float64 {
	switch v := a.meta.vals[k].(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	}
	return 0
}

func (a *Agent) mAdd(k string, d int64) { a.meta.set(k, a.mInt(k)+d) }

func (a *Agent) turn() int { return int(a.mInt("turn")) }

// Turn is the session-wide turn number.
func (a *Agent) Turn() int { return a.turn() }

// Items returns a copy of the in-memory transcript.
func (a *Agent) Items() transcript.Items { return append(transcript.Items(nil), a.items...) }

// SetItems replaces the in-memory transcript (seeding a session); SaveTranscript
// writes it.
func (a *Agent) SetItems(items transcript.Items) { a.items = append(transcript.Items(nil), items...) }

// Format is the API format of the session's provider.
func (a *Agent) Format() string { return a.format }

// Config is the session's config (merged over the defaults).
func (a *Agent) Config() *config.Doc { return a.cfg }

// Meta returns meta.json as it would be written now.
func (a *Agent) Meta() json.RawMessage { return json.RawMessage(a.meta.dump()) }

// SessionID is the 32-hex id sent as prompt_cache_key.
func (a *Agent) SessionID() string { s, _ := a.meta.vals["session_id"].(string); return s }

// ---- files ----------------------------------------------------------------------------------------------------- //

func (a *Agent) log(msg string) {
	line := a.now().Format("15:04:05") + " " + msg + "\n"
	_ = appendText(filepath.Join(a.session.LogDir(), "harness.log"), line)
	if a.Log != nil {
		_, _ = io.WriteString(a.Log, line)
	}
	a.observe("log", newObj("message", msg))
}

func appendText(path, text string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (a *Agent) observe(kind string, data *obj) {
	if a.Observer == nil {
		return
	}
	func() {
		defer func() { _ = recover() }() // a display problem must never stop the agent
		a.Observer(Event{Kind: kind, Data: data.rawMsg()})
	}()
}

// journal appends a record to log/journal.jsonl: ts, turn, kind, then fields.
func (a *Agent) journal(kind string, kv ...any) {
	rec := newObj("ts", pyRound(a.unix(), 3), "turn", a.mInt("turn"), "kind", kind)
	for i := 0; i+1 < len(kv); i += 2 {
		rec.set(kv[i].(string), kv[i+1])
	}
	_ = appendText(a.session.Journal(), rec.dump()+"\n")
}

// loadConfig loads the session's config.json over the defaults. A config.json
// that is not there is written with the defaults. One that is there but cannot
// be read (on Windows: held by another handle past the wait of home.ReadFile)
// is an error naming the file while no settings are loaded yet; once they are,
// they stay in effect and the model gets a note.
func (a *Agent) loadConfig() error {
	p := a.session.Config()
	raw, err := home.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && a.cfg == nil {
		if pe := (*fs.PathError)(nil); !errors.As(err, &pe) {
			err = &fs.PathError{Op: "read", Path: p, Err: err}
		}
		return fmt.Errorf("session settings not read: %w", err)
	}
	if a.cfg == nil {
		a.cfg = config.DefaultConfig()
	}
	if errors.Is(err, fs.ErrNotExist) {
		raw = config.DefaultConfigBytes()
		_ = home.WriteFile(p, raw, home.ModeFile)
	} else if err != nil {
		a.notes = append(a.notes, fmt.Sprintf("[harness] config.json is not valid JSON (%v); the previous settings stay in effect.", err))
		return nil
	}
	user, err := config.ParseDoc(raw)
	if err == nil {
		err = ValidateCompaction(user.Get("compaction"))
	}
	if err == nil {
		if pu := user.Get("progress_updates"); pu.Exists() && pu.Type != gjson.True && pu.Type != gjson.False {
			err = errors.New("progress_updates must be true or false")
		}
	}
	var merged *config.Doc
	if err == nil {
		merged, err = config.Merge(config.DefaultConfig(), user)
	}
	if err != nil {
		a.notes = append(a.notes, fmt.Sprintf("[harness] config.json is not valid JSON (%v); the previous settings stay in effect.", err))
		return nil
	}
	a.cfg = merged
	return nil
}

func (a *Agent) transcriptPathForPrompt() string {
	if a.PromptSessionDir != "" {
		d := strings.TrimRight(a.PromptSessionDir, `/\`)
		if strings.Contains(d, "/") {
			return d + "/transcript.json"
		}
		return d + string(filepath.Separator) + "transcript.json"
	}
	return a.session.Transcript()
}

// loadPrompt builds the system prompt from the session's prompt.md. A prompt.md
// that is not there is written with the default; one that is there but cannot
// be read (on Windows: held by another handle past the wait of home.ReadFile)
// is an error naming the file, and the file is left as it is.
func (a *Agent) loadPrompt() error {
	p := a.session.Prompt()
	raw, err := home.ReadFile(p)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		if pe := (*fs.PathError)(nil); !errors.As(err, &pe) {
			err = &fs.PathError{Op: "read", Path: p, Err: err}
		}
		return fmt.Errorf("system prompt not read: %w", err)
	}
	if missing {
		raw = []byte("You are a coding agent.\n")
		_ = os.WriteFile(p, raw, 0o644)
	}
	text := string(raw)
	if a.Profile.StaticPrompt && (missing || strings.Contains(text, "{transcript_path}")) {
		// No prompt of the session's own: the static template, the same for every session.
		text = assets.PromptLocal
		if missing {
			_ = os.WriteFile(p, []byte(text), 0o644)
		}
	}
	if !a.Profile.StaticPrompt {
		text = strings.ReplaceAll(text, "{transcript_path}", a.transcriptPathForPrompt())
		text = strings.ReplaceAll(text, "{image_part}", imagePartName(a.format))
	}
	if a.cfg.Get("progress_updates").Type == gjson.True {
		text += progressPrompt
	}
	if a.WorkspaceNote != "" {
		text = strings.TrimRight(text, "\n") + "\n\n" + a.WorkspaceNote + "\n"
	}
	a.prompt = text
	return nil
}

// Prompt is the system prompt as sent.
func (a *Agent) Prompt() string { return a.prompt }

func (a *Agent) user() string {
	if a.User != "" {
		return a.User
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		name := u.Username
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		return name
	}
	return "the current user"
}

func (a *Agent) tools() []json.RawMessage {
	if a.exec != nil {
		info := a.exec.Describe()
		return toolSpecsNote(a.user(), info.Name, joinNotes(info.Note, a.WorkspaceNote))
	}
	sh, name := a.shell()
	if sh != nil {
		name = sh.Kind.Name()
	}
	return toolSpecsNote(a.user(), name, a.WorkspaceNote)
}

// ResolvedShell is the shell the bash tool runs commands in, or nil when none
// was found.
func (a *Agent) ResolvedShell() *proc.Shell { sh, _ := a.shell(); return sh }

// shell is the shell commands run in: Agent.Shell, else the one the config key
// "shell" selects. "" and "auto" are resolved once per session; a PowerShell
// result is kept in meta.json ("shell") so a resumed session keeps the same
// shell and tool description. It returns nil and the configured name when no
// shell is found (the command then reports why).
func (a *Agent) shell() (*proc.Shell, string) {
	if a.Shell != nil {
		return a.Shell, a.Shell.Kind.Name()
	}
	key := strings.ToLower(strings.TrimSpace(a.cfg.String("shell")))
	if a.shellSel != nil && a.shellKey == key {
		return a.shellSel, key
	}
	name, auto := key, key == "" || key == "auto"
	if rec, ok := a.meta.vals["shell"].(string); ok && auto && rec != "" {
		name = rec
	}
	sh, err := proc.FindShellNamed(name)
	if err != nil && name != key {
		sh, err = proc.FindShellNamed(key)
	}
	if err != nil {
		return nil, key
	}
	a.shellSel, a.shellKey = &sh, key
	if auto && sh.Kind.IsPowerShell() {
		a.meta.set("shell", sh.Kind.Name())
	}
	return a.shellSel, key
}

func (a *Agent) newProvider(format string) (provider.Provider, error) {
	mk := a.NewProvider
	if mk == nil {
		mk = provider.New
	}
	p, err := mk(format)
	if err != nil {
		return nil, err
	}
	if r, ok := p.(*provider.ResponsesProvider); ok {
		r.Steerable = a.Steerable
	}
	return p, nil
}

// summaryProvider is a separate provider for a summary call, so the session's
// provider state (cache breakpoints, transport) is not touched by it.
func (a *Agent) summaryProvider() (provider.Provider, error) {
	mk := a.NewProvider
	if mk == nil {
		mk = provider.New
	}
	p, err := mk(a.format)
	if err != nil {
		return nil, err
	}
	switch q := p.(type) {
	case *provider.ResponsesProvider:
		if o, ok := a.prov.(*provider.ResponsesProvider); ok {
			q.Client = o.Client
		}
	case *provider.ChatProvider:
		if o, ok := a.prov.(*provider.ChatProvider); ok {
			q.Client = o.Client
		}
	case *provider.AnthropicProvider:
		if o, ok := a.prov.(*provider.AnthropicProvider); ok {
			q.Client = o.Client
		}
	}
	return p, nil
}

func (a *Agent) appendNote(text string) {
	a.items = addNote(a.format, a.cfg.String("model"), a.items, text)
}

func (a *Agent) flushNotes() {
	if len(a.notes) > 0 {
		a.appendNote(strings.Join(a.notes, "\n"))
		a.notes = nil
	}
}

// AddNote queues a harness note for the next call.
func (a *Agent) AddNote(text string) { a.notes = append(a.notes, text) }

func (a *Agent) repairToolPairs() (int, error) {
	items, added := transcript.PairCalls(a.format, a.items, transcript.NoResult)
	if added == 0 {
		return 0, nil
	}
	a.items = items
	a.notes = append(a.notes, fmt.Sprintf("[harness] %d tool call(s) had no result because the agent process stopped "+
		"before they returned; each got an error result. Re-run them if still needed.", added))
	a.journal("tool_result_repair", "added", int64(added))
	if err := a.saveTranscript(true); err != nil {
		return added, err
	}
	return added, a.saveMeta()
}

// SaveTranscript writes transcript.json (and, when the API has accepted it, the
// last good copy).
func (a *Agent) SaveTranscript() error { return a.saveTranscript(true) }

func (a *Agent) saveTranscript(good bool) error {
	a.meta.set("transcript_edit_pending", a.editedPending)
	err := a.file.Save(a.items, good && !a.editedPending)
	a.meta.set("transcript_sha", a.file.SHA)
	return err
}

// saveTranscriptMeta writes transcript.json and right after it meta.json, so that
// a process killed in between does not leave meta.json with the sha of an older
// transcript (which a resume would read as an edit by hand).
func (a *Agent) saveTranscriptMeta() error {
	if err := a.saveTranscript(true); err != nil {
		return err
	}
	return a.saveMeta()
}

// SaveMeta writes .state/meta.json.
func (a *Agent) SaveMeta() error { return a.saveMeta() }

func (a *Agent) saveMeta() error {
	a.meta.set("elapsed_s", pyRound(a.unix()-a.mFloat("t0"), 1))
	_, err := home.WriteJSON(a.session.Meta(), []byte(a.meta.dump()), home.ModeFile)
	return err
}

// reloadIfEdited adopts an edited transcript.json. Items appended since the file
// was written (this turn's output and tool results, when the edit happened
// mid-turn through bash) are kept after the edited items.
func (a *Agent) reloadIfEdited(when string) {
	ed, err := a.file.CheckEdited()
	if err != nil || ed == nil {
		return
	}
	before := min(a.file.SavedLen, len(a.items))
	tail := append(transcript.Items(nil), a.items[before:]...)
	if ed.Err != nil {
		a.notes = append(a.notes, fmt.Sprintf("[harness] transcript.json was edited but could not be loaded (%v); the previous transcript is used.", ed.Err))
		return
	}
	old := a.items[:before]
	if a.trace != nil {
		a.trace.Edit(a.turn(), when, old, ed.Items)
	}
	oldNode, newNode := itemsNode(old), itemsNode(ed.Items)
	a.items = append(append(transcript.Items(nil), ed.Items...), tail...)
	a.editedPending = true
	a.mAdd("transcript_edits", 1)
	kept := ""
	if len(tail) > 0 {
		kept = fmt.Sprintf("; the %d items of the current turn were appended after them", len(tail))
	}
	a.notes = append(a.notes, fmt.Sprintf("[harness] loaded your edited transcript.json (%d -> %d items%s).", before, len(ed.Items), kept))
	t0 := a.mInt("last_context_tokens")
	if a.contextEst != nil && *a.contextEst != 0 {
		t0 = *a.contextEst
	}
	t1, ok, i0, i1 := estimateAfterEdit(t0, oldNode, newNode)
	var tokensBefore, tokensAfter any
	if t0 != 0 {
		tokensBefore = t0
	}
	if ok {
		a.contextEst = &t1
		tokensAfter = t1
	} else {
		a.contextEst = nil
	}
	var viewed any
	if when != "between turns" {
		if v := viewedImages(oldNode, newNode); v != nil {
			viewed = v
		}
	}
	a.journal("transcript_edit", "when", when, "items_before", int64(before), "items_after", int64(len(ed.Items)),
		"tail", int64(len(tail)), "bytes_before", int64(a.file.SavedBytes), "bytes_after", int64(len(ed.Raw)),
		"tokens_before", tokensBefore, "tokens_after_est", tokensAfter, "images_before", int64(i0),
		"images_after", int64(i1), "viewed", viewed)
	a.observe("transcript_edit", newObj("when", when, "before", int64(before), "after", int64(len(ed.Items)),
		"bytes_before", int64(a.file.SavedBytes), "bytes_after", int64(len(ed.Raw)), "tokens_before", tokensBefore,
		"tokens_after_est", tokensAfter, "images_before", int64(i0), "images_after", int64(i1), "viewed", viewed))
}

// Sync takes up, between turns, what another process did with this session since
// this one last saved it: that process saved its transcript and its hash in
// meta.json. A person's edit of transcript.json leaves meta.json as it was and is
// taken up as an edit instead.
func (a *Agent) Sync() bool {
	raw, err := home.ReadFile(a.session.Meta())
	if err != nil {
		return false
	}
	theirs := gjson.GetBytes(raw, "transcript_sha").String()
	if theirs == "" || theirs == a.file.SHA {
		return false
	}
	tr, err := home.ReadFile(a.session.Transcript())
	if err != nil || transcript.SHA(tr) != theirs {
		return false
	}
	if _, err := a.loadState(); err != nil {
		return false
	}
	a.contextEst = nil
	return true
}

// loadState resumes after a restart; it reports whether an earlier state existed.
func (a *Agent) loadState() (bool, error) {
	raw, err := home.ReadFile(a.session.Meta())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := parseNode(raw)
	if err != nil || n.kind != 'o' || len(n.keys) == 0 {
		return false, nil
	}
	for i, k := range n.keys {
		a.meta.set(k, fromNode(n.vals[i]))
	}
	pending, _ := a.meta.vals["transcript_edit_pending"].(bool)
	a.editedPending = pending
	if _, err := os.Stat(a.session.Transcript()); err == nil {
		items, err := a.file.Load()
		if err != nil {
			return true, err
		}
		a.items = items
	}
	return true, nil
}

// Start loads state, config and prompt. It reports whether an earlier run of this
// session was resumed.
func (a *Agent) Start() (bool, error) {
	resumed, err := a.loadState()
	if err != nil {
		return resumed, err
	}
	if err := a.loadConfig(); err != nil {
		return resumed, err
	}
	a.selectProfile()
	a.trainLogged = len(a.items)
	format := a.cfg.String("provider")
	if format == "" {
		format = provider.Responses
	}
	p, err := a.newProvider(format)
	if err != nil {
		return resumed, err
	}
	a.mu.Lock()
	a.prov, a.format = p, p.Format()
	a.mu.Unlock()
	if err := a.loadPrompt(); err != nil {
		return resumed, err
	}
	a.shell()
	a.meta.set("src_hash", srcHash())
	if resumed {
		if _, err := a.repairToolPairs(); err != nil {
			return resumed, err
		}
	}
	return resumed, nil
}

// srcHash identifies the running build.
func srcHash() string {
	h := sha256.New()
	h.Write([]byte("freehand/" + Version))
	if bi, ok := debug.ReadBuildInfo(); ok {
		h.Write([]byte(bi.Main.Version))
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" || s.Key == "vcs.modified" {
				h.Write([]byte(s.Key + "=" + s.Value))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// lock takes the session lock for one run or turn.
func (a *Agent) lock() (func(), error) {
	l, err := home.TryLock(a.session.Lock())
	if errors.Is(err, home.ErrLocked) {
		return nil, fmt.Errorf("%w: session %s", ErrSessionBusy, filepath.Base(a.Dir))
	}
	if err != nil {
		return nil, err
	}
	return func() { _ = l.Unlock() }, nil
}

// turnContext makes the context Cancel cancels.
func (a *Agent) turnContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.cancel = cancel
	a.mu.Unlock()
	return ctx, func() {
		a.mu.Lock()
		a.cancel = nil
		a.mu.Unlock()
		cancel()
	}
}

// Cancel stops the running turn: the model response is cut and the running
// command killed; the turn returns the context's error.
func (a *Agent) Cancel() {
	a.mu.Lock()
	c := a.cancel
	a.mu.Unlock()
	if c != nil {
		c()
	}
}

// Run works headless on task.md until the model replies without a tool call or a
// stop condition is reached. It returns the process exit code (1 for error and
// stopped_usage_limit).
func (a *Agent) Run(ctx context.Context) (int, error) {
	unlock, err := a.lock()
	if err != nil {
		return 1, err
	}
	defer unlock()
	ctx, done := a.turnContext(ctx)
	defer done()
	resumed, err := a.Start()
	if err != nil {
		return 1, err
	}
	if !resumed {
		task := "No task given."
		if b, err := os.ReadFile(filepath.Join(a.Dir, "task.md")); err == nil {
			task = string(b)
		}
		a.items = append(append(transcript.Items(nil), a.Prefix...), userItem(a.format, []json.RawMessage{textPart(task)}))
		if err := a.saveTranscriptMeta(); err != nil {
			return 1, err
		}
		a.log(fmt.Sprintf("start: model=%s effort=%s api=%s", a.cfgText("model"), a.cfgText("reasoning_effort"),
			a.cfgText("api_base")))
	} else {
		a.log(fmt.Sprintf("resumed at turn %d (%d items)", a.turn(), len(a.items)))
	}
	status, summary, err := a.RunTurn(ctx, false)
	if err != nil {
		return 1, err
	}
	if err := a.Finish(status, summary); err != nil {
		return 1, err
	}
	if status == StatusError || status == StatusUsageLimit || status == StatusKVExhausted {
		return 1, nil
	}
	return 0, nil
}

// cfgText is a config value as text: strings as they are, null as None.
func (a *Agent) cfgText(key string) string {
	r := a.cfg.Get(key)
	switch r.Type {
	case gjson.String:
		return r.Str
	case gjson.Null:
		return "None"
	case gjson.True:
		return "True"
	case gjson.False:
		return "False"
	case gjson.Number:
		return pyNumber(r.Raw)
	}
	if !r.Exists() {
		return "None"
	}
	return r.Raw
}

// Finish records the end of a headless run: meta status, log/result.md, journal.
func (a *Agent) Finish(status, summary string) error {
	a.meta.set("status", status)
	a.meta.set("finish_summary", summary)
	if err := os.WriteFile(filepath.Join(a.session.LogDir(), "result.md"),
		[]byte("# "+status+"\n\n"+summary+"\n"), 0o644); err != nil {
		return err
	}
	a.journal("finish", "status", status, "summary", clipRunes(summary, 2000))
	if err := a.saveTranscript(true); err != nil {
		return err
	}
	if err := a.saveMeta(); err != nil {
		return err
	}
	cost := "cost unknown"
	if known, ok := a.meta.vals["cost_known"].(bool); !ok || known {
		cost = fmt.Sprintf("$%.2f", a.mFloat("cost_usd"))
	}
	a.log(fmt.Sprintf("finished: %s after %d turns, %s", status, a.turn(), cost))
	return nil
}

// AddUserContext adds, between turns, something the person shares without asking
// for a turn (e.g. the output of a `!command`).
func (a *Agent) AddUserContext(text string) error {
	if a.Profile.reloads() {
		a.reloadIfEdited("between turns")
	}
	a.items = append(a.items, userItem(a.format, []json.RawMessage{textPart(text)}))
	a.journal("user", "text", text, "context_only", true)
	return a.saveTranscriptMeta()
}

// Submit adds the person's message (and Responses-style input_image parts) and
// runs one turn. It returns the status and the reply text or summary. When ctx is
// cancelled (or Cancel is called) it returns the context's error and the turn's
// state stays in memory; call Interrupted to close it.
func (a *Agent) Submit(ctx context.Context, text string, images []json.RawMessage) (string, string, error) {
	unlock, err := a.lock()
	if err != nil {
		return "", "", err
	}
	defer unlock()
	ctx, done := a.turnContext(ctx)
	defer done()
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	a.Sync()
	if a.Profile.reloads() {
		a.reloadIfEdited("between turns")
	}
	a.flushNotes()
	parts := append([]json.RawMessage{textPart(text)}, images...)
	a.items = append(a.items, userItem(a.format, parts))
	a.journal("user", "text", text, "images", int64(len(images)))
	a.meta.set("status", "running")
	if err := a.saveTranscriptMeta(); err != nil {
		return "", "", err
	}
	status, summary, err := a.RunTurn(ctx, true)
	if err != nil {
		return "", "", err
	}
	if status == StatusReplied || status == StatusDone {
		a.meta.set("status", "idle")
		a.meta.set("finish_summary", nil)
	} else {
		a.meta.set("status", status)
		a.meta.set("finish_summary", summary)
	}
	if status == StatusError {
		a.journal("turn_end", "status", status, "summary", summary)
	}
	return status, summary, a.saveMeta()
}

// Interrupted closes a turn the person stopped: tool calls left without a result
// get one, so the transcript stays valid, and the model is told.
func (a *Agent) Interrupted() error {
	for _, id := range transcript.OpenCalls(a.format, a.items) {
		a.items = append(a.items, toolResult(a.format, id, interruptedResult))
	}
	a.notes = append(a.notes, "[harness] the user interrupted your previous turn.")
	a.journal("interrupt")
	a.meta.set("status", "idle")
	if err := a.saveTranscript(true); err != nil {
		return err
	}
	return a.saveMeta()
}

// ---- inbox ----------------------------------------------------------------------------------------------------- //

// QueueMessage keeps a whole message for the next call. A text-only message also
// goes into the running response when the call in flight can be steered.
func (a *Agent) QueueMessage(text string, images []json.RawMessage) {
	a.mu.Lock()
	a.inbox = append(a.inbox, queued{text, append([]json.RawMessage(nil), images...)})
	// A later text steer must not overtake an image waiting for the next call.
	var steer provider.Provider
	if a.calling != nil {
		steer = a.calling
		for _, q := range a.inbox {
			if len(q.images) > 0 {
				steer = nil
			}
		}
	}
	a.mu.Unlock()
	if steer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = steer.Steer(ctx, text)
		cancel()
	}
}

// Unqueue takes back the latest matching queued message, unless the running
// response may already have it.
func (a *Agent) Unqueue(text string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.inbox) - 1; i >= 0; i-- {
		if a.inbox[i].text == text {
			if a.calling != nil && len(a.inbox[i].images) == 0 {
				return false
			}
			a.inbox = append(a.inbox[:i:i], a.inbox[i+1:]...)
			return true
		}
	}
	return false
}

// takePending takes the queued messages in delivery order.
func (a *Agent) takePending() []queued {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.inbox
	a.inbox = nil
	return out
}

// steered moves messages the running response took in mid-turn out of the inbox
// and into the journal where they went in.
func (a *Agent) steered(texts []string) {
	a.mu.Lock()
	for _, t := range texts {
		for i, q := range a.inbox {
			if q.text == t && len(q.images) == 0 {
				a.inbox = append(a.inbox[:i:i], a.inbox[i+1:]...)
				break
			}
		}
	}
	a.mu.Unlock()
	for _, t := range texts {
		a.journal("user", "text", t, "queued", true, "steered", true)
		a.observe("delivered", newObj("text", t, "steered", true))
	}
}

// ---- model ----------------------------------------------------------------------------------------------------- //

type needLoginError struct{ err error }

func (e *needLoginError) Error() string        { return e.err.Error() }
func (e *needLoginError) Unwrap() error        { return e.err }
func (e *needLoginError) Is(target error) bool { return target == provider.ErrNeedLogin }

func wrapAuth(err error) error {
	if errors.Is(err, auth.ErrNeedLogin) {
		return &needLoginError{err}
	}
	return err
}

// credentials are the secret for the next call and which credential it is.
func (a *Agent) credentials(ctx context.Context, force bool) (provider.Credentials, error) {
	if a.Credentials != nil {
		return a.Credentials(ctx, force)
	}
	mode := a.cfg.String("auth")
	if mode == "" {
		mode = "auto"
	}
	if mode == "google" {
		tok, err := auth.GoogleToken(ctx, force)
		if err != nil {
			return provider.Credentials{}, wrapAuth(err)
		}
		return provider.Credentials{Token: tok, Kind: "google"}, nil
	}
	if a.planSigns(mode) {
		tok, err := auth.NewStore().AccessToken(ctx, force)
		if err != nil {
			return provider.Credentials{}, wrapAuth(err)
		}
		return provider.Credentials{Token: tok, Kind: "chatgpt"}, nil
	}
	if mode == "auto" || mode == "api_key" {
		env := a.cfg.String("api_key_env")
		if env == "" {
			env = config.DefaultsOf(a.format).APIKeyEnv
		}
		if key := auth.APIKey(env); key != "" {
			return provider.Credentials{Token: key, Kind: "api_key"}, nil
		}
	}
	return provider.Credentials{Kind: "none"}, nil
}

// planSigns reports whether the ChatGPT sign-in signs this session's calls: only
// OpenAI's own address gets it, and not when the config names a key of its own.
func (a *Agent) planSigns(mode string) bool {
	if a.format != provider.Responses {
		return false
	}
	if mode != "auto" {
		return mode == "chatgpt"
	}
	def := config.DefaultsOf(provider.Responses)
	base := a.cfg.String("api_base")
	if base == "" {
		base = def.APIBase
	}
	if strings.TrimRight(base, "/") != strings.TrimRight(def.APIBase, "/") {
		return false
	}
	if env := a.cfg.String("api_key_env"); env != "" && env != def.APIKeyEnv && auth.APIKey(env) != "" {
		return false
	}
	return auth.NewStore().HasLogin()
}

// summaryCall is the input of a compaction summary call.
type summaryCall struct {
	prov  provider.Provider
	items transcript.Items
	cfg   *config.Doc
	// sameRequest keeps the session's prompt and tools, so the call extends the
	// cached prefix of the session's own requests.
	sameRequest bool
}

func (a *Agent) callModel(ctx context.Context, sc *summaryCall) (*provider.Response, error) {
	p, items, prompt, tools, cfg := a.prov, a.items, a.prompt, a.tools(), a.cfg
	if sc != nil {
		p, items, prompt, tools, cfg = sc.prov, sc.items, compactionSystem, []json.RawMessage{}, sc.cfg
		if sc.sameRequest {
			prompt, tools = a.prompt, a.tools()
		}
	}
	req := &provider.Request{
		Items: items, Prompt: prompt, Tools: tools, Config: cfg, SessionID: a.SessionID(),
		UserAgent: "freehand/" + Version, EditedPending: a.editedPending, LoraAdapter: a.LoraAdapter,
	}
	req.Hooks = provider.Hooks{
		Credentials: func(ctx context.Context, force bool) (provider.Credentials, error) {
			c, err := a.credentials(ctx, force)
			if err == nil {
				a.meta.set("auth", c.Kind)
			}
			return c, err
		},
		OnSend: func(body []byte, key string) {
			a.reqN = 0
			if a.trace != nil {
				a.reqN = a.trace.Request(body, key, a.turn(), nil)
			}
			a.sentAt = a.now()
			a.summary, a.summaries, a.chain = "", nil, nil
		},
		OnAttemptFailed: func(err error) {
			if a.trace == nil || a.reqN == 0 {
				return
			}
			fields := []calltrace.Field{{Key: "latency_s", Value: pyRound(a.now().Sub(a.sentAt).Seconds(), 3)},
				{Key: "error_type", Value: fmt.Sprintf("%T", err)}}
			var he *provider.HTTPError
			var sf *provider.StreamFailure
			switch {
			case errors.As(err, &he):
				fields = append(fields, calltrace.Field{Key: "status", Value: he.Status},
					calltrace.Field{Key: "code", Value: nilIfEmpty(provider.ErrorCode(he.Body))},
					calltrace.Field{Key: "error", Value: he.Body})
			case errors.As(err, &sf):
				fields = append(fields, calltrace.Field{Key: "status", Value: nil},
					calltrace.Field{Key: "code", Value: nilIfEmpty(sf.Code)}, calltrace.Field{Key: "error", Value: sf.Body})
			default:
				fields = append(fields, calltrace.Field{Key: "status", Value: nil}, calltrace.Field{Key: "code", Value: nil},
					calltrace.Field{Key: "error", Value: err.Error()})
			}
			a.trace.Response(a.reqN, false, fields...)
		},
		OnRetry: func(info provider.RetryInfo) bool {
			wait := info.Wait.Seconds()
			a.log(fmt.Sprintf("model call failed (%s); retrying in %s (%s retry %d)", info.Reason, pyG(wait), info.Layer,
				info.Attempt))
			var status, maxRetries any
			if info.Status != 0 {
				status = int64(info.Status)
			}
			if info.MaxRetries >= 0 {
				maxRetries = int64(info.MaxRetries)
			}
			a.observe("retry", newObj("reason", info.Reason, "status", status, "wait_s", wait, "attempt", int64(info.Attempt),
				"detail", info.Detail, "layer", info.Layer, "max_retries", maxRetries,
				"retry_at", a.unix()+wait, "waiting_for_network", info.Layer == "connection"))
			if info.Throttle() {
				a.mAdd("throttle_waits", 1)
				a.meta.set("throttle_wait_s", a.mFloat("throttle_wait_s")+wait)
			}
			return true
		},
		Sleep: a.RetrySleep,
		Delay: a.RetryDelay,
	}
	sink := func(ev provider.Event) {
		if ev.Kind == "transport_fallback" {
			g := gjson.ParseBytes(ev.Data)
			a.log(g.Get("message").String() + " " + g.Get("detail").String())
			a.observe("transport_fallback", newObj("message", g.Get("message").String(), "detail", g.Get("detail").String()))
			return
		}
		if ev.Kind == "response.completed" || ev.Kind == "response.incomplete" {
			if r := gjson.GetBytes(ev.Data, "response"); r.IsObject() {
				a.chain = append(a.chain, r)
			}
		}
		if a.compacting || a.checkpointing {
			return
		}
		switch ev.Kind {
		case "response.reasoning_summary_text.delta":
			a.summary += gjson.GetBytes(ev.Data, "delta").String()
		case "response.reasoning_summary_part.done":
			if a.summary != "" {
				if a.trace != nil {
					a.trace.Note(a.reqN, "summary", calltrace.Field{Key: "text", Value: a.summary})
				}
				// A failed attempt's thoughts must not reappear after reloading the conversation.
				a.summaries = append(a.summaries, clipRunes(a.summary, 20000))
				a.summary = ""
			}
		}
		a.observe("stream", newObj("event", ev.Kind, "data", json.RawMessage(ev.Data)))
	}
	a.mu.Lock()
	a.calling = p
	a.mu.Unlock()
	resp, err := p.Call(ctx, req, sink)
	a.mu.Lock()
	a.calling = nil
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if a.trace != nil && a.reqN != 0 {
		fields := []calltrace.Field{{Key: "latency_s", Value: pyRound(resp.Latency.Seconds(), 3)},
			{Key: "status", Value: resp.Status}, {Key: "output", Value: resp.Output},
			{Key: "usage", Value: json.RawMessage(usageObj(resp.Usage).dump())}}
		if resp.Incomplete != nil {
			fields = append(fields, calltrace.Field{Key: "incomplete_details", Value: resp.Incomplete})
		}
		if resp.Refusal != nil {
			fields = append(fields, calltrace.Field{Key: "refusal", Value: resp.Refusal})
		}
		a.trace.Response(a.reqN, true, fields...)
	}
	for _, s := range a.summaries {
		a.journal("reasoning", "text", s)
	}
	a.summaries = nil
	return resp, nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// pyG formats seconds the way %g does.
func pyG(f float64) string {
	s := fmt.Sprintf("%g", f)
	return s + "s"
}

func usageObj(u provider.Usage) *obj {
	o := newObj("input_tokens", u.InputTokens,
		"input_tokens_details", newObj("cached_tokens", u.CachedTokens, "cache_write_tokens", u.CacheWriteTokens),
		"output_tokens", u.OutputTokens,
		"output_tokens_details", newObj("reasoning_tokens", u.ReasoningTokens))
	if u.CostUSD != nil {
		o.set("cost_usd", *u.CostUSD)
	}
	return o
}

// usageOf reads a Responses usage object.
func usageOf(u gjson.Result) provider.Usage {
	out := provider.Usage{InputTokens: u.Get("input_tokens").Int(), OutputTokens: u.Get("output_tokens").Int(),
		CachedTokens:     u.Get("input_tokens_details.cached_tokens").Int(),
		CacheWriteTokens: u.Get("input_tokens_details.cache_write_tokens").Int(),
		ReasoningTokens:  u.Get("output_tokens_details.reasoning_tokens").Int()}
	if c := u.Get("cost_usd"); c.Type == gjson.Number {
		v := c.Float()
		out.CostUSD = &v
	}
	return out
}

// accounting is what account needs of one response.
type accounting struct {
	model, status string
	usage         provider.Usage
	latency       time.Duration
	incomplete    json.RawMessage
}

func (a *Agent) pricing() *Pricing {
	if pr := a.cfg.Get("pricing_per_token"); pr.IsObject() && len(pr.Map()) > 0 {
		p := pricingOf(pr)
		return &p
	}
	model := a.cfgText("model")
	if p, ok := PricingTable[BaseModel(model)]; ok {
		return &p
	}
	return cachedPricing(model)
}

// account adds one response's tokens and cost to meta and journals it.
func (a *Agent) account(r accounting) {
	u := r.usage
	inp, cached, written, out, reasoning := u.InputTokens, u.CachedTokens, u.CacheWriteTokens, u.OutputTokens, u.ReasoningTokens
	var cost float64
	var costField any
	if pr := a.pricing(); pr != nil {
		cost = pr.cost(inp, cached, written, out)
		costField = pyRound(cost, 6)
	} else if u.CostUSD != nil {
		cost = *u.CostUSD
		costField = pyRound(cost, 6)
	} else {
		a.meta.set("cost_known", false)
	}
	a.mAdd("model_calls", 1)
	a.mAdd("input_tokens", inp)
	a.mAdd("cached_tokens", cached)
	a.mAdd("cache_write_tokens", written)
	a.mAdd("output_tokens", out)
	a.mAdd("reasoning_tokens", reasoning)
	a.meta.set("cost_usd", pyRound(a.mFloat("cost_usd")+cost, 6))
	a.meta.set("last_context_tokens", inp)
	a.contextEst = nil
	lat := r.latency.Seconds()
	a.meta.set("model_latency_s", pyRound(a.mFloat("model_latency_s")+lat, 1))
	kv := []any{"request", nilIfZero(a.reqN), "model", nilIfEmpty(r.model), "request_model", a.cfgText("model")}
	if a.compacting {
		kv = append(kv, "purpose", "compaction")
	} else if a.checkpointing {
		kv = append(kv, "purpose", "checkpoint")
	}
	var incomplete any
	if r.incomplete != nil {
		incomplete = r.incomplete
	}
	kv = append(kv, "status", nilIfEmpty(r.status), "input_tokens", inp, "cached_tokens", cached,
		"cache_write_tokens", written, "output_tokens", out, "reasoning_tokens", reasoning, "cost_usd", costField,
		"latency_s", pyRound(lat, 1), "incomplete", incomplete)
	a.journal("model_call", kv...)
}

func nilIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return int64(n)
}

// accountResponse accounts a response; for a steered WebSocket chain each earlier
// response of the chain is accounted first, on its own.
func (a *Agent) accountResponse(resp *provider.Response, chain []gjson.Result) {
	final := accounting{model: resp.Model, status: resp.Status, usage: resp.Usage, latency: resp.Latency,
		incomplete: resp.Incomplete}
	if resp.Transport == "websocket" && len(chain) > 1 {
		for _, r := range chain[:len(chain)-1] {
			var inc json.RawMessage
			if i := r.Get("incomplete_details"); i.Exists() && i.Type != gjson.Null {
				inc = json.RawMessage(i.Raw)
			}
			a.account(accounting{model: r.Get("model").String(), status: r.Get("status").String(),
				usage: usageOf(r.Get("usage")), incomplete: inc})
		}
		final.usage = usageOf(chain[len(chain)-1].Get("usage"))
	}
	a.steered(resp.Steered)
	a.account(final)
}

var (
	effortErr    = regexp.MustCompile(`(?i)\beffort\b|\breasoning_effort\b`)
	unpairedErr  = regexp.MustCompile("(?i)`tool_use` ids were found without `tool_result` blocks|No tool output found for function call|must be followed by tool messages responding to each|number of function response parts|not the same number of function calls and responses")
	imageErr     = regexp.MustCompile(`(?i)image|vision|multimodal`)
	reasoningErr = regexp.MustCompile(`(?i)reasoning|encrypted|thinking|signature|thought`)
	urlAtEnd     = regexp.MustCompile(`https?://\S+$`)
)

// FailureText says what a failed model call means in words the person can act on.
func (a *Agent) FailureText(e *provider.ModelError) string {
	host := "the service"
	if u, err := url.Parse(a.cfg.String("api_base")); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	detail := e.Body
	if e.Status != 0 {
		detail = provider.ErrorDetail(e.Body)
	}
	if !strings.HasSuffix(detail, ".") && !strings.HasSuffix(detail, "!") && !strings.HasSuffix(detail, "?") &&
		!urlAtEnd.MatchString(detail) {
		detail += "."
	}
	chatgpt := a.meta.vals["auth"] == "chatgpt"
	env := a.cfg.String("api_key_env")
	if env == "" {
		env = config.DefaultsOf(a.format).APIKeyEnv
	}
	retried := ""
	if e.RetriedFor > 0 {
		retried = fmt.Sprintf(", still after retrying for %.0fs", e.RetriedFor.Seconds())
	}
	switch s := e.Status; {
	case s == 0:
		return fmt.Sprintf("No answer from %s%s: %s", host, retried, detail)
	case s == 401:
		if chatgpt {
			return fmt.Sprintf("%s did not accept the ChatGPT sign-in (HTTP 401): %s Run %s to sign in again.", host, detail, a.LoginHint)
		}
		return fmt.Sprintf("%s did not accept the API key (HTTP 401): %s Check the key in $%s, or save a new one with %s.",
			host, detail, env, a.LoginHint)
	case s == 402 || e.Code == "insufficient_quota":
		return fmt.Sprintf("%s says the account has no credit or quota left (HTTP %d): %s", host, s, detail)
	case s == 403:
		return fmt.Sprintf("%s refused the request (HTTP 403): %s", host, detail)
	case s == 404:
		return fmt.Sprintf("%s does not know the model %s or the address (HTTP 404): %s Pick another model with /model, or check api_base.",
			host, a.cfgText("model"), detail)
	case s == 413:
		return fmt.Sprintf("The request is too large for %s (HTTP 413): %s", host, detail)
	case s == 429:
		return fmt.Sprintf("%s is limiting requests from this account (HTTP 429)%s: %s", host, retried, detail)
	case s >= 500:
		return fmt.Sprintf("%s is failing (HTTP %d)%s: %s", host, s, retried, detail)
	case s == 200:
		return fmt.Sprintf("%s sent a reply that could not be read%s: %s", host, retried, detail)
	}
	return fmt.Sprintf("%s answered HTTP %d: %s", host, e.Status, detail)
}

func (a *Agent) contextFullText() string {
	window := ""
	if w := a.cfg.Get("context_window"); w.Type == gjson.Number && w.Int() != 0 {
		window = " of " + commas(w.Int())
	}
	return fmt.Sprintf("the context no longer fits the model's window%s tokens (last request: %s tokens before this turn)",
		window, commas(a.mInt("last_context_tokens")))
}

// handleRefusal ends the turn on a response a safety classifier stopped: none of
// it is kept or run. It returns what the person is told, or "".
func (a *Agent) handleRefusal(resp *provider.Response) string {
	if resp.Refusal == nil {
		return ""
	}
	details := mustNode(resp.Refusal)
	category := details.get("category")
	out := gjson.ParseBytes(resp.Output)
	discarded := int64(len(out.Array()))
	if out.IsObject() {
		discarded = int64(len(out.Map()))
	}
	a.journal("refusal", "details", details, "discarded_blocks", discarded)
	if a.trace != nil {
		var cat any
		if category.isStr() {
			cat = category.s
		}
		a.trace.Note(a.reqN, "refusal", calltrace.Field{Key: "category", Value: cat},
			calltrace.Field{Key: "discarded_blocks", Value: discarded})
	}
	label := "unknown"
	if category.truthy() {
		label = valueString(category)
	}
	a.log(fmt.Sprintf("classifier refusal [%s] on %s: stopped", label, a.cfgText("model")))
	msg := "the model's safety classifier declined this turn"
	if category.truthy() {
		msg += " (" + valueString(category) + ")"
	}
	return msg + "; nothing from that response was kept or run"
}

// StatusLine is the one-line status appended after every turn.
func (a *Agent) StatusLine() string {
	cost := ""
	if known, ok := a.meta.vals["cost_known"].(bool); !ok || known {
		cost = fmt.Sprintf(" | $%.2f", a.mFloat("cost_usd"))
	}
	window := ""
	if w := a.cfg.Get("context_window"); truthyResult(w) {
		window = " / " + commas(w.Int())
	}
	return fmt.Sprintf("[harness] turn %d | context %s%s tokens | total in %s (cached %s) out %s%s | %.1f min elapsed",
		a.turn(), commas(a.mInt("last_context_tokens")), window, commas(a.mInt("input_tokens")),
		commas(a.mInt("cached_tokens")), commas(a.mInt("output_tokens")), cost, (a.unix()-a.mFloat("t0"))/60)
}

func truthyResult(r gjson.Result) bool {
	switch r.Type {
	case gjson.True:
		return true
	case gjson.Number:
		return r.Num != 0
	case gjson.String:
		return r.Str != ""
	case gjson.JSON:
		return r.Raw != "[]" && r.Raw != "{}"
	}
	return false
}

// RunTurn calls the model and runs its tools until the turn ends; it returns
// (status, summary). A turn ends when the model replies without a tool call (the
// reply; status "done" headless, "replied" interactive) or a stop condition is
// reached. A cancelled ctx returns its error with the turn's state in memory.
func (a *Agent) RunTurn(ctx context.Context, interactive bool) (string, string, error) {
	if err := a.StartExecutor(ctx); err != nil {
		return "", "", err
	}
	startTurn := a.turn()
	empty := 0
	var progress *reminder
	if a.cfg.Get("progress_updates").Type == gjson.True {
		progress = newReminder(a.now)
	}
	overflowCompacted := false
	for {
		maxTurns := int64(1_000_000_000)
		if mt := a.cfg.Get("max_turns"); truthyResult(mt) {
			maxTurns = mt.Int()
		}
		if int64(a.turn()-startTurn) >= maxTurns {
			return StatusMaxTurns, fmt.Sprintf("max_turns=%s reached", a.cfgText("max_turns")), nil
		}
		if a.costExceeded() {
			return StatusMaxCost, fmt.Sprintf("max_cost_usd=%s reached", a.cfgText("max_cost_usd")), nil
		}
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		if a.Profile.reloads() {
			a.reloadIfEdited("before the call")
		}
		a.flushNotes()
		for _, q := range a.takePending() {
			a.items = append(a.items, userItem(a.format, append([]json.RawMessage{textPart(q.text)}, q.images...)))
			a.journal("user", "text", q.text, "queued", true, "images", int64(len(q.images)))
			imgs := make([]any, len(q.images))
			for i, im := range q.images {
				imgs[i] = im
			}
			a.observe("delivered", newObj("text", q.text, "images", imgs))
		}
		a.mAdd("turn", 1)
		if !overflowCompacted && a.Profile.compacts() {
			if _, err := a.compact(ctx, false); err != nil {
				return "", "", err
			}
		}
		if a.costExceeded() {
			return StatusMaxCost, fmt.Sprintf("max_cost_usd=%s reached", a.cfgText("max_cost_usd")), nil
		}
		if progress != nil {
			if note := progress.note(); note != "" {
				a.appendNote(note)
				a.journal("progress_reminder", "count", int64(progress.sent))
				if err := a.saveTranscriptMeta(); err != nil {
					return "", "", err
				}
			}
		}
		a.observe("model_call", newObj("turn", a.mInt("turn")))
		compaction := compactionOf(a.cfg)
		var checkpoint *obj
		if compaction.Enabled {
			checkpoint = a.usageCheckpoint()
		}
		resp, err := a.callModel(ctx, nil)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			if errors.Is(err, provider.ErrNeedLogin) {
				return StatusError, err.Error(), nil
			}
			if errors.Is(err, provider.ErrNoAdapter) {
				return StatusError, a.noAdapterText(err), nil
			}
			if errors.Is(err, provider.ErrKVExhausted) {
				if a.Profile.Checkpoint == nil || a.checkpointed {
					return StatusKVExhausted, a.kvExhaustedText(), nil
				}
				if err := a.checkpoint(ctx, "kv_exhausted"); err != nil {
					return "", "", err
				}
				continue
			}
			var me *provider.ModelError
			if !errors.As(err, &me) {
				return "", "", err
			}
			status, summary, retry, err := a.recover(ctx, me, compaction.Enabled, &overflowCompacted)
			if err != nil {
				return "", "", err
			}
			if retry {
				continue
			}
			return status, summary, nil
		}
		a.editedPending = false // the API accepted what was sent
		a.checkpointed = false
		a.accountResponse(resp, a.chain)
		overflowCompacted = false
		if checkpoint != nil {
			checkpoint.set("tokens", a.mInt("last_context_tokens"))
			a.meta.set("compaction_usage", checkpoint)
		}
		if refused := a.handleRefusal(resp); refused != "" {
			if err := a.saveTranscript(true); err != nil {
				return "", "", err
			}
			return StatusRefusal, refused, a.saveMeta()
		}
		keep := true
		if r := a.cfg.Get("keep_reasoning_items"); r.Exists() {
			keep = truthyResult(r)
		}
		newItems, calls, reply := a.prov.Digest(resp, keep)
		if len(calls) == 0 && trimSpace(reply) == "" && resp.Status != "incomplete" {
			// A completed request can still contain no answer: retried without adding empty
			// assistant turns or notes; the trace and usage keep every attempt.
			empty++
			for _, it := range newItems {
				if mustNode(it).get("role").str() == "user" {
					a.items = append(a.items, it)
				}
			}
			if err := a.saveTranscript(true); err != nil {
				return "", "", err
			}
			if err := a.saveMeta(); err != nil {
				return "", "", err
			}
			if empty >= 3 {
				return StatusError, "the model returned no assistant text or tool calls in 3 consecutive responses; " +
					"no final answer was received", nil
			}
			a.log(fmt.Sprintf("model returned no assistant text or tool calls; retrying in 0.2s (%d/2)", empty))
			a.observe("retry", newObj("reason", "the model sent an empty reply", "status", nil, "wait_s", retryDelay.Seconds(),
				"attempt", int64(empty), "max_retries", int64(2), "layer", "empty"))
			if err := a.sleep(ctx, retryDelay); err != nil {
				return "", "", err
			}
			continue
		}
		empty = 0
		if progress != nil {
			progress.observe(reply)
		}
		a.items = append(a.items, newItems...)
		a.writeTrain(resp)
		if resp.Status == "incomplete" {
			inc := "null"
			if resp.Incomplete != nil {
				inc = mustNode(resp.Incomplete).dump(pyOpts{ascii: true})
			}
			a.notes = append(a.notes, "[harness] the model response was cut off: "+inc)
		}
		if reply != "" {
			a.journal("assistant", "text", reply)
		}
		for k, call := range calls {
			if err := ctx.Err(); err != nil {
				return "", "", err
			}
			if err := a.runCall(ctx, call, k+1, resp); err != nil {
				return "", "", err
			}
		}
		if a.Profile.reloads() {
			a.reloadIfEdited("mid-turn") // edited through bash during this turn: the edit is kept
		}
		a.flushNotes() // so transcript.json is exactly what the next call sends
		if r := a.cfg.Get("status_line"); !r.Exists() || truthyResult(r) {
			a.appendNote(a.StatusLine())
		}
		if err := a.saveTranscript(true); err != nil {
			return "", "", err
		}
		if err := a.saveMeta(); err != nil {
			return "", "", err
		}
		a.log(a.StatusLine()[10:] + fmt.Sprintf(" | %d tool calls | %d items", len(calls), len(a.items)))
		a.writeTrain(nil)
		if a.checkpointDue(resp.Usage.InputTokens) {
			if err := a.checkpoint(ctx, "threshold"); err != nil {
				return "", "", err
			}
		}
		// A reply cut off by the output limit is not the model's decision to stop: it gets another call.
		if len(calls) == 0 && resp.Status != "incomplete" {
			if interactive {
				return StatusReplied, reply, nil
			}
			return StatusDone, reply, nil
		}
	}
}

func (a *Agent) sleep(ctx context.Context, d time.Duration) error {
	if a.RetrySleep != nil {
		return a.RetrySleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Agent) costExceeded() bool {
	mc := a.cfg.Get("max_cost_usd")
	return truthyResult(mc) && a.mFloat("cost_usd") >= mc.Float()
}

// recover handles a failed model call: it either repairs the transcript so the
// call can be retried (retry true) or ends the turn with a status.
func (a *Agent) recover(ctx context.Context, me *provider.ModelError, compaction bool, overflowCompacted *bool) (status, summary string, retry bool, err error) {
	// An effort validation error cannot be repaired by rewriting the conversation or dropping thinking.
	if me.Status == 400 && effortErr.MatchString(me.Body) {
		return StatusError, a.FailureText(me), false, nil
	}
	if compaction && provider.Overflow(me.Status, me.Code, me.Body) {
		if !*overflowCompacted && a.Profile.compacts() {
			ok, err := a.compact(ctx, true)
			if err != nil {
				return "", "", false, err
			}
			if ok {
				*overflowCompacted = true
				return "", "", true, nil
			}
		}
		return StatusContextFull, a.contextFullText(), false, nil
	}
	if a.Profile.AppendOnly && a.Profile.Checkpoint != nil && rewritingError(me) {
		// Sent messages are never changed in this profile: the rejected chain is
		// archived and the run goes on in a new one, once until a call succeeds.
		if a.checkpointed {
			return StatusError, a.FailureText(me), false, nil
		}
		a.journal("recover_checkpoint", "error", clipRunes(me.Body, 1500))
		if err := a.checkpoint(ctx, "api_error"); err != nil {
			return "", "", false, err
		}
		return "", "", true, nil
	}
	if a.editedPending && me.RejectsTranscriptEdit() {
		if good, lerr := a.file.LoadLastGood(); lerr == nil {
			a.items = good
			reason := "stream validation"
			if me.Status == 400 || me.Status == 422 {
				reason = fmt.Sprintf("HTTP %d", me.Status)
			}
			a.appendNote(fmt.Sprintf("[harness] the API rejected your edited transcript (%s); "+
				"the last accepted transcript was restored. Error: %s", reason, clipRunes(me.Body, 1500)))
			a.journal("transcript_revert", "error", clipRunes(me.Body, 1500))
			a.editedPending = false
			return "", "", true, a.saveBoth()
		}
	}
	if me.Status == 400 && unpairedErr.MatchString(me.Body) {
		added, err := a.repairToolPairs()
		if err != nil {
			return "", "", false, err
		}
		if added > 0 {
			return "", "", true, nil
		}
	}
	if ((me.Status == 400 || me.Status == 422) && imageErr.MatchString(me.Body)) ||
		(me.Status == 200 && provider.ImageInputError(me.Body)) {
		if stripImages(a.format, a.items) > 0 {
			// A rejected image poisons every later request: the attachments go, the run goes on.
			if me.Status == 400 || me.Status == 422 {
				a.appendNote(fmt.Sprintf("[harness] the API rejected an attached image (HTTP %d), "+
					"so every image attached so far was removed from your transcript. "+
					"Inspect such files with bash before viewing them. Error: ", me.Status) + clipRunes(me.Body, 1000))
			}
			a.journal("image_strip", "error", clipRunes(me.Body, 1000))
			return "", "", true, a.saveBoth()
		}
	}
	if me.Status == 400 && reasoningErr.MatchString(me.Body) {
		items, n := stripReasoning(a.format, a.items)
		if n > 0 {
			// Encrypted reasoning only verifies for the model that produced it, e.g. after a model switch.
			a.items = items
			a.appendNote("[harness] the API rejected earlier reasoning items (HTTP 400), so " +
				"they were removed from your transcript. Error: " + clipRunes(me.Body, 1000))
			a.journal("reasoning_strip", "error", clipRunes(me.Body, 1000))
			return "", "", true, a.saveBoth()
		}
	}
	if me.Code == provider.UsageLimitCode {
		return StatusUsageLimit, "Usage limit reached on your ChatGPT plan (or on Freehand's share of it). Manage usage: " +
			auth.UsageURL, false, nil
	}
	if me.ContextFull() {
		return StatusContextFull, a.contextFullText(), false, nil
	}
	return StatusError, a.FailureText(me), false, nil
}

// rewritingError reports whether the usual repair of me would change messages
// that were already sent (missing tool results, stripped images or reasoning).
// The revert to the last accepted transcript needs a model edit, which an
// append-only profile never reads.
func rewritingError(me *provider.ModelError) bool {
	switch {
	case me.Status == 400 && unpairedErr.MatchString(me.Body):
		return true
	case (me.Status == 400 || me.Status == 422) && imageErr.MatchString(me.Body):
		return true
	case me.Status == 200 && provider.ImageInputError(me.Body):
		return true
	case me.Status == 400 && reasoningErr.MatchString(me.Body):
		return true
	}
	return false
}

func (a *Agent) saveBoth() error {
	if err := a.saveTranscript(true); err != nil {
		return err
	}
	return a.saveMeta()
}

// invalidArguments says why a tool call cannot run as given, or "".
func invalidArguments(name string, args *node) string {
	if args.kind != 'o' {
		return name + ": arguments must be a JSON object; nothing was run"
	}
	if name == "bash" {
		if !args.get("command").isStr() {
			return name + ": missing or invalid argument(s) command; nothing was run. Received: " +
				clipRunes(args.dump(pyOpts{ascii: true}), 500)
		}
		t := args.get("timeout_s")
		if t != nil && t.kind != 'z' {
			digits := t.isStr() && strings.TrimSpace(t.s) != "" && strings.Trim(strings.TrimSpace(t.s), "0123456789") == ""
			if !(t.kind == 'n' || t.kind == 't' || t.kind == 'f' || digits) {
				return "bash: timeout_s must be a number of seconds; nothing was run"
			}
		}
	}
	return ""
}

// runCall runs one tool call and appends its result.
func (a *Agent) runCall(ctx context.Context, call provider.ToolCall, k int, resp *provider.Response) error {
	name := call.Name
	argText := call.Arguments
	if argText == "" {
		argText = "{}"
	}
	args, perr := parseNode([]byte(argText))
	result, has := "", false
	if perr != nil {
		args = &node{kind: 'o'}
		result, has = fmt.Sprintf("%s: arguments are not valid JSON (%v)", name, perr), true
	} else if a.format == provider.Anthropic && resp.Incomplete != nil {
		result, has = "the response was cut off before this call was complete; it was not run", true
	} else if msg := invalidArguments(name, args); msg != "" {
		result, has = msg, true
	}
	a.mAdd("tool_calls", 1)
	a.journal("tool_call", "tool", name, "args", args.dump(pyOpts{}))
	var output any
	if name == "bash" && !has {
		output = a.outPath(k)
	}
	a.observe("tool_start", newObj("name", name, "args", args, "output", output))
	if err := ctx.Err(); err != nil {
		return err
	}
	if !has {
		if name == "bash" {
			r, err := a.toolBash(ctx, args, k)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r = fmt.Sprintf("%s: the tool call failed (%v)", name, err)
				a.journal("tool_error", "tool", name, "error", clipRunes(r, 3000))
			}
			result = r
		} else {
			result = "unknown tool " + name
		}
	}
	id := json.RawMessage(pyStr(call.CallID))
	a.items = append(a.items, toolResult(a.format, id, result))
	a.observe("tool_end", newObj("name", name, "args", args, "result", result))
	return nil
}

func (a *Agent) outPath(k int) string {
	return tool.OutPath(filepath.Join(a.session.LogDir(), "outputs"), a.turn(), k)
}

func (a *Agent) toolBash(ctx context.Context, args *node, k int) (string, error) {
	var timeout any
	if t := args.get("timeout_s"); t != nil && t.kind != 'z' {
		switch t.kind {
		case 'n':
			timeout = json.Number(t.s)
		case 's':
			timeout = t.s
		case 't':
			timeout = true
		case 'f':
			timeout = false
		}
	}
	cfgTimeout := 0.0
	if bt := a.cfg.Get("bash_timeout_s"); truthyResult(bt) {
		cfgTimeout = bt.Float()
	}
	workdir := a.cfg.String("workdir")
	if workdir == "" {
		workdir = tool.DefaultWorkdir
	}
	var policy *tool.EnvPolicy
	if p := a.cfg.Get("shell_environment_policy"); p.IsObject() {
		var ep tool.EnvPolicy
		if json.Unmarshal([]byte(p.Raw), &ep) == nil {
			policy = &ep
		}
	}
	maxChars := 0
	if mc := a.cfg.Get("tool_output_max_chars"); truthyResult(mc) {
		maxChars = int(mc.Int())
	}
	command := args.get("command").str()
	sh, _ := a.shell()
	res, err := tool.Bash(ctx, tool.BashRequest{
		Command: command, Timeout: timeout, ConfigTimeoutS: cfgTimeout, Workdir: workdir, OutFile: a.outPath(k),
		EnvPolicy: policy, SessionDir: a.Dir, MaxChars: maxChars, PreBash: a.PreBash, PostBash: a.PostBash,
		Shell: sh, ShellName: a.cfg.String("shell"), Filter: a.filter, Executor: a.exec,
	})
	if err != nil {
		return "", err
	}
	if res.Ran {
		a.mAdd("bash_calls", 1)
		a.journal("tool_result", "tool", "bash", "exit_code", int64(res.ExitCode), "killed", res.Killed,
			"duration_s", pyRound(res.Duration.Seconds(), 1), "chars", int64(res.Chars), "output", res.OutFile)
	}
	return res.Text, nil
}

// ---- compaction ------------------------------------------------------------------------------------------------ //

func (a *Agent) requestFingerprint() string {
	model := &node{kind: 'z'}
	if m := a.cfg.Get("model"); m.Exists() {
		model = mustNode([]byte(m.Raw))
	}
	tools := &node{kind: 'a', elems: []*node{}}
	for _, t := range a.tools() {
		tools.elems = append(tools.elems, mustNode(t))
	}
	return fingerprint(&node{kind: 'a', elems: []*node{model, strNode(a.format), strNode(a.prompt), tools}})
}

func (a *Agent) usageCheckpoint() *obj {
	return newObj("count", int64(len(a.items)), "prefix", fingerprint(itemsNode(a.items)), "request", a.requestFingerprint())
}

func (a *Agent) toolsEstimate() int64 {
	tools := &node{kind: 'a', elems: []*node{}}
	for _, t := range a.tools() {
		tools.elems = append(tools.elems, mustNode(t))
	}
	return estimateNode(tools)
}

// contextTokens estimates the context: the last request's usage plus what was
// added since, when that request had the same prefix and settings; otherwise an
// estimate of everything.
func (a *Agent) contextTokens() int64 {
	if b, ok := a.meta.vals["compaction_usage"].(*obj); ok {
		num := func(k string) int64 {
			switch v := b.vals[k].(type) {
			case int64:
				return v
			case float64:
				return int64(v)
			}
			return 0
		}
		count, tokens := num("count"), num("tokens")
		prefix, _ := b.vals["prefix"].(string)
		request, _ := b.vals["request"].(string)
		if tokens > 0 && count <= int64(len(a.items)) && prefix == fingerprint(itemsNode(a.items[:count])) &&
			request == a.requestFingerprint() {
			return tokens + estimateItems(a.items[count:])
		}
	}
	return estimateString(a.prompt) + a.toolsEstimate() + estimateItems(a.items)
}

func (a *Agent) compactionEvent(kind string, kv ...any) {
	a.journal(kind, kv...)
	a.observe(kind, newObj(kv...))
}

// compact replaces the history before the recent messages with a summary, when
// compaction is enabled and the context is past its threshold (or force: the API
// said the context overflowed). It reports whether it did.
func (a *Agent) compact(ctx context.Context, force bool) (bool, error) {
	s := compactionOf(a.cfg)
	if !s.Enabled {
		return false, nil
	}
	before := a.contextTokens()
	limit := s.threshold(a.cfg)
	if !force && (limit == nil || before <= *limit) {
		return false, nil
	}
	prep := prepareCompaction(a.items, s.KeepRecentTokens)
	if prep == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	original, originalCfg := a.items, a.cfg
	lastContext, contextEst := a.mInt("last_context_tokens"), a.contextEst
	originalSHA := a.file.SHA
	reason := "threshold"
	if force {
		reason = "overflow"
	}
	a.observe("compaction_start", newObj("tokens_before", before, "reason", reason))
	summary, failure, err := a.summarize(ctx, prep, originalCfg)
	a.compacting = false
	a.meta.set("last_context_tokens", lastContext)
	a.contextEst = contextEst
	if serr := a.saveMeta(); err == nil && serr != nil {
		err = serr
	}
	if err != nil {
		return false, err
	}
	if failure != "" {
		a.compactionEvent("compaction_failed", "error", failure)
		return false, nil
	}
	replacement := transcript.Items{userItem(a.format, []json.RawMessage{
		textPart(CompactionPrefix + summary + CompactionSuffix)})}
	replacement = append(replacement, prep.kept...)
	if summary == "" || estimateItems(replacement) >= estimateItems(original) {
		a.compactionEvent("compaction_failed", "error", "the summary would not reduce the context")
		return false, nil
	}
	// A concurrent transcript edit wins over the summary of the old version.
	a.reloadIfEdited("before the call")
	if a.file.SHA != originalSHA {
		a.compactionEvent("compaction_failed", "error", "the transcript changed while summarizing; kept the edit")
		return false, nil
	}
	archive := filepath.Join(a.session.LogDir(), "outputs", fmt.Sprintf("compaction-%04d-%s.json", a.turn(), randomHex(4)))
	if _, _, err := transcript.Save(archive, original); err != nil {
		return false, err
	}
	if a.trace != nil {
		a.trace.Edit(a.turn(), "compaction", original, replacement)
	}
	a.items = replacement
	if r, ok := a.prov.(interface{ ResetCachePoints() }); ok {
		r.ResetCachePoints()
	}
	a.meta.del("compaction_usage")
	est := a.contextTokens()
	a.contextEst = &est
	a.editedPending = true
	if err := a.saveBoth(); err != nil {
		return false, err
	}
	a.compactionEvent("compaction", "tokens_before", before, "estimated_tokens_after", est,
		"old_items", int64(len(original)), "new_items", int64(len(replacement)), "archive", archive, "reason", reason)
	return true, nil
}

// summarize makes the summary calls. failure is set when the summary could not be
// made (the original history stays); err only for cancellation and file errors.
func (a *Agent) summarize(ctx context.Context, prep *prepared, cfg *config.Doc) (summary, failure string, err error) {
	sp, err := a.summaryProvider()
	if err != nil {
		return "", err.Error(), nil
	}
	a.compacting = true
	type task struct {
		items    transcript.Items
		previous string
		split    bool
	}
	tasks := []task{{prep.history, prep.previous, false}}
	if len(prep.prefix) > 0 {
		tasks = append(tasks, task{prep.prefix, "", true})
	}
	var parts []string
	for _, t := range tasks {
		if len(t.items) == 0 && t.previous == "" {
			continue
		}
		content := compactionPrompt(a.format, t.items, t.previous, t.split)
		items := transcript.Items{userItem(a.format, []json.RawMessage{textPart(content)})}
		limit := int64(16384)
		if m := cfg.Get("max_output_tokens"); truthyResult(m) {
			limit = m.Int()
		}
		if w := cfg.Get("context_window"); truthyResult(w) {
			limit = min(limit, w.Int()-estimateItems(items)-estimateString(compactionSystem)-1024)
		}
		if limit < 256 {
			return "", "not enough context space to generate a summary", nil
		}
		scfg := cfg.Clone()
		extra := config.NewDoc()
		if re := cfg.Get("request_extra"); re.IsObject() {
			if d, perr := config.ParseDoc([]byte(re.Raw)); perr == nil {
				extra = d
			}
		}
		for _, k := range []string{"tools", "tool_choice", "parallel_tool_calls", "messages", "input", "system",
			"instructions", "max_tokens", "max_completion_tokens", "max_output_tokens", "response_format", "text"} {
			extra.Delete(k)
		}
		_ = scfg.Set("max_output_tokens", limit)
		_ = scfg.Set("mid_turn_steering", "off")
		_ = scfg.Set("parallel_tool_calls", true)
		_ = scfg.SetRaw("request_extra", extra.Bytes())
		resp, cerr := a.callModel(ctx, &summaryCall{prov: sp, items: items, cfg: scfg})
		if cerr != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			var me *provider.ModelError
			if errors.As(cerr, &me) {
				return "", a.FailureText(me), nil
			}
			return "", cerr.Error(), nil
		}
		a.accountResponse(resp, a.chain)
		_, calls, reply := sp.Digest(resp, false)
		if resp.Status != "completed" || len(calls) > 0 || trimSpace(reply) == "" || resp.Refusal != nil {
			return "", "the summary was empty, incomplete, refused, or contained tool calls", nil
		}
		head := ""
		if t.split {
			head = "## Current Task (Early Messages)\n"
		}
		parts = append(parts, head+trimSpace(reply))
	}
	return strings.Join(parts, "\n\n"), "", nil
}
