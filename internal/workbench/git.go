package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/home"
)

var gitArgs = []string{"git", "-c", "core.fsmonitor=false", "-c", "credential.interactive=false"}

// runCmd runs args in cwd without a terminal and returns its standard output
// (at most 1 000 000 characters). A failure is a 409 with the end of its output.
func runCmd(cwd string, args []string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = cwd
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		panic(Fail(409, "The operation timed out. Check the terminal before trying it again."))
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		panic(Fail(409, "Could not start %s. Is it installed?", args[0]))
	}
	out := strings.ToValidUTF8(stdout.String(), "�")
	if err != nil {
		msg := strings.ToValidUTF8(stderr.String(), "�")
		if msg == "" {
			msg = out
		}
		if msg == "" {
			msg = "The operation failed."
		}
		panic(Fail(409, "%s", lastRunes(msg, 4000)))
	}
	return firstRunes(out, 1_000_000)
}

func lastRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[len(r)-n:])
}

func firstRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func git(cwd string, args ...string) string {
	return runCmd(cwd, append(append([]string{}, gitArgs...), args...), 20*time.Second)
}

func gitLong(cwd string, args ...string) string {
	return runCmd(cwd, append(append([]string{}, gitArgs...), args...), 120*time.Second)
}

// try runs git and returns "" on a refusal.
func try(cwd string, args ...string) (out string) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(*Error); !ok {
				panic(p)
			}
			out = ""
		}
	}()
	return strings.TrimSpace(git(cwd, args...))
}

func gitRoot(cwd string) string {
	return resolve(strings.TrimSpace(git(cwd, "rev-parse", "--show-toplevel")))
}

func lines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return []string{}
	}
	out := strings.Split(s, "\n")
	for i := range out {
		out[i] = strings.TrimSuffix(out[i], "\r")
	}
	return out
}

func gitStatus(cwd string) map[string]any {
	root := gitRoot(cwd)
	fields := strings.Split(git(root, "status", "--porcelain=v1", "-z", "--untracked-files=normal"), "\x00")
	rows := []any{}
	for len(fields) > 0 {
		row := fields[0]
		fields = fields[1:]
		if len(row) < 4 {
			continue
		}
		var from any
		if strings.ContainsAny(row[:2], "RC") && len(fields) > 0 {
			from = fields[0]
			fields = fields[1:]
		}
		rows = append(rows, map[string]any{"index": row[:1], "worktree": row[1:2], "path": row[3:], "from": from})
	}
	branch := strings.TrimSpace(git(root, "branch", "--show-current"))
	branches := lines(git(root, "for-each-ref", "--format=%(refname:short)", "refs/heads"))
	worktrees := []any{}
	for _, block := range strings.Split(strings.TrimSpace(strings.ReplaceAll(git(root, "worktree", "list", "--porcelain"), "\r\n", "\n")), "\n\n") {
		entry := map[string]any{}
		for _, line := range strings.Split(block, "\n") {
			k, v, _ := strings.Cut(line, " ")
			entry[k] = v
		}
		if s, _ := entry["worktree"].(string); s != "" {
			worktrees = append(worktrees, entry)
		}
	}
	log := ""
	if len(branches) > 0 {
		log = git(root, "log", "-30", "--format=%h%x09%an%x09%ar%x09%s")
	}
	upstream := try(root, "rev-parse", "--abbrev-ref", "@{upstream}")
	ahead, behind := 0, 0
	if upstream != "" {
		if c := strings.Fields(try(root, "rev-list", "--left-right", "--count", "HEAD...@{upstream}")); len(c) == 2 {
			ahead, _ = strconv.Atoi(c[0])
			behind, _ = strconv.Atoi(c[1])
		}
	}
	return map[string]any{"root": root, "branch": branch, "branches": branches, "files": rows, "log": log,
		"upstream": upstream, "ahead": ahead, "behind": behind, "worktrees": worktrees,
		"remotes": lines(git(root, "remote")), "stashes": lines(git(root, "stash", "list"))}
}

var commitID = regexp.MustCompile(`^[a-fA-F0-9]{4,64}$`)

func gitCommit(cwd string, data map[string]any) any {
	rev := str(data, "commit")
	require(commitID.MatchString(rev), "Invalid commit ID.")
	patch := git(gitRoot(cwd), "show", "--no-ext-diff", "--no-textconv", "--no-color", rev, "--")
	return map[string]any{"patch": firstRunes(patch, 400_000), "cut": utf8.RuneCountInString(patch) > 400_000}
}

func relSlash(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(rel)
}

func gitDiff(cwd string, data map[string]any) any {
	root := gitRoot(cwd)
	path := relSlash(root, inside(root, orDot(str(data, "path")), false))
	var patch string
	if str(data, "untracked") == "1" {
		file := inside(root, path, true)
		st, err := os.Stat(file)
		require(err == nil && !st.IsDir() && st.Size() <= 1_000_000, "This file is too large to show as a diff.")
		raw, err := os.ReadFile(file)
		must(err)
		if utf8.Valid(raw) {
			ls := strings.Split(strings.ReplaceAll(strings.TrimRight(string(raw), "\n"), "\r\n", "\n"), "\n")
			if len(raw) == 0 {
				ls = nil
			}
			for i := range ls {
				ls[i] = "+" + ls[i]
			}
			patch = strings.Join(ls, "\n")
		} else {
			patch = "Binary file. Open the file preview instead."
		}
	} else {
		args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color"}
		if str(data, "staged") == "1" {
			args = append(args, "--cached")
		}
		patch = git(root, append(args, "--", path)...)
	}
	return map[string]any{"patch": firstRunes(patch, 400_000), "cut": utf8.RuneCountInString(patch) > 400_000, "path": path}
}

// endpoint checks an http(s) URL without credentials, query or fragment;
// plain HTTP only on loopback.
func endpoint(value string) string {
	u, err := url.Parse(value)
	require(err == nil, "Invalid endpoint URL.")
	require((u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !strings.Contains(value, "?") && u.Fragment == "" && !strings.Contains(value, "#"),
		"Use an http(s) endpoint without credentials, query parameters or fragments.")
	h := u.Hostname()
	require(u.Scheme == "https" || h == "127.0.0.1" || h == "localhost" || h == "::1",
		"Remote endpoints must use HTTPS. HTTP is allowed only on loopback.")
	return strings.TrimRight(value, "/")
}

var (
	remoteName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	sshRemote  = regexp.MustCompile(`^[A-Za-z0-9_.-]+@[A-Za-z0-9_.-]+:[A-Za-z0-9_./-]+$`)
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)
)

func stringList(v any) []string {
	if v == nil {
		return nil
	}
	items, ok := v.([]any)
	require(ok, "Invalid paths.")
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, ok := it.(string)
		require(ok, "Invalid paths.")
		out = append(out, s)
	}
	return out
}

func (w *Workbench) gitAction(cwd string, data map[string]any) any {
	w.idleFolder(cwd, false)
	root := gitRoot(cwd)
	op := str(data, "action")
	var paths []string
	for _, p := range stringList(data["paths"]) {
		paths = append(paths, relSlash(root, inside(root, p, false)))
	}
	ref := ""
	if truthy(data["branch"]) {
		ref = fmt.Sprint(data["branch"])
	}
	confirmed := data["confirm"] == true
	var out string
	switch op {
	case "stage", "unstage", "discard":
		require(len(paths) > 0, "Select at least one file.")
		switch op {
		case "stage":
			out = git(root, append([]string{"add", "--"}, paths...)...)
		case "unstage":
			if try(root, "rev-parse", "--verify", "HEAD") != "" {
				out = git(root, append([]string{"restore", "--staged", "--"}, paths...)...)
			} else {
				out = git(root, append([]string{"rm", "--cached", "--"}, paths...)...)
			}
		default:
			require(confirmed, "Confirm discarding these unstaged changes.")
			out = git(root, append([]string{"restore", "--worktree", "--"}, paths...)...)
		}
	case "commit-all", "commit-push", "push-auto", "create-pr", "merge-back":
		require(op == "commit-all" || confirmed, "Confirm the push.")
		if op == "commit-all" || op == "commit-push" {
			out = commitAll(root, data["message"])
		}
		if op == "commit-push" || op == "push-auto" {
			out += push(root)
		}
		if op == "create-pr" {
			if m, ok := data["message"].(string); ok && strings.TrimSpace(m) != "" {
				out = commitAll(root, m)
			}
			res := createPR(root, str(data, "title"), str(data, "body"))
			res["commit"] = out
			return res
		}
		if op == "merge-back" {
			return mergeBack(root)
		}
	case "commit":
		msg, ok := data["message"].(string)
		require(ok && strings.TrimSpace(msg) != "", "Write a commit message.")
		out = gitLong(root, "commit", "-m", firstRunes(msg, 10000))
	case "remote-add", "remote-remove":
		name := str(data, "name")
		require(remoteName.MatchString(name), "Choose a valid remote name.")
		require(confirmed, "Confirm the remote configuration change.")
		if op == "remote-add" {
			u := str(data, "url")
			require(strings.HasPrefix(u, "https://") || sshRemote.MatchString(u),
				"Use an HTTPS or user@host:repository Git URL.")
			if strings.HasPrefix(u, "https://") {
				endpoint(u)
			}
			out = git(root, "remote", "add", name, u)
		} else {
			out = git(root, "remote", "remove", name)
		}
	case "branch-delete":
		git(root, "check-ref-format", "--branch", ref)
		require(confirmed && !strings.HasPrefix(ref, "-"), "Confirm deleting the merged branch.")
		out = git(root, "branch", "--delete", "--", ref)
	case "fetch", "pull", "push":
		require(confirmed, "Confirm the remote operation.")
		var extra []string
		if op == "pull" {
			extra = []string{"--ff-only"}
		}
		if op == "push" && truthy(data["upstream"]) {
			remote := fmt.Sprint(data["upstream"])
			require(contains(lines(git(root, "remote")), remote), "Choose a configured remote.")
			branch := strings.TrimSpace(git(root, "branch", "--show-current"))
			require(branch != "", "Switch to a branch before setting its upstream.")
			extra = []string{"--set-upstream", remote, branch}
		}
		out = gitLong(root, append([]string{op}, extra...)...)
	case "switch", "branch", "merge", "worktree-add":
		git(root, "check-ref-format", "--branch", ref)
		require(!strings.HasPrefix(ref, "-"), "Invalid branch.")
		switch op {
		case "worktree-add":
			parent := ""
			if w.opt.Host != nil {
				var err error
				parent, err = w.opt.Host.WorktreeParent()
				hostErr(err)
			}
			if parent == "" {
				parent = home.WorktreesPath()
			}
			must(os.MkdirAll(parent, 0o700))
			name := unsafeName.ReplaceAllString(ref, "-")
			if len(name) > 60 {
				name = name[:60]
			}
			target := filepath.Join(parent, name+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
			out = git(root, "worktree", "add", "-b", ref, target)
			if w.opt.Host != nil {
				w.opt.Host.ListProject(target)
			}
			return map[string]any{"output": out, "path": target}
		case "switch":
			out = gitLong(root, "switch", ref)
		case "branch":
			out = gitLong(root, "switch", "-c", ref)
		default:
			out = gitLong(root, "merge", "--no-edit", ref)
		}
	case "worktree-remove":
		raw, ok := data["path"].(string)
		require(ok, "Select a worktree.")
		target := resolve(raw)
		known := false
		for _, wt := range gitStatus(root)["worktrees"].([]any) {
			if samePath(resolve(wt.(map[string]any)["worktree"].(string)), target) {
				known = true
			}
		}
		require(known, "Unknown worktree.")
		require(!samePath(target, root), "Cannot remove the current worktree.")
		require(confirmed, "Confirm removing the clean worktree.")
		w.idleFolder(target, true)
		out = git(root, "worktree", "remove", "--", target)
	case "stash":
		out = git(root, "stash", "push", "-u")
	case "stash-pop":
		out = git(root, "stash", "pop")
	default:
		panic(Fail(400, "Unknown Git operation."))
	}
	return map[string]any{"output": out}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// InRelatedWorktree reports whether path lies in another live, registered
// worktree of cwd's repository (not a bare, prunable or replaced one).
func InRelatedWorktree(cwd, path string) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			if _, isErr := p.(*Error); !isErr {
				panic(p)
			}
			ok = false
		}
	}()
	quick := func(dir string, args ...string) string {
		return runCmd(dir, append(append([]string{}, gitArgs...), args...), 2*time.Second)
	}
	identity := func(folder string) (string, string, bool) {
		ls := lines(quick(folder, "rev-parse", "--show-toplevel", "--git-common-dir"))
		if len(ls) != 2 || ls[0] == "" || ls[1] == "" {
			return "", "", false
		}
		abs := func(p string) string {
			if !filepath.IsAbs(p) {
				p = filepath.Join(folder, p)
			}
			return resolve(p)
		}
		return abs(ls[0]), abs(ls[1]), true
	}
	path = resolve(path)
	listing := quick(cwd, "worktree", "list", "--porcelain", "-z")
	if !strings.HasSuffix(listing, "\x00\x00") {
		return false
	}
	for _, block := range strings.Split(listing, "\x00\x00") {
		fields := map[string]string{}
		for _, f := range strings.Split(block, "\x00") {
			k, v, _ := strings.Cut(f, " ")
			fields[k] = v
		}
		raw := fields["worktree"]
		_, bare := fields["bare"]
		_, prunable := fields["prunable"]
		if raw == "" || bare || prunable {
			continue
		}
		root := resolve(raw)
		if samePath(root, path) || !within(root, path) {
			continue
		}
		top, common, ok := identity(cwd)
		if !ok || samePath(root, top) {
			continue
		}
		t2, c2, ok := identity(root)
		return ok && samePath(t2, root) && samePath(c2, common)
	}
	return false
}

// InDraft is the answer of the git panel in a session whose workspace is a
// Virtual Git draft (session config "workspace": "vg").
const InDraft = "The git panel is off in a Virtual Git draft: the folder is not a git repository, and the draft " +
	"is handed in with vg task submit."

// requireGit refuses git actions in a Virtual Git draft session, so that no
// git command runs in the draft.
func requireGit(s Session) {
	if s.Dir == "" {
		return
	}
	raw, err := home.ReadFile(filepath.Join(s.Dir, "config.json"))
	if err != nil {
		return
	}
	var c struct {
		Workspace string `json:"workspace"`
	}
	if json.Unmarshal(raw, &c) == nil && strings.EqualFold(strings.TrimSpace(c.Workspace), "vg") {
		panic(Fail(http.StatusConflict, "%s", InDraft))
	}
}
