package server

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/session"
)

// FilesMax is how many files are looked through for an @ mention.
const FilesMax = 20000

// listed is every session of the list, the one asked last first, with the
// sessions whose first message is still being set up.
func (s *Server) listed() []session.Info {
	found := session.All()
	known := map[string]bool{}
	for _, in := range found {
		known[in.ID] = true
	}
	s.mu.Lock()
	var starting []*control.Session
	for id, c := range s.sessions {
		if !known[id] && c.Busy() {
			starting = append(starting, c)
		}
	}
	s.mu.Unlock()
	for _, c := range starting {
		if in, ok := session.ReadInfo(c.Dir); ok {
			if at := c.AskedAt(); at > 0 {
				in.Asked = time.Unix(0, int64(at*1e9))
			}
			found = append(found, in)
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].Asked.After(found[j].Asked) })
	return found
}

func stringsOf(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// savedProjects is the sidebar's folders added and taken off by hand.
func savedProjects() (added, hidden []string) {
	saved := jsonValue(config.LoadSettings().Get("web_projects"))
	m, _ := saved.(map[string]any)
	return stringsOf(m["added"]), stringsOf(m["hidden"])
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// projects is the sidebar's projects: every folder an interactive session was
// started in and every folder added by hand, less the ones taken off the list;
// cwd (unless none) is always there. The first limit are listed, each with its
// first MaxListed sessions, or all of them for a folder in every.
func (s *Server) projects(cwd string, none bool, limit int, every map[string]bool, found []session.Info) []map[string]any {
	if found == nil {
		found = s.listed()
	}
	rows := map[string][]map[string]any{}
	archived := map[string]int{}
	var order []string
	for _, in := range found {
		if !in.Interactive || in.Project == "" {
			continue
		}
		if _, ok := rows[in.Project]; !ok {
			order = append(order, in.Project)
			rows[in.Project] = []map[string]any{}
		}
		if in.Raw.Get("archived").Bool() {
			archived[in.Project]++
			continue
		}
		rows[in.Project] = append(rows[in.Project], s.row(in))
	}
	for _, list := range rows {
		sort.SliceStable(list, func(i, j int) bool { return list[i]["pinned"] == true && list[j]["pinned"] != true })
	}
	added, hidden := savedProjects()
	var candidates []string
	if !none && cwd != "" {
		candidates = append(candidates, cwd)
	}
	for i := len(added) - 1; i >= 0; i-- {
		candidates = append(candidates, added[i])
	}
	seen := map[string]bool{}
	var fresh []string
	for _, p := range candidates {
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, ok := rows[p]; !ok && isDir(p) {
			fresh = append(fresh, p)
		}
	}
	hide := map[string]bool{}
	for _, h := range hidden {
		if none || h != cwd {
			hide[h] = true
		}
	}
	var shown []string
	for _, p := range append(order, fresh...) {
		if !hide[p] {
			shown = append(shown, p)
		}
	}
	names := make([]string, len(shown))
	count := map[string]int{}
	for i, p := range shown {
		names[i] = filepath.Base(p)
		if names[i] == "" || names[i] == "." || names[i] == string(filepath.Separator) {
			names[i] = p
		}
		count[names[i]]++
	}
	out := []map[string]any{}
	for i, p := range shown {
		if i >= max(limit, 1) {
			break
		}
		name := names[i]
		if parent := filepath.Base(filepath.Dir(p)); count[name] > 1 && parent != "" && parent != "." &&
			parent != string(filepath.Separator) {
			name = parent + "/" + name
		}
		list := rows[p]
		if list == nil {
			list = []map[string]any{}
		}
		n := len(list)
		if !every[p] && len(list) > MaxListed {
			list = list[:MaxListed]
		}
		out = append(out, map[string]any{"path": p, "name": name, "missing": !isDir(p), "sessions": list,
			"count": n, "archived": archived[p]})
	}
	return out
}

// overview is what the page shows before a session is open: the sidebar's
// projects and sessions, and what a new session here would get.
func (s *Server) overview(cwd string, none bool, limit int, every map[string]bool, everyLoose bool) map[string]any {
	found := s.listed()
	projects := s.projects(cwd, none, 1<<30, every, found)
	listedPaths := map[string]bool{}
	for _, p := range projects {
		listedPaths[p["path"].(string)] = true
	}
	loose := []map[string]any{}
	looseArchived := 0
	pinned := []map[string]any{}
	for _, in := range found {
		if !in.Interactive {
			continue
		}
		if in.Project == "" {
			if in.Raw.Get("archived").Bool() {
				looseArchived++
			} else {
				loose = append(loose, s.row(in))
			}
		}
		if in.Raw.Get("pinned").Bool() && !in.Raw.Get("archived").Bool() &&
			(in.Project == "" || listedPaths[in.Project]) {
			pinned = append(pinned, s.row(in))
		}
	}
	sort.SliceStable(loose, func(i, j int) bool { return loose[i]["pinned"] == true && loose[j]["pinned"] != true })
	looseShown := loose
	if !everyLoose && len(looseShown) > MaxListed {
		looseShown = looseShown[:MaxListed]
	}
	noProject := map[string]any{"path": nil, "name": "No project", "missing": false, "sessions": looseShown,
		"count": len(loose), "archived": looseArchived}
	total := len(projects)
	if len(projects) > max(limit, 1) {
		projects = projects[:max(limit, 1)]
	}
	var cwdOut, trust, projectKey any
	sessions := looseShown
	if !none {
		cwdOut = cwd
		sessions = []map[string]any{}
		for _, p := range projects {
			if p["path"] == cwd {
				sessions = p["sessions"].([]map[string]any)
			}
		}
		if t, ok := session.Trust(cwd); ok {
			trust = t
		}
		projectKey = session.ProjectKey(cwd)
	}
	start := cwd
	if none || start == "" {
		start = s.Cwd
	}
	fresh, _ := session.NewConfig(start, true, nil)
	if fresh == nil {
		fresh = config.NewDoc()
	}
	efforts := session.ModelEfforts(fresh, "")
	if efforts == nil {
		efforts = []string{}
	}
	settings := config.LoadSettings()
	theme := settings.Get("web_theme").String()
	if theme == "" {
		theme = "dark"
	}
	thinking := settings.Get("show_thinking").String()
	if thinking == "" {
		thinking = "full"
	}
	connection := fresh.String("connection_id")
	if connection == "" {
		connection = "current"
	}
	userHome, _ := os.UserHomeDir()
	return map[string]any{"version": agent.Version, "message_modes": []string{"steer", "queue"},
		"cwd": cwdOut, "no_project": noProject, "home": userHome, "sessions": sessions,
		"model": jsonValue(fresh.Get("model")), "reasoning_effort": jsonValue(fresh.Get("reasoning_effort")),
		"models_scope": control.ModelsScope(fresh), "service": control.ServiceText(fresh, ""), "connection": connection,
		"projects": projects, "projects_total": total, "pinned": pinned,
		"trust": trust, "project": projectKey, "efforts": efforts,
		"default_efforts": []string{"minimal", "low", "medium", "high", "xhigh"},
		"theme":           theme, "show_thinking": thinking, "ready": s.ready(settings),
		"git": !none && session.GitRoot(cwd) != ""}
}

// ready reports whether a new session would have something to sign its requests with.
func (s *Server) ready(settings *config.Doc) bool {
	if settings.Get("gateway").Exists() && settings.Get("gateway").Type != 0 && settings.Get("gateway").Raw != "null" {
		return true
	}
	cfg := config.NewDoc()
	for _, k := range []string{"provider", "api_base", "api_key_env", "auth"} {
		if v := settings.Get(k); v.Exists() && v.Type != 0 {
			_ = cfg.SetRaw(k, []byte(v.Raw))
		}
	}
	return session.CredentialsProblem(cfg) == ""
}

// listProject puts a folder on the sidebar's list of projects, or takes it off.
func (s *Server) listProject(raw any, listed bool) (string, error) {
	p, _ := raw.(string)
	if listed {
		f, err := s.folder(raw)
		if err != nil {
			return "", err
		}
		p = f
	}
	if p == "" {
		return "", apiErr(400, "Which folder?")
	}
	err := config.UpdateSettings(func(d *config.Doc) error {
		m, _ := jsonValue(d.Get("web_projects")).(map[string]any)
		var added, hidden []string
		for _, a := range stringsOf(m["added"]) {
			if a != p {
				added = append(added, a)
			}
		}
		for _, h := range stringsOf(m["hidden"]) {
			if h != p {
				hidden = append(hidden, h)
			}
		}
		if listed {
			added = append(added, p)
		} else {
			hidden = append(hidden, p)
		}
		if added == nil {
			added = []string{}
		}
		if hidden == nil {
			hidden = []string{}
		}
		return d.Set("web_projects", map[string]any{"added": added, "hidden": hidden})
	})
	return p, err
}

// search is the sessions whose name, project or conversation has q in it,
// newest first, with the line it is in.
func (s *Server) search(q string, limit int) []map[string]any {
	needle := strings.ToLower(strings.TrimSpace(q))
	hits := []map[string]any{}
	if needle == "" {
		return hits
	}
	for _, in := range session.All() {
		if !in.Interactive || in.Cwd == "" {
			continue
		}
		r := s.row(in)
		line := ""
		if !strings.Contains(strings.ToLower(in.Title), needle) &&
			!strings.Contains(strings.ToLower(r["project"].(string)), needle) {
			raw, err := os.ReadFile(filepath.Join(in.Path, "log", "journal.jsonl"))
			if err != nil || !strings.Contains(strings.ToLower(string(raw)), needle) {
				continue
			}
			line = saidLine(in.Path, needle)
			if line == "" {
				continue
			}
			at := foldIndex(line, needle)
			start := max(0, at-40)
			end := min(len(line), at+80)
			// keep whole characters
			for start > 0 && !utf8Start(line[start]) {
				start--
			}
			for end < len(line) && !utf8Start(line[end]) {
				end++
			}
			prefix := ""
			if at > 40 {
				prefix = "…"
			}
			line = prefix + line[start:end]
		}
		r["line"] = line
		hits = append(hits, r)
		if len(hits) >= limit {
			break
		}
	}
	return hits
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// foldIndex is the byte offset in s where needle (in lower case) starts when s
// is compared in lower case, or -1. The offset is in s itself: a letter's lower
// case can take more or fewer bytes than the letter.
func foldIndex(s, needle string) int {
	var lower strings.Builder
	var from []int // offset in s of each byte of lower
	for i, r := range s {
		n := lower.Len()
		lower.WriteRune(unicode.ToLower(r))
		for ; n < lower.Len(); n++ {
			from = append(from, i)
		}
	}
	k := strings.Index(lower.String(), needle)
	if k < 0 {
		return -1
	}
	return from[k]
}

// saidLine is the first line of the person's messages or the replies with needle in it.
func saidLine(dir, needle string) string {
	for _, ev := range control.History(dir) {
		t, _ := ev["type"].(string)
		if t != "user" && t != "assistant" {
			continue
		}
		text, _ := ev["text"].(string)
		for _, ln := range strings.Split(text, "\n") {
			if strings.Contains(strings.ToLower(ln), needle) {
				return strings.TrimSpace(ln)
			}
		}
	}
	return ""
}

// foundProjects is the sidebar's projects whose name has q in it.
func (s *Server) foundProjects(q, cwd string, none bool) []map[string]any {
	needle := strings.ToLower(strings.TrimSpace(q))
	out := []map[string]any{}
	if needle == "" {
		return out
	}
	for _, p := range s.projects(cwd, none, 1<<30, nil, nil) {
		if strings.Contains(strings.ToLower(p["name"].(string)), needle) && p["missing"] != true {
			out = append(out, map[string]any{"path": p["path"], "name": p["name"], "count": p["count"]})
			if len(out) == 10 {
				break
			}
		}
	}
	return out
}

// archivedRows is a project's archived sessions ("" with none: No project's).
func (s *Server) archivedRows(project string, none bool) []map[string]any {
	hits := []map[string]any{}
	for _, in := range session.All() {
		if !in.Raw.Get("archived").Bool() || !in.Interactive {
			continue
		}
		if (none && in.Project == "") || (!none && in.Project != "" && in.Project == project) {
			hits = append(hits, s.row(in))
		}
	}
	return hits
}

// files is the paths in cwd that match what was typed after an @, best first.
func files(cwd, q string) []string {
	var names []string
	ok := false
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = cwd
	if out, err := cmd.Output(); err == nil {
		ok = true
		for _, n := range bytes.Split(out, []byte{0}) {
			if len(n) > 0 {
				names = append(names, string(n))
			}
		}
	}
	if !ok {
		names = nil
		_ = filepath.WalkDir(cwd, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != cwd && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" ||
					d.Name() == "__pycache__") {
					return filepath.SkipDir
				}
				if len(names) > FilesMax {
					return filepath.SkipAll
				}
				return nil
			}
			rel, _ := filepath.Rel(cwd, p)
			names = append(names, rel)
			return nil
		})
	}
	if len(names) > FilesMax {
		names = names[:FilesMax]
	}
	q = strings.ToLower(q)
	hits := []string{}
	for _, n := range names {
		if strings.Contains(strings.ToLower(n), q) {
			hits = append(hits, n)
		}
	}
	base := func(n string) string { return strings.ToLower(filepath.Base(filepath.FromSlash(n))) }
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		ka := [2]bool{!strings.Contains(base(a), q), !strings.HasPrefix(base(a), q)}
		kb := [2]bool{!strings.Contains(base(b), q), !strings.HasPrefix(base(b), q)}
		if ka != kb {
			return !ka[0] && kb[0] || ka[0] == kb[0] && !ka[1] && kb[1]
		}
		return len(a) < len(b)
	})
	if len(hits) > 30 {
		hits = hits[:30]
	}
	return hits
}
