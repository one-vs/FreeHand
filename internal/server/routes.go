package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/modelicons"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/usercommands"
	"github.com/tidwall/gjson"
)

const (
	// MaxListed is how many projects the sidebar lists, and sessions of each, at first.
	MaxListed = 60
	// ImageMax is the largest image a message may carry when the session's
	// image_max_bytes is not set, and the largest image file previewed.
	ImageMax = 4_000_000
)

// imageLimit is the largest image a message of a session with this config may
// carry: its image_max_bytes when that is a positive number, else ImageMax.
func imageLimit(cfg *config.Doc) int {
	v := cfg.Get("image_max_bytes")
	if v.Type != gjson.Number || v.Float() < 1 {
		return ImageMax
	}
	return int(min(v.Float(), float64(BodyMax)))
}

// sizeText is n bytes as the page says it: whole megabytes as "4 MB".
func sizeText(n int) string {
	if n%1_000_000 == 0 {
		return strconv.Itoa(n/1_000_000) + " MB"
	}
	return strconv.Itoa(n) + " bytes"
}

// picture is the name of an image kept with a session.
var picture = regexp.MustCompile(`^\d{4}\.(png|jpg|gif|webp)$`)

// pageCommands are the page's own slash commands: a command file or skill of
// the same name does not take their place.
var pageCommands = []string{"new", "model", "effort", "diff", "undo", "rewind", "context", "rename", "export", "copy",
	"mcp", "skills", "login", "settings", "help", "pin", "archive"}

func resolveDir(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p
}

// folder is a folder the page named, or the server's own when it named none.
func (s *Server) folder(raw any) (string, error) {
	p, _ := raw.(string)
	if p == "" {
		return s.Cwd, nil
	}
	if strings.HasPrefix(p, "~") {
		if h, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(h, p[1:])
		}
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", apiErr(http.StatusBadRequest, p+" does not exist.")
	}
	if !st.IsDir() {
		return "", apiErr(http.StatusBadRequest, p+" is not a folder.")
	}
	return resolveDir(p), nil
}

// location is the folder of a request: "" for an explicit No project.
func (s *Server) location(data map[string]any) (string, bool, error) {
	if v, ok := data["no_project"]; ok && (v == true || v == "1") {
		return "", true, nil
	}
	if v, ok := data["project"]; ok && v == nil {
		return "", true, nil
	}
	f, err := s.folder(data["cwd"])
	return f, false, err
}

func queryMap(r *http.Request) map[string]any {
	out := map[string]any{}
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		raw, val, _ := strings.Cut(pair, "=")
		k, err1 := url.QueryUnescape(raw)
		v, err2 := url.QueryUnescape(val)
		if err1 != nil || err2 != nil || v == "" {
			continue // a blank value is no value
		}
		if _, seen := out[k]; !seen {
			out[k] = v
		}
	}
	return out
}

// Session is the open session sid, opened now if it is not yet.
func (s *Server) Session(sid string) (*control.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waitClosing(sid)
	if c, ok := s.sessions[sid]; ok {
		s.touch(sid, time.Now())
		return c, nil
	}
	if s.closing.Load() {
		return nil, apiErr(http.StatusServiceUnavailable, "Freehand is stopping.")
	}
	d := filepath.Join(session.Dir(), sid)
	if sid == "" || strings.ContainsAny(sid, `/\:`) || sid == "." || sid == ".." {
		return nil, apiErr(http.StatusNotFound, "No such session.")
	}
	if st, err := os.Stat(filepath.Join(d, "session.json")); err != nil || !st.Mode().IsRegular() {
		return nil, apiErr(http.StatusNotFound, "No such session.")
	}
	info, _ := session.ReadInfo(d)
	cwd := info.Cwd
	if cwd == "" {
		cwd = s.Cwd
	}
	c, err := control.OpenWith(d, cwd, control.Options{Gate: s.turnGate(), Queue: s.Limits.Queue,
		Seq: s.open.seq[sid]})
	if err != nil {
		return nil, err
	}
	s.sessions[sid] = c
	s.touch(sid, time.Now())
	return c, nil
}

// ---- GET ----------------------------------------------------------------------------------------------------- //

func (s *Server) get(w http.ResponseWriter, r *http.Request, p []string) error {
	query := queryMap(r)
	switch {
	case eq(p, "api", "health"):
		writeJSON(w, http.StatusOK, s.health())
	case eq(p, "api", "ping"):
		writeJSON(w, http.StatusOK, map[string]any{"build": s.Build, "version": agent.Version, "busy": s.busy() || s.terminalsRunning(),
			"pid": os.Getpid()})
	case eq(p, "api", "state"):
		cwd, none, err := s.location(query)
		if err != nil {
			return err
		}
		limit := MaxListed
		if raw, ok := query["projects"].(string); ok {
			if n, ok := digits(raw); ok {
				limit = int(n)
			}
		}
		every := map[string]bool{}
		all, _ := query["all"].(string)
		for _, p := range strings.Split(all, "\n") {
			if p != "" {
				every[p] = true
			}
		}
		writeJSON(w, http.StatusOK, s.overview(cwd, none, limit, every, query["all_no_project"] == "1"))
	case eq(p, "api", "settings"):
		cwd, none, err := s.location(query)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, s.settings(cwd, none))
	case eq(p, "api", "search"):
		cwd, none, err := s.location(query)
		if err != nil {
			return err
		}
		q, _ := query["q"].(string)
		if r := []rune(q); len(r) > 200 {
			q = string(r[:200])
		}
		writeJSON(w, http.StatusOK, map[string]any{"hits": s.search(q, 40), "projects": s.foundProjects(q, cwd, none)})
	case eq(p, "api", "files"):
		cwd, none, err := s.location(query)
		if err != nil {
			return err
		}
		list := []string{}
		if !none {
			q, _ := query["q"].(string)
			list = files(cwd, q)
		}
		writeJSON(w, http.StatusOK, map[string]any{"files": list})
	case len(p) == 3 && p[0] == "api" && p[1] == "model-icons" && strings.HasSuffix(p[2], ".svg"):
		body := modelicons.SVG(strings.TrimSuffix(p[2], ".svg"))
		if body == nil {
			return apiErr(http.StatusNotFound, "No such icon.")
		}
		// a fetched SVG is shown as an image only; were it opened, it runs nothing
		reply(w, http.StatusOK, body, "image/svg+xml", map[string]string{"Cache-Control": "max-age=604800",
			"Content-Security-Policy": "sandbox; default-src 'none'; style-src 'unsafe-inline'"})
	case eq(p, "api", "models"):
		return s.modelsReply(w, query)
	case eq(p, "api", "archived"):
		path, _ := query["path"].(string)
		writeJSON(w, http.StatusOK, map[string]any{"hits": s.archivedRows(path, query["no_project"] == "1")})
	case len(p) >= 2 && p[0] == "api" && p[1] == "mcp":
		if s.MCP == nil {
			if len(p) == 4 && p[3] == "tools" {
				return mcpTools(w, p[2])
			}
			return apiErr(http.StatusNotFound, "Not found.")
		}
		s.MCP.ServeHTTP(w, r)
	case len(p) == 4 && p[0] == "api" && p[1] == "sessions" && (p[3] == "export" || p[3] == "pdf"):
		h := s.Export
		if p[3] == "pdf" {
			h = s.PDF
		}
		if h == nil {
			return s.sessionGet(w, p[2], p[3], query)
		}
		h.ServeHTTP(w, r)
	case len(p) == 4 && p[0] == "api" && p[1] == "sessions" && p[3] != "events":
		return s.sessionGet(w, p[2], p[3], query)
	case eq(p, "api", "commands"):
		cwd, none, err := s.location(query)
		if err != nil {
			return err
		}
		project := !none
		if sid, _ := query["session"].(string); sid != "" {
			c, err := s.Session(sid)
			if err != nil {
				return err
			}
			cwd = c.Cwd
			project = trustedSession(c)
		} else if !none {
			t, ok := session.Trust(cwd)
			project = ok && t
		}
		if cwd == "" {
			cwd = home.Dir()
		}
		cmds := []map[string]string{}
		for _, c := range usercommands.Available(cwd, project, pageCommands) {
			cmds = append(cmds, map[string]string{"name": c.Name, "description": c.Description, "kind": c.Kind})
		}
		writeJSON(w, http.StatusOK, map[string]any{"commands": cmds})
	case len(p) == 3 && p[0] == "api" && p[1] == "sessions":
		c, err := s.Session(p[2])
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"state": c.State(), "history": control.History(c.Dir)})
	case len(p) == 4 && p[0] == "api" && p[1] == "sessions" && p[3] == "events":
		c, err := s.Session(p[2])
		if err != nil {
			return err
		}
		raw := r.Header.Get("Last-Event-ID")
		if raw == "" {
			raw, _ = query["after"].(string)
		}
		var after *int64
		if n, ok := digits(raw); ok {
			after = &n
		}
		s.events(w, r, c, after)
	case len(p) == 5 && p[0] == "api" && p[1] == "sessions" && (p[3] == "images" || p[3] == "queued-images"):
		if !picture.MatchString(p[4]) {
			return apiErr(http.StatusNotFound, "No such image.")
		}
		c, err := s.Session(p[2])
		if err != nil {
			return err
		}
		folder := c.Dir
		if p[3] == "queued-images" {
			folder = filepath.Join(folder, ".state", "queue")
		}
		data, err := os.ReadFile(filepath.Join(folder, "images", p[4]))
		if err != nil {
			return apiErr(http.StatusNotFound, "No such image.")
		}
		kind := map[string]string{"png": "image/png", "jpg": "image/jpeg", "gif": "image/gif",
			"webp": "image/webp"}[strings.TrimPrefix(filepath.Ext(p[4]), ".")]
		reply(w, http.StatusOK, data, kind, map[string]string{"Cache-Control": "private, max-age=86400"})
	default:
		return apiErr(http.StatusNotFound, "Not found.")
	}
	return nil
}

func eq(p []string, want ...string) bool {
	if len(p) != len(want) {
		return false
	}
	for i := range p {
		if p[i] != want[i] {
			return false
		}
	}
	return true
}

func digits(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}

func trustedSession(c *control.Session) bool {
	raw, err := home.ReadFile(home.Session(c.Dir).Config())
	return err != nil || gjson.GetBytes(raw, "project_instructions").Type != gjson.False
}

func (s *Server) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.sessions {
		if c.Busy() {
			return true
		}
	}
	return false
}

func unix(t interface{ UnixNano() int64 }) float64 { return float64(t.UnixNano()) / 1e9 }

// row is a session as the sidebar lists it.
func (s *Server) row(in session.Info) map[string]any {
	s.mu.Lock()
	c := s.sessions[in.ID]
	s.mu.Unlock()
	project := "No project"
	if in.Project != "" {
		project = filepath.Base(in.Project)
	}
	asked := unix(in.Asked)
	if c != nil && c.Busy() && c.AskedAt() > 0 {
		asked = c.AskedAt()
	}
	return map[string]any{"id": in.ID, "title": in.Title, "updated": unix(in.Updated), "asked": asked,
		"project": project, "branch": in.Raw.Get("worktree.branch").String(), "calls": in.Turns,
		"busy": c != nil && c.Busy(), "pinned": in.Raw.Get("pinned").Bool(), "archived": in.Raw.Get("archived").Bool()}
}

func jsonValue(r gjson.Result) any {
	if !r.Exists() {
		return nil
	}
	var v any
	_ = json.Unmarshal([]byte(r.Raw), &v)
	return v
}

// ---- POST ---------------------------------------------------------------------------------------------------- //

func (s *Server) post(p []string, data map[string]any) (any, error) {
	switch {
	case eq(p, "api", "model-icons"):
		asked, _ := data["models"].([]any)
		if len(asked) > 1000 {
			asked = asked[:1000]
		}
		names := []string{}
		for _, n := range asked {
			if !truthy(n) {
				continue
			}
			name := pyStr(n)
			if r := []rune(name); len(r) > 200 {
				name = string(r[:200])
			}
			names = append(names, name)
		}
		return map[string]any{"icons": modelicons.IconsFor(names)}, nil
	case eq(p, "api", "trust"):
		f, err := s.folder(data["cwd"])
		if err != nil {
			return nil, err
		}
		trusted, _ := data["trusted"].(bool)
		if err := session.SetTrust(f, trusted); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case eq(p, "api", "sessions"):
		cwd, none, err := s.location(data)
		if err != nil {
			return nil, err
		}
		c, err := s.create(cwd, none, data["worktree"])
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": filepath.Base(c.Dir)}, nil
	case eq(p, "api", "projects"):
		path, err := s.listProject(data["path"], !truthy(data["remove"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": path}, nil
	case eq(p, "api", "settings"):
		key := fmt.Sprint(data["key"])
		if err := setSetting(key, data["value"]); err != nil {
			return nil, err
		}
		return s.settingsAt(data)
	case eq(p, "api", "login"):
		switch data["service"] {
		case "chatgpt":
			return map[string]any{"signin": s.signIn()}, nil
		case "copilot":
			return nil, apiErr(http.StatusBadRequest, "GitHub Copilot sign-in is not available in this build.")
		}
		key, _ := data["key"].(string)
		if err := saveKey(fmt.Sprint(data["service"]), key, truthy(data["default"])); err != nil {
			return nil, err
		}
		return s.settingsAt(data)
	case eq(p, "api", "mcp"):
		return s.mcpSave(data)
	case eq(p, "api", "provider"):
		service, _ := data["service"].(string)
		if err := useService(service); err != nil {
			return nil, err
		}
		return s.settingsAt(data)
	case eq(p, "api", "logout"):
		if err := signOut(fmt.Sprint(data["service"])); err != nil {
			return nil, err
		}
		return s.settingsAt(data)
	case eq(p, "api", "shutdown"):
		if s.OnShutdown == nil {
			return nil, apiErr(http.StatusNotFound, "Not found.")
		}
		if s.busy() {
			return nil, apiErr(http.StatusConflict, "Something is running here.")
		}
		s.OnShutdown()
		return map[string]any{"ok": true}, nil
	case len(p) == 4 && p[0] == "api" && p[1] == "sessions":
		return s.sessionPost(p[2], p[3], data)
	}
	return nil, apiErr(http.StatusNotFound, "Not found.")
}

// create starts a session in cwd ("" with none: a workspace of its own). A
// folder nobody has decided about is asked about first (code "needs_trust").
func (s *Server) create(cwd string, none bool, worktree any) (*control.Session, error) {
	if s.configProblem() != nil {
		return nil, apiErr(http.StatusConflict, "Fix the invalid configuration in Service health before starting a conversation.")
	}
	if !none {
		if _, ok := session.Trust(cwd); !ok {
			return nil, &APIError{Status: http.StatusConflict, Msg: "Do you trust the files in this folder?",
				Code: "needs_trust", Extra: map[string]any{"project": session.ProjectKey(cwd)}}
		}
	}
	at := cwd
	if none {
		at = ""
	}
	opts := session.CreateOptions{Interactive: true, Web: true}
	if truthy(worktree) && !none {
		w, ok := worktree.(map[string]any)
		if !ok {
			return nil, apiErr(http.StatusBadRequest, "Invalid worktree.")
		}
		base := fmt.Sprint(w["base"])
		if w["base"] == nil {
			base = ""
		}
		under, settings, err := worktreeHome()
		if err != nil {
			return nil, err
		}
		target, err := newWorktree(cwd, w["branch"], base, under)
		if err != nil {
			return nil, err
		}
		branch, _ := w["branch"].(string)
		opts.Worktree = &session.Worktree{Project: cwd, Branch: branch, Base: base}
		opts.Overrides = settings
		at = target
	}
	d, err := session.Create(at, opts)
	if err != nil {
		return nil, err
	}
	_, hidden := savedProjects()
	for _, h := range hidden {
		if !none && h == cwd {
			_, _ = s.listProject(cwd, true)
		}
	}
	return s.Session(filepath.Base(d))
}

func (s *Server) sessionPost(sid, action string, data map[string]any) (any, error) {
	c, err := s.Session(sid)
	if err != nil {
		return nil, err
	}
	switch action {
	case "message":
		var images []control.Image
		list, _ := data["images"].([]any)
		for i, it := range list {
			if i == control.ImagesMax {
				break
			}
			m, _ := it.(map[string]any)
			enc, _ := m["data"].(string)
			raw, err := base64.StdEncoding.DecodeString(enc)
			if m == nil || err != nil {
				return nil, apiErr(http.StatusBadRequest, "An image could not be read.")
			}
			name, _ := m["name"].(string)
			if limit := imageLimit(c.Config()); len(raw) > limit {
				if name == "" {
					name = "An image"
				}
				return nil, apiErr(http.StatusRequestEntityTooLarge, name+" is larger than "+sizeText(limit)+".")
			}
			if name == "" {
				name = "image"
			}
			images = append(images, control.Image{Name: name, Data: raw})
		}
		kept, err := pictures(c, data["pictures"])
		if err != nil {
			return nil, err
		}
		images = append(images, kept...)
		if len(images) > control.ImagesMax {
			images = images[:control.ImagesMax]
		}
		mode := "steer"
		if m, ok := data["mode"]; ok {
			mode, _ = m.(string)
		}
		if mode != "steer" && mode != "queue" {
			return nil, apiErr(http.StatusBadRequest, "Message mode must be steer or queue.")
		}
		text, _ := data["text"].(string)
		result, err := c.Send(expand(c, text), images, mode)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": result}, nil
	case "interrupt":
		if err := c.Interrupt(); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "unqueue":
		text, _ := data["text"].(string)
		id, _ := data["queue_id"].(string)
		if err := c.Unqueue(text, id); err != nil {
			return nil, err
		}
		return map[string]any{"state": c.State()}, nil
	case "title":
		title, _ := data["title"].(string)
		title = strings.Join(strings.Fields(title), " ")
		if r := []rune(title); len(r) > 200 {
			title = string(r[:200])
		}
		if err := session.SetTitle(c.Dir, title); err != nil {
			return nil, err
		}
		st := c.State()
		c.Emit(control.Event{"type": "title", "title": st["title"]}) // the other tabs
		return map[string]any{"state": st}, nil
	case "flag":
		name, _ := data["name"].(string)
		if name != "pinned" && name != "archived" {
			return nil, apiErr(http.StatusBadRequest, "A session is pinned or archived.")
		}
		on, _ := data["on"].(bool)
		if err := setFlag(c.Dir, name, on); err != nil {
			return nil, err
		}
		c.Emit(control.Event{"type": "flags", "state": c.State()})
		return map[string]any{"state": c.State()}, nil
	case "delete":
		if c.Busy() {
			return nil, &control.Error{Msg: "This waits until the model is done."}
		}
		if s.terminalsOf(sid) {
			return nil, apiErr(http.StatusConflict, "Close this conversation's integrated terminals before deleting it.")
		}
		if s.bench != nil {
			s.bench.CloseTerminalsOf(sid)
		}
		c.Emit(control.Event{"type": "deleted"}) // a page open on it elsewhere moves on, and says why
		s.mu.Lock()
		delete(s.sessions, sid)
		delete(s.open.used, sid)
		delete(s.open.seq, sid)
		if s.open.closing == nil {
			s.open.closing = map[string]chan struct{}{}
		}
		gone := make(chan struct{}) // a request meanwhile waits, then finds the folder gone
		s.open.closing[sid] = gone
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			close(gone)
			delete(s.open.closing, sid)
			s.mu.Unlock()
		}()
		c.Close()
		if _, err := session.Trash(c.Dir); err != nil {
			if errors.Is(err, session.ErrBusy) {
				return nil, apiErr(http.StatusConflict, "This session is working in another process. "+
					"Stop it before deleting it.")
			}
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	}
	if out, ok, err := s.sessionMore(c, sid, action, data); ok {
		return out, err
	}
	return nil, apiErr(http.StatusNotFound, "Not found.")
}

// expand is the text a message that starts with a command's name stands for.
func expand(c *control.Session, text string) string {
	if !strings.HasPrefix(strings.TrimLeft(text, " \t\r\n"), "/") {
		return text
	}
	if out, ok := usercommands.Expand(c.Cwd, text, trustedSession(c), pageCommands); ok {
		return out
	}
	return text
}

// pictures are images kept with the session, by name, to send again.
func pictures(c *control.Session, names any) ([]control.Image, error) {
	list, _ := names.([]any)
	var out []control.Image
	for i, n := range list {
		if i == control.ImagesMax {
			break
		}
		name := fmt.Sprint(n)
		data, err := os.ReadFile(filepath.Join(c.Dir, "images", name))
		if !picture.MatchString(name) || err != nil {
			return nil, apiErr(http.StatusNotFound, "An image of that message is no longer there.")
		}
		out = append(out, control.Image{Name: name, Data: data})
	}
	return out, nil
}

// setFlag pins a session or archives it, in its session.json.
func setFlag(dir, name string, on bool) error {
	return session.EditInfo(dir, true, func(doc *config.Doc) error { // ASCII, as session.json is written
		if on {
			_ = doc.Set(name, true)
		} else {
			doc.Delete(name)
		}
		if name == "archived" && on {
			doc.Delete("pinned") // an archived session is out of the list, pins too
		}
		return nil
	})
}

// pyStr renders a JSON value the way the page's names are keyed: numbers without a
// needless ".0", booleans capitalised.
func pyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case json.Number:
		return x.String()
	}
	return fmt.Sprint(v)
}
