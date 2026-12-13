package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/workbench"
	"github.com/tidwall/gjson"
)

// benchHost is the workbench's view of the server: its sessions and the
// sidebar's projects.
type benchHost struct{ s *Server }

func (h benchHost) Session(id string) (workbench.Session, error) {
	c, err := h.s.Session(id)
	if err != nil {
		var api *APIError
		if errors.As(err, &api) {
			return workbench.Session{}, &workbench.Error{Msg: api.Msg, Status: api.Status, Code: "error"}
		}
		return workbench.Session{}, err
	}
	info, _ := session.ReadInfo(c.Dir)
	return workbench.Session{ID: filepath.Base(c.Dir), Dir: c.Dir, Cwd: workdir(c), Project: info.Project,
		HasProject: info.Project != ""}, nil
}

func (h benchHost) Projects() []string {
	var out []string
	for _, p := range h.s.projects(h.s.Cwd, false, 1<<30, nil, nil) {
		out = append(out, p["path"].(string))
	}
	return out
}

func (h benchHost) IdleFolder(folder string) error { return h.s.idleFolder(folder) }

func (h benchHost) ListProject(folder string) { _, _ = h.s.listProject(folder, true) }

// WorktreeParent is the folder the worktrees of web sessions go in
// (worktreeHome): under wsl.worktree_root in executor wsl mode, otherwise the
// home's worktrees folder. Its refusals keep their status and text.
func (h benchHost) WorktreeParent() (string, error) {
	under, _, err := worktreeHome()
	if err != nil {
		var api *APIError
		if errors.As(err, &api) {
			return "", &workbench.Error{Msg: api.Msg, Status: api.Status, Code: "error"}
		}
		return "", err
	}
	if under == "" {
		return home.WorktreesPath(), nil
	}
	return under, nil
}

// workdir is the folder a session works in: its configured workdir, or its cwd.
func workdir(c *control.Session) string {
	raw, err := home.ReadFile(home.Session(c.Dir).Config())
	if err == nil {
		if w := gjson.GetBytes(raw, "workdir").String(); w != "" {
			return resolveDir(expandUser(w))
		}
	}
	return resolveDir(c.Cwd)
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) && os.PathSeparator == '\\'
}

// idleFolder refuses while a conversation works in folder, here or in another process.
func (s *Server) idleFolder(folder string) error {
	folder = resolveDir(folder)
	s.mu.Lock()
	open := make([]*control.Session, 0, len(s.sessions))
	for _, c := range s.sessions {
		open = append(open, c)
	}
	s.mu.Unlock()
	for _, c := range open {
		if samePath(workdir(c), folder) && c.Busy() {
			return &control.Error{Msg: "This waits until the model is done."}
		}
	}
	for _, r := range records(false) {
		if r.Cwd != "" && samePath(resolveDir(r.Cwd), folder) && lockedElsewhere(r.Path) {
			return &workbench.Error{Msg: "A session is working in this folder.", Status: http.StatusConflict,
				Code: "workbench"}
		}
	}
	return nil
}

// lockedElsewhere reports whether another holder has session dir's lock.
func lockedElsewhere(dir string) bool {
	p := home.Session(dir).Lock()
	if _, err := os.Stat(p); err != nil {
		return false
	}
	l, err := home.TryLock(p)
	if err != nil {
		return errors.Is(err, home.ErrLocked)
	}
	_ = l.Unlock()
	return false
}

// record is a session folder under sessions/ or trash/.
type record struct {
	session.Info
	Trash bool
}

func records(trash bool) []record {
	root := session.Dir()
	if trash {
		root = home.TrashPath()
	}
	entries, _ := os.ReadDir(root)
	var out []record
	for _, e := range entries {
		p := filepath.Join(root, e.Name())
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if st, err := os.Stat(filepath.Join(p, "session.json")); err != nil || !st.Mode().IsRegular() {
			continue
		}
		in, _ := session.ReadInfo(p)
		in.ID, in.Path = e.Name(), p
		out = append(out, record{Info: in, Trash: trash})
	}
	return out
}

// ---- the workbench's other actions ------------------------------------------------------------------------- //

var (
	entryName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	skillName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,80}$`)
	envName   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,100}$`)
)

// benchFail is a refusal of the workbench: {"error", "code": "workbench"}.
func benchFail(status int, msg string) *workbench.Error {
	return &workbench.Error{Msg: msg, Status: status, Code: "workbench"}
}

func need(cond bool, msg string, status ...int) {
	if !cond {
		code := http.StatusBadRequest
		if len(status) > 0 {
			code = status[0]
		}
		panic(benchFail(code, msg))
	}
}

// benchFallback serves the workbench actions about the app rather than a folder.
func (s *Server) benchFallback(w http.ResponseWriter, r *http.Request) {
	p := parts(r.URL.Path)
	action := ""
	if len(p) == 3 {
		action = p[2]
	}
	var data map[string]any
	if r.Method == http.MethodGet {
		data = queryMap(r)
	} else {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err != nil || dec.Decode(&data) != nil || data == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Send a JSON object.", "code": "workbench"})
			return
		}
	}
	out, err := s.benchDo(r.Method, action, data)
	if err != nil {
		var e *workbench.Error
		var refused *control.Error
		switch {
		case errors.As(err, &e):
			writeJSON(w, e.Status, map[string]any{"error": e.Msg, "code": e.Code})
		case errors.As(err, &refused):
			writeJSON(w, http.StatusConflict, map[string]any{"error": refused.Msg, "code": "refused",
				"detail": refused.Detail})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "code": "workbench"})
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) benchDo(method, action string, data map[string]any) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			e, ok := p.(*workbench.Error)
			if !ok {
				panic(p)
			}
			out, err = nil, e
		}
	}()
	if method == http.MethodGet {
		return s.benchGet(action, data)
	}
	return s.benchPost(action, data)
}

func str(data map[string]any, key string) string {
	v, _ := data[key].(string)
	return v
}

// insideRoot is raw under root, resolved; refused when it leaves root.
func insideRoot(root, raw string, exists bool) string {
	need(!strings.ContainsFunc(raw, func(r rune) bool { return r < 32 }), "Invalid path.")
	root = resolveDir(root)
	path := raw
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, raw)
	}
	path = resolveDir(path)
	rel, err := filepath.Rel(root, path)
	need(err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel), "That path is outside this working folder.", http.StatusForbidden)
	if exists {
		_, err := os.Stat(path)
		need(err == nil, "That path no longer exists.", http.StatusNotFound)
	}
	return path
}

func (s *Server) configProblem() any {
	if _, err := config.ReadSettings(); err != nil {
		return err.Error()
	}
	return nil
}

func (s *Server) benchGet(action string, data map[string]any) (any, error) {
	switch action {
	case "health":
		_, gitErr := exec.LookPath("git")
		var uiBytes int64
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if st, err := os.Stat(home.WorkbenchPath() + suffix); err == nil {
				uiBytes += st.Size()
			}
		}
		problem := s.configProblem()
		return map[string]any{"version": agent.Version, "pid": os.Getpid(), "started": s.started,
			"busy": s.busy(), "build": s.Build, "home": home.Dir(), "git": gitErr == nil,
			"disk_free": diskFree(home.Dir()), "ui_bytes": uiBytes, "terminals": s.terminalCount(),
			"config_ok": problem == nil, "config_error": problem}, nil
	case "trash":
		items := []any{}
		for _, r := range records(true) {
			items = append(items, map[string]any{"id": r.ID, "title": r.Title, "cwd": r.Cwd,
				"updated": unix(r.Updated)})
		}
		return map[string]any{"items": items}, nil
	case "workspaces":
		all := append(records(false), records(true)...)
		rows := []any{}
		root := home.WorkspacesPath()
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				continue
			}
			p := filepath.Join(root, e.Name())
			size, count, cut := inventory(p)
			owners := []any{}
			for _, r := range all {
				if r.Cwd != "" && samePath(resolveDir(r.Cwd), resolveDir(p)) {
					owners = append(owners, map[string]any{"id": r.ID, "title": r.Title, "trash": r.Trash})
				}
			}
			rows = append(rows, map[string]any{"id": e.Name(), "path": p, "bytes": size, "files": count,
				"partial": cut, "owners": owners})
		}
		return map[string]any{"items": rows, "free": diskFree(home.Dir())}, nil
	case "usage", "tasks":
		return s.usage(), nil
	case "limits":
		return limitsRows(data["fresh"] == "1"), nil
	case "connections":
		return connectionsOverview()
	case "model-metadata":
		model, ok := data["model"].(string)
		if _, present := data["model"]; !present {
			model, ok = "", true
		}
		need(ok && len([]rune(model)) <= 500, "Invalid model ID.")
		return map[string]any{"model": model, "metadata": session.ModelMetadata(model).Map()}, nil
	case "advanced":
		values := map[string]any{}
		if st, err := config.ReadSettings(); err == nil {
			for _, k := range st.Keys() {
				if advanced[k] {
					values[k] = jsonValue(st.Get(k))
				}
			}
		}
		def := config.DefaultConfig()
		models := map[string]any{} // the model a new session of each provider starts with
		for provider, model := range session.DefaultModels {
			models[provider] = nil
			if model != "" {
				models[provider] = model
			}
		}
		return map[string]any{"values": values,
			"defaults": map[string]any{"models": models,
				"reasoning_effort": jsonValue(def.Get("reasoning_effort"))},
			"providers": []string{"openai-responses", "openai-chat", "anthropic", "copilot"}}, nil
	case "skills":
		root := filepath.Join(home.Dir(), "skills")
		rows := []any{}
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			dir := filepath.Join(root, e.Name())
			p := filepath.Join(dir, "SKILL.md")
			if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				continue
			}
			st, err := os.Lstat(p)
			if err != nil || !st.Mode().IsRegular() || st.Size() > 1_000_000 {
				continue
			}
			text, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			rows = append(rows, map[string]any{"name": e.Name(), "text": string(text), "path": p})
		}
		return map[string]any{"items": rows}, nil
	}
	return nil, benchFail(http.StatusNotFound, "Not found.")
}

// advanced is what the Advanced settings may read and change in config.json.
var advanced = map[string]bool{"provider": true, "model": true, "api_base": true, "api_key_env": true,
	"auth": true, "reasoning_effort": true, "gateway": true, "request_extra": true, "bash_timeout_s": true,
	"retry_budget_s": true, "shell_environment_policy": true, "request_max_retries": true,
	"stream_max_retries": true, "unbounded_connection_retries": true, "stream_idle_timeout_ms": true,
	"compaction": true, "context_window": true, "max_output_tokens": true, "model_options": true,
	"service_tier": true}

func inventory(root string) (size int64, count int, cut bool) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			if d != nil && d.IsDir() && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			size += info.Size()
			count++
		}
		if count >= 200_000 {
			cut = true
			return filepath.SkipAll
		}
		return nil
	})
	return size, count, cut
}

// terminalCount is how many terminals the open conversations have.
func (s *Server) terminalCount() int {
	if s.bench == nil {
		return 0
	}
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	n := 0
	for _, id := range ids {
		n += s.bench.TerminalsOf(id)
	}
	return n
}

// usage is a row per listed session with its cost, tokens and how it ended.
func (s *Server) usage() map[string]any {
	seen := map[string]any{}
	if s.bench != nil {
		if out, err := s.bench.Do(http.MethodGet, "state", map[string]any{}); err == nil {
			if m, ok := out.(map[string]string); ok {
				_ = json.Unmarshal([]byte(m["freehand.seen"]), &seen)
			} else if m, ok := out.(map[string]any); ok {
				if raw, ok := m["freehand.seen"].(string); ok {
					_ = json.Unmarshal([]byte(raw), &seen)
				}
			}
		}
	}
	rows := []any{}
	for _, in := range s.listed() {
		row := s.row(in)
		meta := in.Meta
		busy := row["busy"] == true || lockedElsewhere(in.Path)
		row["busy"] = busy
		ended := gjson.Result{}
		if raw, err := home.ReadFile(filepath.Join(in.Path, ".state", "workbench.json")); err == nil {
			ended = gjson.ParseBytes(raw)
		}
		outcome := ended.Get("outcome").String()
		state := outcome
		if state == "" {
			state = meta.Get("status").String()
		}
		if !busy && meta.Get("status").String() == "running" {
			state = "interrupted"
		}
		cfg := gjson.Result{}
		if raw, err := home.ReadFile(home.Session(in.Path).Config()); err == nil {
			cfg = gjson.ParseBytes(raw)
		}
		costKnown := true
		if v := meta.Get("cost_known"); v.Exists() {
			costKnown = v.Bool()
		}
		summary := ""
		if outcome != "" && outcome == state {
			summary = ended.Get("summary").String()
		}
		var seenAt any = 0
		if v, ok := seen[in.ID]; ok {
			seenAt = v
		}
		row["updated"] = unix(in.Updated)
		row["cost"] = numberOr(meta.Get("cost_usd"))
		row["cost_known"] = costKnown
		row["model"] = cfg.Get("model").String()
		cdoc := config.NewDoc()
		if cfg.IsObject() {
			cdoc, _ = config.ParseDoc([]byte(cfg.Raw))
		}
		service := control.ServiceText(cdoc, meta.Get("auth").String())
		row["service"] = service
		// a plan is not billed by the token: its cost is what the same use would cost by key
		row["plan"] = service == "ChatGPT plan" || service == "GitHub Copilot"
		row["input"] = numberOr(meta.Get("input_tokens"))
		row["output"] = numberOr(meta.Get("output_tokens"))
		row["status"] = state
		row["seen"] = seenAt
		row["summary"] = summary
		if busy {
			since := row["asked"]
			s.mu.Lock()
			c := s.sessions[in.ID]
			s.mu.Unlock()
			var doing any
			if c != nil && c.Busy() {
				if at := c.AskedAt(); at > 0 {
					since = at
				}
				doing = c.State()["doing"]
			}
			row["since"] = since
			row["doing"] = doing
			row["steps"] = meta.Get("model_calls").Int()
			row["commands"] = meta.Get("bash_calls").Int()
		}
		rows = append(rows, row)
	}
	return map[string]any{"items": rows,
		"note": "Local session estimates, not a provider bill or remaining subscription quota."}
}

func numberOr(r gjson.Result) any {
	if r.Type != gjson.Number {
		return 0
	}
	var v any
	_ = json.Unmarshal([]byte(r.Raw), &v)
	return v
}

func (s *Server) benchPost(action string, data map[string]any) (any, error) {
	switch action {
	case "connection":
		return mutateConnection(data)
	case "connection-models":
		return s.connectionModels(data)
	case "limits-install":
		need(data["confirm"] == true, "Confirm the installation first.")
		return installLimits(pyStr(orNil(data["service"]))), nil
	case "restore":
		name, ok := data["id"].(string)
		need(ok && entryName.MatchString(name), "Invalid trash entry.")
		source := insideRoot(home.TrashPath(), name, true)
		st, err := os.Stat(filepath.Join(source, "session.json"))
		need(err == nil && st.Mode().IsRegular(), "Not a session.")
		target := filepath.Join(session.Dir(), name)
		_, err = os.Lstat(target)
		need(err != nil, "A session already has this name; nothing was overwritten.", http.StatusConflict)
		if err := os.MkdirAll(session.Dir(), 0o755); err != nil {
			return nil, err
		}
		if err := os.Rename(source, target); err != nil {
			return nil, err
		}
		_ = os.Remove(filepath.Join(target, session.TrashedAt))
		return map[string]any{"id": name}, nil
	case "purge":
		name, ok := data["id"].(string)
		need(ok && entryName.MatchString(name), "Invalid trash entry.")
		need(data["confirm"] == name, "Type the session ID to permanently delete it.")
		p := insideRoot(home.TrashPath(), name, true)
		st, err := os.Stat(filepath.Join(p, "session.json"))
		need(err == nil && st.Mode().IsRegular(), "Not a session.")
		if err := session.Remove(p); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "cleanup":
		root := resolveDir(home.WorkspacesPath())
		p := insideRoot(root, str(data, "id"), true)
		st, err := os.Stat(p)
		need(filepath.Dir(p) == root && err == nil && st.IsDir(), "Select a workspace.")
		need(data["confirm"] == filepath.Base(p), "Type the workspace ID to confirm removal.")
		for _, r := range append(records(false), records(true)...) {
			need(!(r.Cwd != "" && samePath(resolveDir(r.Cwd), p)),
				"This workspace is still owned by sessions (including Trash). Restore or remove them first.",
				http.StatusConflict)
		}
		s.benchIdle(p, true)
		if err := os.RemoveAll(p); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "endpoint-key":
		name, ok := data["name"].(string)
		need(ok && envName.MatchString(name), "Use an uppercase environment-variable name, such as CUSTOM_API_KEY.")
		key, isStr := data["key"].(string)
		need(data["key"] == nil || isStr && strings.TrimSpace(key) != "" && len([]rune(key)) <= 20000,
			"Invalid API key.")
		store := newStore()
		var err error
		if isStr {
			_, err = store.SetAPIKey(name, strings.TrimSpace(key))
		} else {
			_, err = store.RemoveAPIKey(name)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "advanced":
		values, ok := data["values"].(map[string]any)
		need(ok, "Unknown advanced setting.")
		for k := range values {
			need(advanced[k], "Unknown advanced setting.")
		}
		raw, _ := json.Marshal(values)
		need(len(raw) <= 100_000, "Settings are too large.")
		validateAdvanced(values)
		err := config.UpdateSettings(func(d *config.Doc) error {
			for k, v := range values {
				if v == nil {
					d.Delete(k)
				} else if err := d.Set(k, v); err != nil {
					return err
				}
			}
			return config.SyncConnection(d)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "skill":
		name, ok := data["name"].(string)
		need(ok && skillName.MatchString(name), "Use letters, numbers, dots, underscores or dashes for the skill name.")
		root := filepath.Join(home.Dir(), "skills")
		dir := filepath.Join(root, name)
		st, err := os.Lstat(dir)
		need(err != nil || st.Mode()&fs.ModeSymlink == 0, "Invalid skill folder.")
		target := filepath.Join(dir, "SKILL.md")
		st, err = os.Lstat(target)
		exists := err == nil
		need(!exists || st.Mode()&fs.ModeSymlink == 0, "A linked skill cannot be edited here.")
		if truthy(data["remove"]) {
			need(data["confirm"] == true, "Confirm removal.")
			if err := os.Remove(target); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		}
		text, ok := data["text"].(string)
		need(ok && len(text) > 0 && len(text) <= 1_000_000, "Skill text is empty or too large.")
		need(!exists || data["replace"] == true, "This skill exists. Confirm replacement.", http.StatusConflict)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		tmp := filepath.Join(dir, ".SKILL.md.tmp")
		if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, target); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "repair-config":
		need(data["confirm"] == true && s.configProblem() != nil, "Only an invalid config can be reset here.")
		p := config.SettingsPath()
		backup := filepath.Join(filepath.Dir(p), fmt.Sprintf("config.recovery-%d.json", time.Now().UnixNano()))
		if err := os.Rename(p, backup); err != nil {
			return nil, err
		}
		if err := config.WriteSettings(config.NewDoc()); err != nil {
			return nil, err
		}
		return map[string]any{"backup": backup}, nil
	case "save-as", "promote":
		return s.saveAs(action, data)
	}
	return nil, benchFail(http.StatusNotFound, "Not found.")
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case json.Number:
		return x.String() != "0"
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// benchIdle refuses while terminals (when terminals is set) or conversations work in folder.
func (s *Server) benchIdle(folder string, terminals bool) {
	if terminals && s.bench != nil {
		for _, id := range s.openIDs() {
			out, err := s.bench.Do(http.MethodGet, "terminals", map[string]any{"session": id})
			if err != nil {
				continue
			}
			items, _ := out.(map[string]any)["items"].([]any)
			for _, it := range items {
				t, _ := it.(map[string]any)
				cwd, _ := t["cwd"].(string)
				need(!(t["exit"] == nil && samePath(resolveDir(cwd), resolveDir(folder))),
					"Close terminals in this working folder before moving or removing it.", http.StatusConflict)
			}
		}
	}
	if err := s.idleFolder(folder); err != nil {
		var e *workbench.Error
		if errors.As(err, &e) {
			panic(e)
		}
		panic(&workbench.Error{Msg: err.Error(), Status: http.StatusConflict, Code: "refused"})
	}
}

func (s *Server) openIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	return ids
}

// saveAs copies a file or folder of a conversation elsewhere; promote makes a
// No project workspace a project (copied, or moved when asked).
func (s *Server) saveAs(action string, data map[string]any) (any, error) {
	sid := str(data, "session")
	need(sid != "", "Open or create a conversation first.", http.StatusConflict)
	c, err := s.Session(sid)
	if err != nil {
		return nil, err
	}
	cwd := workdir(c)
	st, err := os.Stat(cwd)
	need(err == nil && st.IsDir(), "The working folder is missing. Restore it or start a conversation in another folder.",
		http.StatusConflict)
	s.benchIdle(cwd, false)
	source := insideRoot(cwd, orDot(str(data, "path")), true)
	raw, ok := data["destination"].(string)
	need(ok && (strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~") || filepath.IsAbs(raw)),
		"Choose an absolute destination path.")
	target := resolveDir(expandUser(raw))
	_, err = os.Lstat(target)
	need(err != nil, "The destination already exists. Choose a new name; nothing was overwritten.", http.StatusConflict)
	pst, err := os.Stat(filepath.Dir(target))
	need(err == nil && pst.IsDir(), "The destination's parent folder does not exist.")
	rel, rerr := filepath.Rel(source, target)
	need(!samePath(target, source) && (rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))),
		"Choose a destination outside the source.")
	if action == "promote" {
		info, _ := session.ReadInfo(c.Dir)
		need(info.Project == "", "Only No project workspaces can be moved here.")
		need(samePath(source, cwd), "Move the whole workspace, not a subdirectory.")
		if truthy(data["move"]) {
			s.benchIdle(cwd, true)
			need(data["confirm"] == true, "Confirm moving the files; the old conversation stays in place.")
			refs := 0
			for _, r := range append(records(false), records(true)...) {
				if r.Cwd != "" && samePath(resolveDir(r.Cwd), cwd) {
					refs++
				}
			}
			need(refs == 1, "This workspace is shared with another conversation or Trash entry. "+
				"Copy it instead, so the other conversation keeps its files.", http.StatusConflict)
			gst, gerr := os.Stat(filepath.Join(cwd, ".git"))
			need(gerr != nil || gst.IsDir(), "This is a linked worktree. Manage its location in Git instead.")
			if err := os.Rename(cwd, target); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				return nil, err
			}
			_, _ = s.listProject(target, true)
			return map[string]any{"path": target, "needs_trust": true, "original_kept": false}, nil
		}
	}
	if err := copyTree(source, target); err != nil {
		return nil, err
	}
	if action == "promote" {
		_, _ = s.listProject(target, true)
		return map[string]any{"path": target, "needs_trust": true, "original_kept": true}, nil
	}
	return map[string]any{"path": target}, nil
}

func orDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// copyTree copies a file, or a folder without its .git entries; links are
// copied as links, never followed.
func copyTree(source, target string) error {
	st, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return copyFile(source, target, st.Mode())
	}
	return filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(source, p)
		if d.Name() == ".git" && p != source {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(target, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, dst)
		case d.IsDir():
			return os.MkdirAll(dst, info.Mode().Perm()|0o700)
		default:
			return copyFile(p, dst, info.Mode())
		}
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if st, err := os.Stat(src); err == nil {
		_ = os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	return nil
}

var (
	envVar   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	allowedK = map[string]bool{"context_window": true, "max_output_tokens": true, "reasoning_effort": true,
		"request_extra": true, "service_tier": true}
)

// whole is v as an integer when it is one in the JSON (not 1.0).
func whole(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(n.String(), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

func number(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func checkEndpoint(v any) {
	raw, ok := v.(string)
	need(ok, "An endpoint must be a URL.")
	u, err := url.Parse(raw)
	need(err == nil, "Invalid endpoint URL.")
	need((u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !strings.Contains(raw, "?") && u.Fragment == "" && !strings.Contains(raw, "#"),
		"Use an http(s) endpoint without credentials, query parameters or fragments.")
	h := u.Hostname()
	need(u.Scheme == "https" || h == "127.0.0.1" || h == "localhost" || h == "::1",
		"Remote endpoints must use HTTPS. HTTP is allowed only on loopback.")
}

func validateAdvanced(values map[string]any) {
	for key, value := range values {
		if value == nil {
			continue
		}
		switch key {
		case "compaction":
			raw, _ := json.Marshal(value)
			if err := agent.ValidateCompaction(gjson.ParseBytes(raw)); err != nil {
				panic(benchFail(http.StatusBadRequest, err.Error()))
			}
		case "api_base":
			checkEndpoint(value)
		case "gateway":
			gw, ok := value.(map[string]any)
			okKeys := ok
			for k := range gw {
				if k != "api_base" && k != "api_key_env" && k != "accounts" && k != "anthropic_api_base" {
					okKeys = false
				}
			}
			need(okKeys, "Gateway uses api_base, api_key_env, accounts and optional anthropic_api_base.")
			checkEndpoint(gw["api_base"])
			if v, ok := gw["anthropic_api_base"]; ok {
				checkEndpoint(v)
			}
			accounts := map[string]any{}
			if v, ok := gw["accounts"]; ok {
				accounts, _ = v.(map[string]any)
			}
			good := accounts != nil && len(accounts) <= 100
			for _, v := range accounts {
				if _, ok := v.(string); !ok {
					good = false
				}
			}
			need(good, "Gateway accounts must map model prefixes to account names.")
			keyEnv := any("OPENAI_API_KEY")
			if v, ok := gw["api_key_env"]; ok {
				keyEnv = v
			}
			k, ok := keyEnv.(string)
			need(ok && envVar.MatchString(k), "Choose the environment variable containing the gateway key.")
		case "provider":
			p, _ := value.(string)
			need(p == "openai-responses" || p == "openai-chat" || p == "anthropic" || p == "copilot",
				"Unknown provider.")
		case "auth":
			a, _ := value.(string)
			need(a == "auto" || a == "chatgpt" || a == "api_key" || a == "google" || a == "none",
				"Unknown authentication method.")
		case "api_key_env":
			k, ok := value.(string)
			need(ok && envVar.MatchString(k), "Choose the environment variable containing the API key.")
		case "service_tier":
			t, ok := value.(string)
			need(ok && t != "" && len([]rune(t)) <= 100 && !strings.ContainsFunc(t, unicode.IsSpace),
				"Service tier must be a nonempty name, or null to leave it unspecified.")
		case "context_window", "max_output_tokens":
			n, ok := whole(value)
			need(ok && n >= 1 && n <= 100_000_000, fmt.Sprintf("Invalid %s token limit.", key))
		case "model_options":
			opts, ok := value.(map[string]any)
			need(ok && len(opts) <= 200, "Model options must be an object of model IDs.")
			for model, o := range opts {
				entry, ok := o.(map[string]any)
				good := ok && model != "" && len([]rune(model)) <= 1000
				for k := range entry {
					good = good && allowedK[k]
				}
				need(good, "Invalid model options.")
				validateAdvanced(entry)
			}
		case "request_extra", "shell_environment_policy":
			_, ok := value.(map[string]any)
			need(ok, key+" must be a JSON object.")
		case "bash_timeout_s", "retry_budget_s":
			f, ok := number(value)
			need(ok && f >= 1 && f <= 86400, key+" must be 1–86400 seconds.")
		case "request_max_retries", "stream_max_retries":
			n, ok := whole(value)
			need(ok && n >= 0 && n <= 100, key+" must be 0–100 retries.")
		case "stream_idle_timeout_ms":
			n, ok := whole(value)
			need(ok && n >= 1 && n <= 86400000, key+" must be 1–86400000 milliseconds.")
		case "unbounded_connection_retries":
			_, ok := value.(bool)
			need(ok, key+" must be true or false.")
		default:
			v, ok := value.(string)
			need(ok && len([]rune(v)) <= 1000, fmt.Sprintf("Invalid %s.", key))
		}
	}
}

func newStore() *auth.Store { return auth.NewStore() }
