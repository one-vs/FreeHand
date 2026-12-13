// Package workbench is the person's own side of the app: the files of a
// working folder, Git, the project's scripts, interactive terminals and the
// page's saved UI state. Nothing here sends anything to a model.
//
// The package is an http.Handler for /api/workbench/{action} (GET and POST)
// and /api/workbench/bootstrap.js. Authentication (token, origin) is left to
// the server that mounts it; conversations and projects are reached through
// the Host interface. Actions this package does not implement are passed to
// Options.Fallback.
package workbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Error is a refusal the page shows as is: {"error": Msg, "code": Code} with Status.
type Error struct {
	Msg    string
	Status int
	Code   string
}

func (e *Error) Error() string { return e.Msg }

// Fail returns an *Error with code "workbench".
func Fail(status int, format string, args ...any) *Error {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &Error{Msg: msg, Status: status, Code: "workbench"}
}

// require stops the current action with an *Error. ServeHTTP recovers it;
// any other panic is passed on.
func require(cond bool, msg string, status ...int) {
	if !cond {
		code := http.StatusBadRequest
		if len(status) > 0 {
			code = status[0]
		}
		panic(Fail(code, "%s", msg))
	}
}

// must turns an error into a refusal: an *Error as it is, anything else as a 400.
func must(err error) {
	if err == nil {
		return
	}
	var e *Error
	if errors.As(err, &e) {
		panic(e)
	}
	panic(Fail(http.StatusBadRequest, "%s", err.Error()))
}

// Session is what the workbench needs to know about a conversation.
type Session struct {
	ID         string // the session's name; terminals belong to it
	Dir        string // the session's own folder
	Cwd        string // its working folder
	Project    string // the project folder of the sidebar it belongs to
	HasProject bool   // false for a "No project" workspace
}

// Host gives the workbench the conversations and projects of the server.
// Errors that are *Error are sent with their status; others become 409 "refused".
type Host interface {
	// Session returns the conversation id names.
	Session(id string) (Session, error)
	// Projects lists the project folders of the sidebar.
	Projects() []string
	// IdleFolder stops what runs in folder for idle conversations and
	// refuses when a conversation is working there.
	IdleFolder(folder string) error
	// ListProject adds folder to the sidebar's projects.
	ListProject(folder string)
	// WorktreeParent returns the folder new worktrees go in; "" is the
	// home's worktrees folder. An error refuses the worktree.
	WorktreeParent() (string, error)
}

// Options configure a Workbench.
type Options struct {
	Host Host
	// Shell is the terminal's program and arguments; empty picks the
	// platform's interactive shell.
	Shell []string
	// Fallback serves the actions this package does not implement. Without it
	// they are refused like an unknown action.
	Fallback http.Handler
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Workbench serves the workbench routes. Its zero value is not usable; call New.
type Workbench struct {
	opt   Options
	state *stateDB

	mu        sync.Mutex // serialises mutating actions
	termMu    sync.Mutex
	terminals map[string]*Terminal
	order     []string // terminal ids in start order
}

// New returns a Workbench. Close it to stop its terminals.
func New(opt Options) *Workbench {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Workbench{opt: opt, state: &stateDB{}, terminals: map[string]*Terminal{}}
}

// Close ends every terminal and closes the state database.
func (w *Workbench) Close() error {
	terms := w.listTerminals()
	w.termMu.Lock()
	w.terminals = map[string]*Terminal{}
	w.order = nil
	w.termMu.Unlock()
	for _, t := range terms {
		t.Close()
	}
	return w.state.close()
}

// Handles reports whether the workbench itself serves action for method.
func Handles(method, action string) bool {
	if method == http.MethodGet {
		return getActions[action]
	}
	return postActions[action]
}

var getActions = map[string]bool{
	"state": true, "files": true, "csv": true, "git": true, "git-diff": true, "git-commit": true,
	"git-summary": true, "scripts": true, "terminals": true,
}

var postActions = map[string]bool{
	"state": true, "scripts": true, "terminal": true, "git": true, "editor": true, "open-folder": true,
}

// ServeHTTP answers /api/workbench/{action} and /api/workbench/bootstrap.js.
func (w *Workbench) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	parts := strings.FieldsFunc(r.URL.Path, func(c rune) bool { return c == '/' })
	if len(parts) != 3 || parts[0] != "api" || parts[1] != "workbench" {
		w.fallback(rw, r)
		return
	}
	action := parts[2]
	if r.Method == http.MethodGet && action == "bootstrap.js" {
		w.bootstrap(rw)
		return
	}
	if (r.Method != http.MethodGet && r.Method != http.MethodPost) || !Handles(r.Method, action) {
		w.fallback(rw, r)
		return
	}
	var data map[string]any
	if r.Method == http.MethodGet {
		data = map[string]any{}
		for k, v := range r.URL.Query() {
			if len(v) > 0 {
				data[k] = v[0]
			}
		}
	} else {
		body, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
		if err != nil || json.Unmarshal(body, &data) != nil || data == nil {
			writeJSON(rw, http.StatusBadRequest, map[string]any{"error": "Send a JSON object.", "code": "workbench"})
			return
		}
	}
	out, err := w.Do(r.Method, action, data)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			writeJSON(rw, e.Status, map[string]any{"error": e.Msg, "code": e.Code})
			return
		}
		writeJSON(rw, http.StatusConflict, map[string]any{"error": err.Error(), "code": "refused", "detail": ""})
		return
	}
	writeJSON(rw, http.StatusOK, out)
}

// Do runs one action and returns its JSON value.
func (w *Workbench) Do(method, action string, data map[string]any) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			e, ok := p.(*Error)
			if !ok {
				panic(p)
			}
			out, err = nil, e
		}
	}()
	if method == http.MethodGet {
		return w.get(action, data), nil
	}
	if action != "state" {
		w.mu.Lock()
		defer w.mu.Unlock()
	}
	return w.post(action, data), nil
}

func (w *Workbench) fallback(rw http.ResponseWriter, r *http.Request) {
	if w.opt.Fallback != nil {
		w.opt.Fallback.ServeHTTP(rw, r)
		return
	}
	writeJSON(rw, http.StatusNotFound, map[string]any{"error": "Not found.", "code": "workbench"})
}

func (w *Workbench) bootstrap(rw http.ResponseWriter) {
	values, err := w.state.read()
	if err != nil {
		writeJSON(rw, http.StatusInternalServerError, map[string]any{"error": err.Error(), "code": "workbench"})
		return
	}
	raw := asciiJSON(values)
	rw.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_, _ = rw.Write([]byte("window.freehandSavedState=" + raw + ";"))
}

func writeJSON(rw http.ResponseWriter, status int, v any) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		status = http.StatusInternalServerError
		b.Reset()
		b.WriteString(`{"error": "Could not encode the reply.", "code": "workbench"}`)
	}
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.WriteHeader(status)
	_, _ = io.WriteString(rw, strings.TrimRight(b.String(), "\n"))
}

// context is the conversation of data["session"] and its working folder.
func (w *Workbench) context(data map[string]any) (Session, string) {
	sid := str(data, "session")
	require(sid != "", "Open or create a conversation first.", http.StatusConflict)
	require(w.opt.Host != nil, "Open or create a conversation first.", http.StatusConflict)
	s, err := w.opt.Host.Session(sid)
	hostErr(err)
	cwd := resolve(s.Cwd)
	st, err := os.Stat(cwd)
	require(err == nil && st.IsDir(),
		"The working folder is missing. Restore it or start a conversation in another folder.", http.StatusConflict)
	return s, cwd
}

// place is a conversation's folder and project or, before there is one, a project of the sidebar.
func (w *Workbench) place(data map[string]any) (cwd, project string) {
	if truthy(data["session"]) {
		s, cwd := w.context(data)
		if s.HasProject {
			return cwd, s.Project
		}
		return cwd, ""
	}
	raw := str(data, "folder")
	require(raw != "", "Choose a project first.", http.StatusConflict)
	folder := resolve(expandHome(raw))
	listed := false
	if w.opt.Host != nil {
		for _, p := range w.opt.Host.Projects() {
			if samePath(resolve(p), folder) {
				listed = true
				break
			}
		}
	}
	st, err := os.Stat(folder)
	require(listed && err == nil && st.IsDir(), "That folder is not a project of the sidebar.", http.StatusNotFound)
	return folder, folder
}

// idleFolder refuses while something works in folder: a terminal (when
// terminals is set) or a conversation.
func (w *Workbench) idleFolder(folder string, terminals bool) {
	if terminals {
		for _, t := range w.listTerminals() {
			require(!(samePath(resolve(t.cwd), resolve(folder)) && t.Running()),
				"Close terminals in this working folder before moving or removing it.", http.StatusConflict)
		}
	}
	if w.opt.Host != nil {
		hostErr(w.opt.Host.IdleFolder(folder))
	}
}

func hostErr(err error) {
	if err == nil {
		return
	}
	var e *Error
	if errors.As(err, &e) {
		panic(e)
	}
	panic(&Error{Msg: err.Error(), Status: http.StatusConflict, Code: "refused"})
}

func (w *Workbench) get(action string, data map[string]any) any {
	switch action {
	case "state":
		v, err := w.state.read()
		must(err)
		return v
	case "git-summary":
		cwd, _ := w.place(data)
		return gitSummary(cwd, str(data, "pr") != "0")
	case "scripts":
		_, project := w.place(data)
		var p any
		if project != "" {
			p = project
		}
		return map[string]any{"items": scripts(project), "project": p}
	}
	s, cwd := w.context(data)
	switch action {
	case "files":
		return listFiles(s, cwd, data)
	case "git":
		requireGit(s)
		return gitStatus(cwd)
	case "git-commit":
		requireGit(s)
		return gitCommit(cwd, data)
	case "git-diff":
		requireGit(s)
		return gitDiff(cwd, data)
	case "terminals":
		after := intOf(data["after"], 0)
		id := str(data, "id")
		items := []any{}
		for _, t := range w.listTerminals() {
			if t.owner == s.ID && (id == "" || id == t.id) {
				items = append(items, t.Read(after))
			}
		}
		return map[string]any{"items": items}
	case "csv":
		return csvPreview(cwd, data)
	}
	panic(Fail(http.StatusNotFound, "Not found."))
}

func (w *Workbench) post(action string, data map[string]any) any {
	switch action {
	case "state":
		client, ok := data["client"].(string)
		if _, present := data["client"]; !present {
			client, ok = "", true
		}
		require(ok && len([]rune(client)) <= 80, "Invalid draft revision.")
		seq, ok := intValue(data["seq"], true)
		require(ok && seq >= 0, "Invalid draft revision.")
		must(w.state.patch(data["changes"], client, seq))
		return map[string]any{"ok": true}
	case "scripts":
		_, project := w.place(data)
		require(project != "", "Project scripts belong to a project; this conversation has none.", http.StatusConflict)
		return map[string]any{"items": saveScripts(project, data["items"])}
	}
	s, cwd := w.context(data)
	switch action {
	case "terminal":
		return w.terminal(s, cwd, data)
	case "open-folder":
		openFolder(cwd)
		return map[string]any{"ok": true}
	case "editor":
		editor := str(data, "editor")
		if editor == "" {
			editor = "code"
		}
		require(editor == "code" || editor == "cursor" || editor == "windsurf" || editor == "zed",
			"Choose a supported editor.")
		target := inside(cwd, orDot(str(data, "path")), true)
		line := intOf(data["line"], 1)
		args := []string{editor, target}
		if st, err := os.Stat(target); err == nil && !st.IsDir() && editor != "zed" {
			args = []string{editor, "--goto", fmt.Sprintf("%s:%d", target, max(1, line))}
		}
		runCmd(cwd, args, 20*time.Second)
		return map[string]any{"ok": true}
	case "git":
		requireGit(s)
		return w.gitAction(cwd, data)
	}
	panic(Fail(http.StatusNotFound, "Not found."))
}

func orDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}
