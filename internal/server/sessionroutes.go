package server

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/export"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/workbench"
)

const (
	// DownloadMax is the largest file served for download.
	DownloadMax = 100_000_000
	// TextPreviewMax is the largest text file previewed.
	TextPreviewMax = 2_000_000
	// ImageFileMax is the largest image a reply may show from disk.
	ImageFileMax = 20_000_000
)

func extSet(list ...string) map[string]bool {
	m := map[string]bool{}
	for _, e := range list {
		m[e] = true
	}
	return m
}

var (
	htmlFiles    = extSet(".html", ".htm", ".xhtml")
	previewFiles = extSet(".pdf", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".tif", ".tiff", ".bmp", ".heic")
	openFiles    = union(previewFiles, extSet(".txt", ".md", ".csv", ".tsv", ".json", ".log", ".rtf", ".docx",
		".xlsx", ".pptx", ".odt", ".ods", ".odp", ".svg"))
	editorFiles = union(htmlFiles, extSet(".txt", ".md", ".markdown", ".json", ".jsonl", ".log", ".csv", ".tsv",
		".yaml", ".yml", ".toml", ".ini", ".cfg", ".xml", ".svg", ".css", ".scss", ".less", ".js", ".mjs", ".cjs",
		".jsx", ".ts", ".tsx", ".py", ".pyi", ".rb", ".go", ".rs", ".java", ".c", ".h", ".cpp", ".hpp", ".cs",
		".swift", ".kt", ".sh", ".bash", ".zsh", ".sql", ".r", ".vue", ".svelte"))
	checkpoint = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	scheme     = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
	drive      = regexp.MustCompile(`^[a-zA-Z]:[/\\]`)
	slashDrive = regexp.MustCompile(`^/[a-zA-Z]:/`)
)

func union(a, b map[string]bool) map[string]bool {
	m := map[string]bool{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return m
}

func hasControl(s string) bool { return strings.ContainsFunc(s, func(r rune) bool { return r < 32 }) }

func within(root, p string) bool {
	if samePath(root, p) {
		return true
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// roots are the folders a reply may point into: the working folder, the
// session's own and the temporary directories.
func roots(c *control.Session) (string, []string) {
	wd := workdir(c)
	return wd, []string{wd, resolveDir(c.Dir), resolveDir(os.TempDir()), resolveDir("/tmp")}
}

func reachable(c *control.Session, p string) bool {
	wd, rs := roots(c)
	for _, r := range rs {
		if within(r, p) {
			return true
		}
	}
	return workbench.InRelatedWorktree(wd, p)
}

// linkedFile is a file a reply links to, when it is one the session may show.
func linkedFile(c *control.Session, raw string) (string, error) {
	bad := apiErr(http.StatusBadRequest, "That is not a local file path.")
	if raw == "" || hasControl(raw) {
		return "", bad
	}
	if strings.HasPrefix(strings.ToLower(raw), "file:") {
		u, err := url.Parse(raw)
		if err != nil || (u.Host != "" && u.Host != "localhost") || !strings.HasPrefix(u.Path, "/") {
			return "", bad
		}
		raw = u.EscapedPath()
		if runtime.GOOS == "windows" && slashDrive.MatchString(raw) {
			raw = raw[1:]
		}
	} else if scheme.MatchString(raw) && !(runtime.GOOS == "windows" && drive.MatchString(raw)) {
		return "", bad
	}
	if un, err := url.PathUnescape(raw); err == nil {
		raw = un
	}
	if strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, `\`) || hasControl(raw) {
		return "", bad
	}
	wd, _ := roots(c)
	p := expandUser(raw)
	if network(p) {
		return "", bad
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(wd, p)
	}
	p = resolveDir(p)
	if !reachable(c, p) {
		return "", apiErr(http.StatusNotFound, "This file is outside the session's working directory, its Git "+
			"worktrees, and the session or temporary directories.")
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return "", apiErr(http.StatusNotFound, "This file no longer exists, or is not a regular file.")
	}
	return p, nil
}

// network reports a path on another host (\\host\share on Windows, with either
// slash); looking it up would open a connection to the host.
func network(p string) bool { return len(filepath.VolumeName(p)) > 2 }

func ext(p string) string { return strings.ToLower(filepath.Ext(p)) }

func executable(p string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.Mode()&0o111 != 0
}

func linkedFileInfo(p string) map[string]any {
	canOpen := openFiles[ext(p)] && !executable(p)
	reveal := "Show in folder"
	if runtime.GOOS == "darwin" {
		reveal = "Show in Finder"
	}
	name := filepath.Base(p)
	return map[string]any{"path": p, "name": name, "can_open": canOpen, "can_browse": htmlFiles[ext(p)],
		"can_edit":    editorFiles[ext(p)] || name == "Makefile" || name == "Dockerfile",
		"can_preview": canOpen && runtime.GOOS == "darwin" && previewFiles[ext(p)], "reveal_label": reveal}
}

func withFile(status int, msg string, info map[string]any) *APIError {
	return &APIError{Status: status, Msg: msg, Extra: map[string]any{"file": info}}
}

func merge(a map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

// filePreview is a file's contents for the page to show: data only.
func filePreview(p string) (map[string]any, error) {
	info := linkedFileInfo(p)
	e := ext(p)
	image := e == ".png" || e == ".jpg" || e == ".jpeg" || e == ".gif" || e == ".webp"
	switch e {
	case ".docx", ".xlsx", ".pptx", ".odt", ".ods", ".odp", ".zip":
		return nil, withFile(415, "This document type has no inline preview. Download it or open it with an app instead.", info)
	case ".pdf":
		st, err := os.Stat(p)
		if err != nil {
			return nil, apiErr(404, "This file could not be found or read.")
		}
		if st.Size() > 30_000_000 {
			return nil, withFile(413, "PDF preview is limited to 30 MB. Use Download or Open in app.", info)
		}
		head := make([]byte, 5)
		f, err := os.Open(p)
		if err == nil {
			_, _ = f.Read(head)
			f.Close()
		}
		if !bytes.HasPrefix(head, []byte("%PDF-")) {
			return nil, withFile(415, "This file does not look like a PDF.", info)
		}
		return merge(info, "kind", "pdf", "size", st.Size()), nil
	}
	limit := int64(TextPreviewMax)
	if image {
		limit = ImageMax
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, apiErr(404, "This file could not be found or read.")
	}
	if st.Size() > limit {
		return nil, withFile(413, fmt.Sprintf("This file is too large to preview (limit %d MB). "+
			"Download it or open it with an app instead.", limit/1_000_000), info)
	}
	if image {
		return merge(info, "kind", "image", "size", st.Size()), nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, apiErr(404, "This file could not be found or read.")
	}
	if int64(len(data)) > limit {
		return nil, withFile(413, "This file grew beyond the preview limit. Download it instead.", info)
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return r < 32 && !strings.ContainsRune("\n\r\t\f", r)
	}) {
		return nil, withFile(415, "This is a binary file or not UTF-8 text. Download it or open it with an app instead.", info)
	}
	if e == ".csv" || e == ".tsv" {
		r := csv.NewReader(strings.NewReader(text))
		if e == ".tsv" {
			r.Comma = '\t'
		}
		r.FieldsPerRecord = -1
		r.LazyQuotes = true
		rows := [][]string{}
		for {
			row, err := r.Read()
			if err != nil {
				if err.Error() == "EOF" {
					break
				}
				return nil, withFile(415, "The CSV could not be parsed.", info)
			}
			if len(row) > 100 {
				row = row[:100]
			}
			rows = append(rows, row)
			if len(rows) > 1000 {
				break
			}
		}
		cut := len(rows) > 1000
		if cut {
			rows = rows[:1000]
		}
		return merge(info, "kind", "csv", "size", len(data), "rows", rows, "cut", cut), nil
	}
	kind := "text"
	if info["can_browse"] == true {
		kind = "html"
	}
	return merge(info, "kind", kind, "size", len(data), "text", text), nil
}

// fileAction opens, reveals or edits a linked file with the system's programs.
func fileAction(p, action, browserURL, editor string) error {
	info := linkedFileInfo(p)
	switch action {
	case "open", "reveal", "preview", "browser", "editor":
	default:
		return apiErr(400, "Unknown file action.")
	}
	if action == "open" && info["can_open"] != true {
		return apiErr(415, "This type of file is not opened automatically. Use Show in folder or Download instead.")
	}
	if action == "preview" && info["can_preview"] != true {
		return apiErr(415, "Preview is available for PDFs and images on macOS.")
	}
	if action == "browser" && (info["can_browse"] != true || browserURL == "") {
		return apiErr(415, "Open in browser is available for HTML pages.")
	}
	apps := map[string]string{"code": "Visual Studio Code", "cursor": "Cursor", "windsurf": "Windsurf", "zed": "Zed"}
	if action == "editor" && (info["can_edit"] != true || apps[editor] == "") {
		return apiErr(415, "Choose a supported editor and a text or code file.")
	}
	target := p
	if action == "browser" {
		target = browserURL
	}
	var args []string
	switch {
	case action == "editor" && runtime.GOOS == "darwin":
		args = []string{"/usr/bin/open", "-a", apps[editor], p}
	case action == "editor":
		args = []string{editor, p}
	case runtime.GOOS == "darwin":
		args = []string{"/usr/bin/open"}
		if action == "reveal" {
			args = append(args, "-R")
		} else if action == "preview" {
			args = append(args, "-a", "Preview")
		}
		args = append(args, target)
	case runtime.GOOS == "windows" && (action == "open" || action == "browser"):
		args = []string{"rundll32", "url.dll,FileProtocolHandler", target}
	case runtime.GOOS == "windows":
		args = []string{"explorer.exe", "/select,", p}
	default:
		if action == "reveal" {
			target = filepath.Dir(p)
		}
		args = []string{"xdg-open", target}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && !(runtime.GOOS == "windows" && args[0] == "explorer.exe") {
		return apiErr(409, "The system could not open this file. Check that a suitable application is installed.")
	}
	if err != nil && !errors.As(err, &exit) {
		return apiErr(409, "The system could not open this file. Use Download or Copy path instead.")
	}
	return nil
}

// imageFile is an image a reply shows from disk.
func imageFile(c *control.Session, raw string) ([]byte, string, error) {
	wd, _ := roots(c)
	p := expandUser(strings.TrimPrefix(raw, "file://"))
	if network(p) {
		return nil, "", apiErr(http.StatusBadRequest, "That is not a local file path.")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(wd, p)
	}
	p = resolveDir(p)
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || !reachable(c, p) {
		return nil, "", apiErr(404, "No such image here.")
	}
	if st.Size() > ImageFileMax {
		return nil, "", apiErr(413, "The image is too large to show.")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, "", apiErr(404, "No such image here.")
	}
	kind := ""
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		kind = "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		kind = "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		kind = "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		kind = "image/webp"
	}
	if kind == "" {
		return nil, "", apiErr(404, "That is not an image.")
	}
	return data, kind, nil
}

func (s *Server) sessionGet(w http.ResponseWriter, sid, action string, query map[string]any) error {
	c, err := s.Session(sid)
	if err != nil {
		return err
	}
	q := func(k string) string { v, _ := query[k].(string); return v }
	switch action {
	case "models":
		out, err := modelsFor(c.Config())
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, out)
	case "export":
		exportReply(w, c, q("format") == "md")
	case "pdf":
		return pdfReply(w, c, q("path"))
	case "file":
		data, kind, err := imageFile(c, q("path"))
		if err != nil {
			return err
		}
		reply(w, 200, data, kind, nil)
	case "file-info", "file-preview", "download":
		p, err := linkedFile(c, q("path"))
		if err != nil {
			return err
		}
		switch action {
		case "file-info":
			writeJSON(w, 200, linkedFileInfo(p))
		case "file-preview":
			info, err := filePreview(p)
			if err != nil {
				return err
			}
			if info["kind"] == "html" && s.HTMLPreview != nil {
				info["preview_url"] = s.HTMLPreview(p)
			}
			writeJSON(w, 200, info)
		default:
			st, err := os.Stat(p)
			if err != nil {
				return apiErr(404, "This file could not be found or read.")
			}
			if st.Size() > DownloadMax {
				return apiErr(413, "This file is too large to download here. Use Show in folder instead.")
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return apiErr(404, "This file could not be found or read.")
			}
			reply(w, 200, data, "application/octet-stream", map[string]string{
				"Content-Disposition": "attachment; filename=download; filename*=UTF-8''" +
					strings.ReplaceAll(url.PathEscape(filepath.Base(p)), "+", "%2B"),
				"Content-Security-Policy": "sandbox; default-src 'none'; frame-ancestors 'none'"})
		}
	case "changes":
		for _, k := range []string{"commit", "to"} {
			if v := q(k); v != "" && !checkpoint.MatchString(v) {
				return apiErr(400, "That is not a checkpoint.")
			}
		}
		out, err := c.Changes(q("commit"), q("to"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, out)
	case "rewind-preview":
		n := -1
		if v, ok := digits(q("n")); ok {
			n = int(v)
		}
		out, err := c.RewindPreview(n)
		if err != nil {
			return err
		}
		if s.idleFolder(workdir(c)) != nil {
			out = control.Event{"files": []any{}, "off": "Another conversation is working in this folder. " +
				"Only the conversation will be undone."}
		}
		writeJSON(w, 200, out)
	case "context":
		out, err := c.Context()
		if err != nil {
			return err
		}
		writeJSON(w, 200, out)
	default:
		return apiErr(http.StatusNotFound, "Not found.")
	}
	return nil
}

func intArg(v any, def int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		if n, ok := digits(x); ok {
			return int(n)
		}
	case fmt.Stringer:
		var n int
		if _, err := fmt.Sscan(x.String(), &n); err == nil {
			return n
		}
	}
	return def
}

// sessionMore is the per-session POST actions beyond sending and flags.
func (s *Server) sessionMore(c *control.Session, sid, action string, data map[string]any) (any, bool, error) {
	idleHere := func() error { return s.idleFolder(workdir(c)) }
	switch action {
	case "file-action":
		p, err := linkedFile(c, str(data, "path"))
		if err != nil {
			return nil, true, err
		}
		act := str(data, "action")
		u := ""
		if act == "browser" && htmlFiles[ext(p)] && s.HTMLPreview != nil {
			u = s.HTMLPreview(p)
		}
		editor := "code"
		if e, ok := data["editor"].(string); ok {
			editor = e
		}
		if err := fileAction(p, act, u, editor); err != nil {
			return nil, true, err
		}
		return map[string]any{"ok": true}, true, nil
	case "revert-files":
		paths := stringsOf(data["paths"])
		list, _ := data["paths"].([]any)
		if len(paths) == 0 || len(paths) != len(list) {
			return nil, true, apiErr(400, "Choose the files to put back.")
		}
		out, err := c.RevertFiles(paths)
		return out, true, err
	case "put-back", "undo":
		if err := idleHere(); err != nil {
			return nil, true, err
		}
		var out control.Event
		var err error
		if action == "undo" {
			out, err = c.Undo()
		} else {
			out, err = c.PutBack()
		}
		if err != nil {
			return nil, true, err
		}
		out["state"] = c.State()
		return out, true, nil
	case "rewind":
		if c.Busy() {
			return nil, true, &control.Error{Msg: "This waits until the model is done."}
		}
		what := str(data, "what")
		if what == "code" || what == "both" {
			if idleHere() != nil {
				return nil, true, &APIError{Status: 409, Code: "folder_busy", Msg: "Another conversation is working in " +
					"this folder. Uncheck ‘Revert file changes’ to undo the conversation only, or stop that " +
					"conversation first."}
			}
		}
		n := intArg(data["n"], -1)
		var pics any = []any{}
		for _, e := range control.History(c.Dir) {
			if e["type"] == "user" && intArg(e["n"], -2) == n {
				if p, ok := e["pictures"]; ok && p != nil {
					pics = p
				}
				break
			}
		}
		done, err := c.Rewind(n, what, data["force"] == true)
		if err != nil {
			return nil, true, err
		}
		if done["conversation"] != true {
			pics = []any{}
		}
		done["pictures"] = pics
		done["state"] = c.State()
		done["history"] = control.History(c.Dir)
		return done, true, nil
	case "branch":
		d, err := c.Branch(intArg(data["n"], -1))
		if err != nil {
			return nil, true, err
		}
		return map[string]any{"id": filepath.Base(d)}, true, nil
	case "shell":
		out, err := c.Shell(str(data, "command"), data["share"] != false)
		return out, true, err
	case "suggestion":
		return c.Suggest(str(data, "turn"), data["cancel"] == true), true, nil
	case "config":
		if err := c.Configure(fmt.Sprint(data["key"]), plain(data["value"])); err != nil {
			return nil, true, err
		}
		return map[string]any{"state": c.State()}, true, nil
	}
	return nil, false, nil
}

// plain turns JSON numbers back into float64 or int64 values.
func plain(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = plain(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = plain(e)
		}
		return out
	}
	if n, ok := whole(v); ok {
		return n
	}
	if f, ok := number(v); ok {
		return f
	}
	return v
}

// newWorktree makes a worktree of project's repository on a new branch (from
// base, else from what is checked out) under the home's worktrees folder, or
// under the folder under when it is not "".
func newWorktree(project string, branch any, base, under string) (string, error) {
	name, _ := branch.(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return "", benchFail(400, "Name the branch.")
	}
	if strings.HasPrefix(name, "-") || len([]rune(name)) > 200 {
		return "", benchFail(400, "Invalid branch name.")
	}
	root := session.GitRoot(project)
	if root == "" {
		return "", benchFail(400, "This folder is not in a Git repository.")
	}
	if _, err := runGit(root, 20*time.Second, "check-ref-format", "--branch", name); err != nil {
		return "", err
	}
	heads, _ := runGit(root, 20*time.Second, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	for _, h := range strings.Split(strings.TrimSpace(heads), "\n") {
		if h == name {
			return "", benchFail(409, "A branch named "+name+" already exists. Choose another name.")
		}
	}
	if base != "" {
		if strings.HasPrefix(base, "-") {
			return "", benchFail(400, "Invalid base branch.")
		}
		if _, err := runGit(root, 20*time.Second, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
			return "", err
		}
	}
	unsafe := regexp.MustCompile(`[^A-Za-z0-9_.-]`)
	repo := unsafe.ReplaceAllString(filepath.Base(root), "-")
	if repo == "" {
		repo = "repository"
	}
	if under == "" {
		under = home.WorktreesPath()
	}
	parent := filepath.Join(under, repo)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	short := unsafe.ReplaceAllString(name, "-")
	if len(short) > 60 {
		short = short[:60]
	}
	target := filepath.Join(parent, fmt.Sprintf("%s-%06x", short, time.Now().UnixNano()%(1<<24)))
	args := []string{"worktree", "add", "-b", name, target}
	if base != "" {
		args = append(args, base)
	}
	if _, err := runGit(root, 120*time.Second, args...); err != nil {
		return "", err
	}
	return resolveDir(target), nil
}

func runGit(cwd string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "credential.interactive=false"}, args...)...)
	cmd.Dir = cwd
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", benchFail(409, "The operation timed out. Check the terminal before trying it again.")
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return "", benchFail(409, "Could not start git. Is it installed?")
		}
		msg := errb.String()
		if msg == "" {
			msg = out.String()
		}
		if msg == "" {
			msg = "The operation failed."
		}
		if len(msg) > 4000 {
			msg = msg[len(msg)-4000:]
		}
		return "", benchFail(409, msg)
	}
	return out.String(), nil
}

var (
	unfit    = regexp.MustCompile(`[\/:*?"<>|\x00-\x1f]+`)
	gaps     = regexp.MustCompile(`[\s.]+`)
	nonASCII = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// exportReply is the session as a page (or Markdown with format=md), named
// after its title.
func exportReply(w http.ResponseWriter, c *control.Session, md bool) {
	var body, ext, kind string
	if md {
		body, ext, kind = session.ExportMarkdown(c.Dir, 60), "md", "text/markdown; charset=utf-8"
	} else {
		body, ext, kind = export.HTML(c.Dir), "html", "text/html; charset=utf-8"
	}
	info, _ := session.ReadInfo(c.Dir)
	title := info.Raw.Get("title").String()
	title = strings.Trim(gaps.ReplaceAllString(unfit.ReplaceAllString(title, ""), "-"), "-_")
	if r := []rune(title); len(r) > 80 {
		title = string(r[:80])
	}
	id := filepath.Base(c.Dir)
	plain := strings.Trim(nonASCII.ReplaceAllString(title, ""), "-_")
	if plain == "" {
		plain = id
	}
	name := title
	if name == "" {
		name = id
	}
	wide := strings.ReplaceAll(url.PathEscape("freehand-"+name+"."+ext), "+", "%2B")
	reply(w, 200, []byte(body), kind, map[string]string{
		"Content-Disposition":     fmt.Sprintf(`attachment; filename="freehand-%s.%s"; filename*=UTF-8''%s`, plain, ext, wide),
		"Content-Security-Policy": "sandbox"})
}

// pdfReply serves a linked PDF for the page's viewer.
func pdfReply(w http.ResponseWriter, c *control.Session, raw string) error {
	p, err := linkedFile(c, raw)
	if err != nil {
		return err
	}
	info, err := filePreview(p)
	if err != nil {
		return err
	}
	if info["kind"] != "pdf" {
		return apiErr(415, "Not a PDF.")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return apiErr(404, "This file could not be found or read.")
	}
	if len(data) > 30_000_000 {
		return apiErr(413, "PDF is too large.")
	}
	reply(w, 200, data, "application/pdf", map[string]string{"Content-Disposition": "inline",
		"Content-Security-Policy": "sandbox; frame-ancestors 'self'"})
	return nil
}
