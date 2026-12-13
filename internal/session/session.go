// Package session keeps sessions on disk: a session is a runtime directory under
// $FREEHAND_HOME/sessions/<id>/ (prompt.md, config.json, transcript.json, log/,
// .state/) plus session.json (cwd, created, mode, title) and messages.json (the
// messages that started a turn, with the checkpoint of the files before it).
// It also builds the context a session's first message carries: the environment,
// the person's and the project's AGENTS.md, the skills and the MCP servers.
package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/assets"
	"github.com/one-vs/freehand-go/internal/calltrace"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// DefaultModel is the model of a new OpenAI Responses session.
const DefaultModel = "gpt-6.1-sol"

// DefaultModels is the model a new session of each provider gets; "" means none
// (null in config.json).
var DefaultModels = map[string]string{
	config.ProviderResponses: DefaultModel,
	config.ProviderAnthropic: "claude-opus-5-5",
	config.ProviderChat:      "",
	config.ProviderCopilot:   "auto",
}

// TrashedAt is the file a trashed session gets, whose time says when.
const TrashedAt = home.TrashedAtFile

// DisplayNote is appended to the system prompt of web and desktop sessions, the
// interfaces that render Markdown images.
const DisplayNote = "\n## Displaying images\n\n" +
	"In the web and desktop interfaces, show a local image in your reply with " +
	"`![description](path/to/image.png)`.\n" +
	"Paths can be absolute or relative to the working directory. Images must be in the working directory, " +
	"session directory,\n" +
	"or system temporary directory. Adding an image to your transcript lets you inspect it; it does not " +
	"display it in your\nreply.\n"

// InteractiveNote is appended to the system prompt of interactive sessions.
const InteractiveNote = "\nThis is an interactive session with a person. A reply without a tool call ends your turn and is " +
	"shown to them; their next message continues the session.\n"

// UserSettings are the settings a new session's config takes from config.json.
var UserSettings = []string{"model", "reasoning_effort", "api_base", "auth", "api_key_env", "bash_timeout_s",
	"request_extra", "shell_environment_policy", "retry_budget_s", "request_max_retries", "stream_max_retries",
	"unbounded_connection_retries", "stream_idle_timeout_ms", "compaction", "progress_updates", "next_question",
	"context_window", "max_output_tokens", "model_options", "service_tier"}

// DefaultEffort is the runtime's default reasoning effort.
const DefaultEffort = "high"

// Dir is the directory holding every session.
func Dir() string { return home.SessionsPath() }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// truthy reports whether a value counts as set: not missing, null, false, 0, "", {} or [].
func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.Null:
		return false
	case gjson.False:
		return false
	case gjson.Number:
		return r.Float() != 0
	case gjson.String:
		return r.Str != ""
	case gjson.JSON:
		if r.IsArray() {
			return len(r.Array()) > 0
		}
		return len(r.Map()) > 0
	}
	return r.Exists()
}

// str is a config value as text: "" for unset, null or false values.
func str(r gjson.Result) string {
	if !truthy(r) {
		return ""
	}
	if r.Type == gjson.String {
		return r.Str
	}
	return r.Raw
}

func orDefault(r gjson.Result, def string) string {
	if s := str(r); s != "" {
		return s
	}
	return def
}

// GatewayRoute is the provider settings of model through a gateway: Claude models
// take the Messages API, Gemini models Chat Completions, the rest the Responses API.
func GatewayRoute(model string, gw gjson.Result) *config.Doc {
	base := strings.TrimRight(gw.Get("api_base").String(), "/")
	out := config.NewDoc()
	route := func() {
		_ = out.SetRaw("api_key_env", rawOrNull(gw.Get("api_key_env")))
		_ = out.Set("auth", "api_key")
		_ = out.SetRaw("accounts", rawOrNull(gw.Get("accounts")))
	}
	switch {
	case strings.Contains(model, "claude-"):
		_ = out.Set("provider", config.ProviderAnthropic)
		route()
		ab := gw.Get("anthropic_api_base")
		if truthy(ab) {
			_ = out.SetRaw("api_base", []byte(ab.Raw))
		} else if strings.HasSuffix(base, "/v1") {
			_ = out.Set("api_base", base[:len(base)-3])
		} else {
			_ = out.Set("api_base", base)
		}
	case strings.Contains(model, "gemini-"):
		_ = out.Set("provider", config.ProviderChat)
		_ = out.Set("api_base", base)
		route()
	default:
		_ = out.Set("provider", config.ProviderResponses)
		_ = out.Set("api_base", base)
		route()
	}
	return out
}

func rawOrNull(r gjson.Result) []byte {
	if !r.Exists() {
		return []byte("null")
	}
	return []byte(r.Raw)
}

func gateway(settings *config.Doc) (gjson.Result, bool) {
	gw := settings.Get("gateway")
	if gw.IsObject() && truthy(gw.Get("api_base")) {
		return gw, true
	}
	return gjson.Result{}, false
}

// NewConfig is the config.json a session started in cwd now would get: the
// defaults of its provider, the settings, the gateway's route and the overrides
// (model, reasoning_effort, provider, api_base, api_key_env), in that order.
func NewConfig(cwd string, interactive bool, overrides *config.Doc) (*config.Doc, error) {
	if overrides == nil {
		overrides = config.NewDoc()
	}
	settings := config.LoadSettings()
	gw, hasGW := gateway(settings)
	if truthy(overrides.Get("provider")) {
		hasGW = false
	}
	var route *config.Doc
	if hasGW {
		model := orDefault(overrides.Get("model"), orDefault(settings.Get("model"), DefaultModel))
		route = config.NewDoc()
		_ = route.Set("model", model)
		if err := route.Update(GatewayRoute(model, gw)); err != nil {
			return nil, err
		}
	}
	name := config.ProviderResponses
	switch {
	case route != nil && truthy(route.Get("provider")):
		name = route.String("provider")
	case truthy(overrides.Get("provider")):
		name = str(overrides.Get("provider"))
	case truthy(settings.Get("provider")):
		name = str(settings.Get("provider"))
	}
	prov := config.DefaultsOf(name)
	c := config.NewDoc()
	_ = c.Set("provider", name)
	if m := DefaultModels[name]; m != "" {
		_ = c.Set("model", m)
	} else {
		_ = c.Set("model", nil)
	}
	_ = c.Set("reasoning_effort", DefaultEffort)
	_ = c.Set("workdir", cwd)
	_ = c.Set("auth", "auto")
	_ = c.Set("api_key_env", prov.APIKeyEnv)
	_ = c.Set("retry_budget_s", nil)
	if prov.APIBase != "" {
		_ = c.Set("api_base", prov.APIBase)
	}
	same := route != nil || orDefault(settings.Get("provider"), config.ProviderResponses) == name
	var err error
	gjson.ParseBytes(settings.Bytes()).ForEach(func(k, v gjson.Result) bool {
		key := k.String()
		if contains(UserSettings, key) && (same || !contains(config.ProviderSettings, key)) {
			err = c.SetRaw(key, []byte(v.Raw))
		}
		return err == nil
	})
	if err != nil {
		return nil, err
	}
	if route != nil {
		if err := c.Update(route); err != nil {
			return nil, err
		}
	}
	if interactive {
		_ = c.Set("max_turns", nil)
		_ = c.Set("reasoning_summary", "auto")
		_ = c.SetDefault("progress_updates", true)
	}
	if hasGW {
		_ = c.SetRaw("gateway", []byte(gw.Raw))
	} else {
		_ = c.Set("gateway", nil)
	}
	_ = c.Set("connection_id", orDefault(settings.Get("active_connection"), "current"))
	defaults := config.NewDoc()
	for _, k := range []string{"reasoning_effort", "context_window", "max_output_tokens", "request_extra", "service_tier"} {
		if v := overrides.Get(k); v.Exists() {
			_ = defaults.SetRaw(k, []byte(v.Raw))
		} else {
			_ = defaults.SetRaw(k, rawOrNull(c.Get(k)))
		}
	}
	_ = c.SetRaw("model_defaults", defaults.Bytes())
	model := orDefault(overrides.Get("model"), str(c.Get("model")))
	if err := c.Update(ModelChanges(c, model)); err != nil {
		return nil, err
	}
	if err := c.Update(overrides); err != nil {
		return nil, err
	}
	if !c.Has("context_window") {
		if truthy(c.Get("model")) {
			setWindow(c, "context_window", ContextWindow(str(c.Get("model")), nil))
		} else {
			_ = c.Set("context_window", nil)
		}
	}
	_ = c.Set("reasoning_effort", fitEffort(c.Get("reasoning_effort"), ModelEfforts(c, "")))
	return c, nil
}

func setWindow(d *config.Doc, key string, n int64) {
	if n == 0 {
		_ = d.Set(key, nil)
	} else {
		_ = d.Set(key, n)
	}
}

func fitEffort(effort gjson.Result, offered []string) any {
	var e any
	switch effort.Type {
	case gjson.String:
		e = effort.Str
	case gjson.Null:
		e = nil
	default:
		if effort.Exists() {
			e = json.RawMessage(effort.Raw)
		}
	}
	return fitAny(e, offered)
}

// ---- create, read, list -------------------------------------------------------------------------------------- //

// CreateOptions say how a new session starts.
type CreateOptions struct {
	Interactive bool
	// Overrides are the command line's model, reasoning_effort, provider,
	// api_base and api_key_env.
	Overrides *config.Doc
	// NoProject: the folder is not a project (its instructions stay out).
	NoProject bool
	// Worktree, when set, is a worktree of the project Project, on Branch from Base.
	Worktree *Worktree
	// Web adds the note on displaying images to the prompt.
	Web bool
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// Worktree is a project worktree a session works in.
type Worktree struct{ Project, Branch, Base string }

// NewID is a session ID: the local time and six random hex digits.
func NewID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// Create makes a new session for cwd ("" = a workspace of its own under the home
// directory, outside any project) and returns its directory.
func Create(cwd string, opt CreateOptions) (string, error) {
	now := time.Now
	if opt.Now != nil {
		now = opt.Now
	}
	t := now()
	sid := NewID(t)
	d := filepath.Join(Dir(), sid)
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		return "", err
	}
	if err := os.Mkdir(d, 0o755); err != nil {
		return "", err
	}
	project := !opt.NoProject
	if cwd == "" {
		project = false
		cwd = filepath.Join(home.WorkspacesPath(), sid)
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			return "", err
		}
	}
	prompt := assets.Prompt
	if opt.Web {
		prompt += DisplayNote
	}
	if opt.Interactive {
		prompt += InteractiveNote
	}
	if err := os.WriteFile(filepath.Join(d, "prompt.md"), []byte(prompt), 0o644); err != nil {
		return "", err
	}
	cfg, err := NewConfig(cwd, opt.Interactive, opt.Overrides)
	if err != nil {
		return "", err
	}
	trustedIn := cwd
	if opt.Worktree != nil {
		trustedIn = opt.Worktree.Project
	}
	if project {
		tr, ok := Trust(trustedIn)
		_ = cfg.SetDefault("project_instructions", ok && tr)
	} else {
		_ = cfg.SetDefault("project_instructions", false)
		_ = cfg.Set("workdir", cwd)
		_ = cfg.Set("project_instructions", false)
	}
	if err := config.WriteSessionConfig(filepath.Join(d, "config.json"), cfg); err != nil {
		return "", err
	}
	info := config.NewDoc()
	_ = info.Set("id", sid)
	_ = info.Set("cwd", cwd)
	if project {
		_ = info.Set("project", cwd)
	} else {
		_ = info.Set("project", nil)
	}
	_ = info.Set("created", t.Format("2006-01-02T15:04:05-0700"))
	_ = info.Set("interactive", opt.Interactive)
	if opt.Worktree != nil && project {
		_ = info.Set("project", opt.Worktree.Project)
		wt := config.NewDoc()
		_ = wt.Set("branch", opt.Worktree.Branch)
		_ = wt.Set("base", opt.Worktree.Base)
		_ = info.SetRaw("worktree", wt.Bytes())
	}
	if err := writeASCII(filepath.Join(d, "session.json"), info.Bytes()); err != nil {
		return "", err
	}
	return d, nil
}

// writeASCII writes a JSON document laid out with non-ASCII characters escaped.
func writeASCII(path string, raw []byte) error {
	out, err := home.FormatJSON(raw, true)
	if err != nil {
		return err
	}
	return home.WriteFile(path, out, home.ModeFile)
}

// WriteJSON writes a JSON document atomically with non-ASCII characters kept.
func WriteJSON(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_, err := home.WriteJSON(path, raw, home.ModeFile)
	return err
}

// Info is what is known of a session from session.json and its state.
type Info struct {
	ID          string
	Cwd         string
	Project     string // "" when the session is not in a project
	Created     string
	Interactive bool
	Title       string // the title, or the person's first words
	Named       bool   // the title was given, not taken from the first words
	Turns       int64
	Updated     time.Time
	Asked       time.Time // when the person last sent a message (else Updated)
	HasMessages bool
	Path        string
	Meta        gjson.Result
	Raw         gjson.Result // session.json
}

// ReadInfo reads a session's description; ok is false when it has no usable session.json.
func ReadInfo(d string) (Info, bool) {
	raw, err := home.ReadFile(filepath.Join(d, "session.json"))
	if err != nil || !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return Info{}, false
	}
	r := gjson.ParseBytes(raw)
	in := Info{Raw: r, Path: d, ID: r.Get("id").String(), Cwd: r.Get("cwd").String(),
		Created: r.Get("created").String(), Interactive: r.Get("interactive").Bool()}
	if in.ID == "" {
		in.ID = filepath.Base(d)
	}
	if p := r.Get("project"); p.Exists() {
		in.Project = p.String()
	} else {
		in.Project = in.Cwd
	}
	metaPath := home.Session(d).Meta()
	mraw, err := home.ReadFile(metaPath)
	meta := gjson.Result{}
	if err == nil && gjson.ValidBytes(mraw) && gjson.ParseBytes(mraw).IsObject() {
		meta = gjson.ParseBytes(mraw)
	}
	in.Meta = meta
	in.Turns = meta.Get("turn").Int()
	if meta.Exists() && len(meta.Map()) > 0 {
		if st, err := os.Stat(metaPath); err == nil {
			in.Updated = st.ModTime()
		}
	} else if st, err := os.Stat(filepath.Join(d, "session.json")); err == nil {
		in.Updated = st.ModTime()
	}
	if mr, err := home.ReadFile(filepath.Join(d, "messages.json")); err == nil {
		recs := gjson.ParseBytes(mr)
		if recs.IsArray() && len(recs.Array()) > 0 {
			arr := recs.Array()
			in.HasMessages = true
			if t := arr[len(arr)-1].Get("time"); t.Type == gjson.Number {
				in.Asked = fromUnix(t.Float())
			}
		}
	}
	if in.Asked.IsZero() {
		in.Asked = in.Updated
	}
	if t := r.Get("title").String(); t != "" {
		in.Title, in.Named = t, true
	} else {
		in.Title = FirstUserText(d)
	}
	return in, true
}

func fromUnix(f float64) time.Time {
	sec := int64(f)
	return time.Unix(sec, int64((f-float64(sec))*1e9))
}

// TranscriptItems reads transcript.json whether wrapped in {"items": [...]} or a bare list.
func TranscriptItems(d string) []gjson.Result {
	raw, err := home.ReadFile(filepath.Join(d, "transcript.json"))
	if err != nil {
		return nil
	}
	r := gjson.ParseBytes(raw)
	if r.IsObject() {
		r = r.Get("items")
	}
	if !r.IsArray() {
		return nil
	}
	var out []gjson.Result
	for _, it := range r.Array() {
		if it.IsObject() {
			out = append(out, it)
		}
	}
	return out
}

// ItemText is the text of a message item: its string content or its text parts joined.
func ItemText(it gjson.Result) string {
	c := it.Get("content")
	if c.Type == gjson.String {
		return c.Str
	}
	var b strings.Builder
	if c.IsArray() {
		for _, p := range c.Array() {
			if t := p.Get("text"); t.Type == gjson.String {
				b.WriteString(t.Str)
			}
		}
	}
	return b.String()
}

// FirstUserText is the person's first words in the session, without the context
// block that precedes them.
func FirstUserText(d string) string {
	for _, it := range TranscriptItems(d) {
		if it.Get("role").String() != "user" {
			continue
		}
		text := UserText(ItemText(it))
		if text == "" {
			return ""
		}
		line, _, _ := strings.Cut(text, "\n")
		return ClipTitle(strings.TrimRight(line, "\r"), 80)
	}
	return ""
}

// ClipTitle ends a line too long to be a title at a word, with an ellipsis.
func ClipTitle(line string, limit int) string {
	r := []rune(line)
	if len(r) <= limit {
		return line
	}
	cut := r[:limit-1]
	space := -1
	for i := len(cut) - 1; i >= 0; i-- {
		if cut[i] == ' ' {
			space = i
			break
		}
	}
	if space > limit/2 {
		cut = cut[:space]
	}
	return strings.TrimRight(string(cut), " ,;:-") + "…"
}

func listDirs(root string) []string {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out
}

func byAsked(list []Info) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].Asked.After(list[j].Asked) })
}

// All is every session the person sent a message in or that made a model call,
// the one written to last first.
func All() []Info {
	var out []Info
	for _, d := range listDirs(Dir()) {
		if in, ok := ReadInfo(d); ok && (in.Turns != 0 || in.HasMessages) {
			out = append(out, in)
		}
	}
	byAsked(out)
	return out
}

// ForCwd is the sessions started in cwd (the interactive ones unless
// interactiveOnly is false), most recently used first.
func ForCwd(cwd string, interactiveOnly bool) []Info {
	var out []Info
	for _, d := range listDirs(Dir()) {
		in, ok := ReadInfo(d)
		if ok && in.Cwd == cwd && (in.Turns != 0 || in.HasMessages) && (in.Interactive || !interactiveOnly) {
			out = append(out, in)
		}
	}
	byAsked(out)
	return out
}

// Matches is the sessions whose ID starts with prefix, sorted.
func Matches(prefix string) []string {
	var out []string
	for _, d := range listDirs(Dir()) {
		if strings.HasPrefix(filepath.Base(d), prefix) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// Find is the one session whose ID starts with prefix; "" when none or several match.
func Find(prefix string) string {
	m := Matches(prefix)
	if len(m) == 1 {
		return m[0]
	}
	return ""
}

// SetTitle names a session.
func SetTitle(d, title string) error {
	return EditInfo(d, false, func(doc *config.Doc) error { return doc.Set("title", title) })
}

// infoMu keeps the edits of session.json in this process one at a time: each
// reads the file, changes keys and writes it whole.
var infoMu sync.Mutex

// EditInfo reads d's session.json, lets change edit it and writes it back
// (non-ASCII characters escaped when ascii), while no other edit of d's
// session.json runs, in this process or another.
func EditInfo(d string, ascii bool, change func(doc *config.Doc) error) error {
	infoMu.Lock()
	defer infoMu.Unlock()
	l, err := lockInfo(d)
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	path := filepath.Join(d, "session.json")
	raw, err := home.ReadFile(path)
	if err != nil {
		return err
	}
	doc, err := config.ParseDoc(raw)
	if err != nil {
		return err
	}
	if err := change(doc); err != nil {
		return err
	}
	if ascii {
		return writeASCII(path, doc.Bytes())
	}
	return WriteJSON(path, doc.Bytes())
}

// lockInfo takes the lock that keeps the edits of d's session.json one at a
// time across processes (the command line and the web server). It never
// makes the folder of a session that is gone: .state is made only inside d.
func lockInfo(d string) (*home.FileLock, error) {
	state := home.Session(d).StateDir()
	l, err := home.LockExisting(filepath.Join(state, "info.lock"))
	if errors.Is(err, fs.ErrNotExist) {
		if err = os.Mkdir(state, home.ModeDir); err == nil || errors.Is(err, fs.ErrExist) {
			l, err = home.LockExisting(filepath.Join(state, "info.lock"))
		}
	}
	return l, err
}

// ---- fork, trash ---------------------------------------------------------------------------------------------- //

// Fork makes a new session in d's folder holding its conversation: the
// transcript (or items, the part of it kept), the journal (with a rewind of every
// message from number rewindUsers on, when >= 0), the message records (or
// messages when non-nil), images and file snapshots; titled "… (branch)". d is
// left as it is.
func Fork(d string, items transcript.Items, messages json.RawMessage, rewindUsers int) (_ string, err error) {
	// meta.json and messages.json are read before anything is made: one that is
	// there but cannot be read fails the fork (an empty stand-in would lose the
	// counters or the conversation); one that is missing or not JSON is empty
	metaRaw, err := home.ReadFile(home.Session(d).Meta())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if messages == nil {
		messages, err = home.ReadFile(filepath.Join(d, "messages.json"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if !json.Valid(messages) {
			messages = json.RawMessage("[]")
		}
	}
	src, _ := ReadInfo(d)
	if items == nil {
		for _, it := range TranscriptItems(d) {
			items = append(items, json.RawMessage(it.Raw))
		}
	}
	cwd := src.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	interactive := true
	if v := src.Raw.Get("interactive"); v.Exists() {
		interactive = v.Bool()
	}
	project := src.Raw.Get("project")
	noProject := project.Exists() && project.Type == gjson.Null
	nd, err := Create(cwd, CreateOptions{Interactive: interactive, NoProject: noProject})
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = Remove(nd) // a fork left half made is no session
		}
	}()
	for _, name := range []string{"config.json", "prompt.md", "snapshots.json"} {
		if err := copyFile(filepath.Join(d, name), filepath.Join(nd, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	for _, name := range []string{"images", "snapshots.git"} {
		if st, err := os.Stat(filepath.Join(d, name)); err == nil && st.IsDir() {
			if err := copyTree(filepath.Join(d, name), filepath.Join(nd, name)); err != nil {
				return "", err
			}
		}
	}
	_ = os.MkdirAll(filepath.Join(nd, "log"), 0o755)
	if err := copyFile(filepath.Join(d, "log", "journal.jsonl"), filepath.Join(nd, "log", "journal.jsonl")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	meta := gjson.ParseBytes(metaRaw)
	if !meta.IsObject() {
		metaRaw = []byte("{}")
		meta = gjson.ParseBytes(metaRaw)
	}
	if rewindUsers >= 0 {
		line := fmt.Sprintf(`{"ts": %s, "turn": %d, "kind": "rewind", "users": %d}`+"\n",
			strconv.FormatFloat(float64(time.Now().UnixMilli())/1000, 'f', -1, 64), meta.Get("turn").Int(), rewindUsers)
		f, err := os.OpenFile(filepath.Join(nd, "log", "journal.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString(line)
			_ = f.Close()
		}
	}
	if err := WriteJSON(filepath.Join(nd, "messages.json"), messages); err != nil {
		return "", err
	}
	mdoc, err := config.ParseDoc(metaRaw)
	if err != nil {
		mdoc = config.NewDoc()
	}
	_ = mdoc.Set("status", "idle")
	_ = mdoc.Set("finish_summary", nil)
	if err := WriteJSON(home.Session(nd).Meta(), mdoc.Bytes()); err != nil {
		return "", err
	}
	a, err := agent.New(nd)
	if err != nil {
		return "", err
	}
	if _, err := a.Start(); err != nil {
		return "", err
	}
	a.SetItems(items)
	if err := a.SaveTranscript(); err != nil {
		return "", err
	}
	if err := a.SaveMeta(); err != nil {
		return "", err
	}
	title := src.Title
	if !src.Named {
		title = ""
	}
	if title == "" {
		title = "Untitled"
	}
	if !strings.HasSuffix(title, "(branch)") {
		title += " (branch)"
	}
	if err := SetTitle(nd, title); err != nil {
		return "", err
	}
	return nd, nil
}

func copyFile(from, to string) error {
	data, err := home.ReadFile(from)
	if err != nil {
		return err
	}
	st, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := os.WriteFile(to, data, st.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(to, st.ModTime(), st.ModTime())
}

func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		target := filepath.Join(to, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if e.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		return copyFile(p, target)
	})
}

// ErrBusy: a turn runs in the session in another process.
var ErrBusy = errors.New("the model is working in that session in another Freehand; stop it there first")

// Trash moves a session to trash/ under the home directory (not deleted: moving
// it back undoes it). Refused while a turn runs in it elsewhere.
func Trash(d string) (string, error) {
	s := home.Session(d)
	if err := os.MkdirAll(s.StateDir(), 0o755); err != nil {
		return "", err
	}
	l, err := home.TryLock(s.Lock())
	if errors.Is(err, home.ErrLocked) {
		return "", ErrBusy
	}
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		// A directory holding an open file cannot be renamed on Windows.
		_ = l.Unlock()
	} else {
		defer func() { _ = l.Unlock() }()
	}
	target := filepath.Join(home.TrashPath(), filepath.Base(d))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if _, err := os.Stat(target); err == nil {
		target = fmt.Sprintf("%s-%d", target, time.Now().Unix())
	}
	if err := os.WriteFile(filepath.Join(d, TrashedAt), nil, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(d, target); err != nil {
		return "", err
	}
	return target, nil
}

// Remove deletes a session and its call trace for good.
func Remove(d string) error {
	if err := os.RemoveAll(d); err != nil {
		return err
	}
	return os.RemoveAll(calltrace.Dir(d))
}

// ---- messages ------------------------------------------------------------------------------------------------- //

// Message is one record of messages.json: where the transcript stood before the
// message, the checkpoint of the files, the text and the time.
type Message struct {
	Items  int     `json:"items"`
	Commit *string `json:"commit"`
	Text   string  `json:"text"`
	Time   float64 `json:"time"`
}

// Messages reads messages.json.
func Messages(d string) []Message {
	raw, err := home.ReadFile(filepath.Join(d, "messages.json"))
	if err != nil {
		return nil
	}
	var out []Message
	_ = json.Unmarshal(raw, &out)
	return out
}

// SaveMessages writes messages.json.
func SaveMessages(d string, recs []Message) error {
	var b strings.Builder
	b.WriteString("[")
	for i, m := range recs {
		if i > 0 {
			b.WriteString(",")
		}
		commit := "null"
		if m.Commit != nil {
			c, _ := json.Marshal(*m.Commit)
			commit = string(c)
		}
		text, _ := json.Marshal(m.Text)
		fmt.Fprintf(&b, `{"items":%d,"commit":%s,"text":%s,"time":%s}`, m.Items, commit, text, PyFloat(m.Time))
	}
	b.WriteString("]")
	return WriteJSON(filepath.Join(d, "messages.json"), []byte(b.String()))
}

// PyFloat formats a float in the shortest form that reads back exactly, with ".0" for whole numbers.
func PyFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}

// Now is the current time as Unix seconds.
func Now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// clip returns at most n characters of s.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// Clip returns at most n characters of s.
func Clip(s string, n int) string { return clip(s, n) }
