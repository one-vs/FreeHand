package workbench

import (
	"encoding/json"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Git actions of the page's header and composer: the one-click action
// (commit, push, open a pull request) and merging a worktree back.

var (
	scpRemote   = regexp.MustCompile(`^[\w.-]+@([\w.-]+):([\w./-]+?)(?:\.git)?/?$`)
	urlRemote   = regexp.MustCompile(`^(?:https|ssh)://(?:[^@/]+@)?([\w.-]+)(?::\d+)?/([\w./-]+?)(?:\.git)?/?$`)
	prCache     = map[[2]string]prEntry{}
	prCacheMu   sync.Mutex
	prCacheTime = 60 * time.Second
)

type prEntry struct {
	at time.Time
	pr map[string]any
}

// webURL is the web page of a GitHub-like remote, or "".
func webURL(remote string) string {
	remote = strings.TrimSpace(remote)
	m := scpRemote.FindStringSubmatch(remote)
	if m == nil {
		m = urlRemote.FindStringSubmatch(remote)
	}
	if m == nil {
		return ""
	}
	return "https://" + m[1] + "/" + m[2]
}

func defaultBranch(root, remote string) string {
	if remote != "" {
		if head := try(root, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD"); head != "" {
			if _, after, ok := strings.Cut(head, "/"); ok {
				return after
			}
			return head
		}
	}
	branches := lines(try(root, "for-each-ref", "--format=%(refname:short)", "refs/heads"))
	for _, b := range []string{"main", "master", "trunk"} {
		if contains(branches, b) {
			return b
		}
	}
	return ""
}

func hasGH() bool {
	_, err := exec.LookPath("gh")
	return err == nil
}

// pullRequest is the open or last pull request of branch through the GitHub
// CLI, cached for a minute.
func pullRequest(root, branch string) map[string]any {
	if branch == "" || !hasGH() {
		return nil
	}
	key := [2]string{root, branch}
	prCacheMu.Lock()
	if c, ok := prCache[key]; ok && time.Since(c.at) < prCacheTime {
		prCacheMu.Unlock()
		return c.pr
	}
	prCacheMu.Unlock()
	var found map[string]any
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(*Error); !ok {
					panic(p)
				}
			}
		}()
		out := runCmd(root, []string{"gh", "pr", "view", branch, "--json", "number,url,state,title"}, 8*time.Second)
		var data map[string]any
		if json.Unmarshal([]byte(out), &data) == nil && truthy(data["url"]) {
			found = map[string]any{}
			for _, k := range []string{"number", "url", "state", "title"} {
				found[k] = data[k]
			}
		}
	}()
	prCacheMu.Lock()
	prCache[key] = prEntry{time.Now(), found}
	prCacheMu.Unlock()
	return found
}

func forgetPullRequest(root, branch string) {
	prCacheMu.Lock()
	delete(prCache, [2]string{root, branch})
	prCacheMu.Unlock()
}

func mainWorktree(root string) string {
	first, _, _ := strings.Cut(try(root, "worktree", "list", "--porcelain"), "\n")
	first = strings.TrimSuffix(first, "\r")
	if p, ok := strings.CutPrefix(first, "worktree "); ok {
		return resolve(p)
	}
	return root
}

func gitSummary(cwd string, pr bool) (out map[string]any) {
	var root string
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(*Error); !ok {
					panic(p)
				}
			}
		}()
		root = gitRoot(cwd)
	}()
	if root == "" {
		return map[string]any{"repo": false}
	}
	branch := try(root, "branch", "--show-current")
	files := lines(git(root, "status", "--porcelain=v1", "--untracked-files=normal"))
	remotes := lines(try(root, "remote"))
	upstream := try(root, "rev-parse", "--abbrev-ref", "@{upstream}")
	ahead, behind := 0, 0
	if upstream != "" {
		if c := strings.Fields(try(root, "rev-list", "--left-right", "--count", "HEAD...@{upstream}")); len(c) == 2 {
			ahead, _ = strconv.Atoi(c[0])
			behind, _ = strconv.Atoi(c[1])
		}
	} else if branch != "" {
		ahead, _ = strconv.Atoi(try(root, "rev-list", "--count", "HEAD"))
	}
	remote := ""
	switch {
	case upstream != "":
		remote, _, _ = strings.Cut(upstream, "/")
	case contains(remotes, "origin"):
		remote = "origin"
	case len(remotes) > 0:
		remote = remotes[0]
	}
	base := defaultBranch(root, remote)
	main := mainWorktree(root)
	changed := []string{}
	for i, line := range files {
		if i >= 20 {
			break
		}
		name := line
		if len(name) > 3 {
			name = name[3:]
		}
		if i := strings.LastIndex(name, " -> "); i >= 0 {
			name = name[i+4:]
		}
		changed = append(changed, strings.Trim(name, `"`))
	}
	var web any
	if remote != "" {
		if u := webURL(try(root, "remote", "get-url", remote)); u != "" {
			web = u
		}
	}
	var prv any
	if pr && remote != "" && branch != "" && branch != base {
		if p := pullRequest(root, branch); p != nil {
			prv = p
		}
	}
	out = map[string]any{"repo": true, "root": root, "branch": branch, "changes": len(files), "upstream": upstream,
		"changed": changed, "ahead": ahead, "behind": behind, "remote": remote, "default": base, "web": web,
		"worktree": !samePath(main, root), "main": main, "gh": hasGH(),
		"branches": lines(try(root, "for-each-ref", "--sort=-committerdate", "--format=%(refname:short)", "refs/heads")),
		"pr":       prv}
	out["quick"] = quickAction(out)
	return out
}

// quickAction is the header's one button for the state of the branch.
func quickAction(s map[string]any) map[string]any {
	hint := func(label, why string) map[string]any {
		return map[string]any{"label": label, "action": nil, "hint": why}
	}
	act := func(label, action string) map[string]any {
		return map[string]any{"label": label, "action": action}
	}
	if s["repo"] != true {
		return hint("Commit", "This folder is not a Git repository.")
	}
	branch, _ := s["branch"].(string)
	if branch == "" {
		return hint("Commit", "Switch to a branch first (the repository is on a detached HEAD).")
	}
	openPR := false
	if p, ok := s["pr"].(map[string]any); ok {
		st, _ := p["state"].(string)
		openPR = strings.ToUpper(st) == "OPEN"
	}
	onDefault := branch == s["default"]
	remote := s["remote"] != ""
	behind, ahead := s["behind"].(int) > 0, s["ahead"].(int) > 0
	if s["changes"].(int) > 0 {
		if !remote || behind {
			return act("Commit", "commit")
		}
		if openPR || onDefault {
			return act("Commit & push", "commit-push")
		}
		return act("Commit, push & PR", "commit-push-pr")
	}
	if !remote {
		return hint("Commit", "Nothing to commit, and no remote to push to.")
	}
	if behind && ahead {
		return hint("Sync", "The branch and its upstream have diverged: pull or rebase in the terminal.")
	}
	if behind {
		return act("Pull", "pull")
	}
	if ahead {
		if openPR || onDefault {
			return act("Push", "push")
		}
		return act("Push & create PR", "push-pr")
	}
	if openPR {
		return act("View PR", "view-pr")
	}
	if !onDefault && s["upstream"] != "" {
		return act("Create PR", "pr")
	}
	return hint("Up to date", "Nothing to commit or push.")
}

func commitAll(root string, message any) string {
	m, ok := message.(string)
	require(ok && strings.TrimSpace(m) != "", "Write a commit message.")
	git(root, "add", "--all")
	return gitLong(root, "commit", "-m", firstRunes(m, 10000))
}

func push(root string) string {
	branch := try(root, "branch", "--show-current")
	require(branch != "", "Switch to a branch before pushing.")
	if try(root, "rev-parse", "--abbrev-ref", "@{upstream}") != "" {
		return gitLong(root, "push")
	}
	remotes := lines(try(root, "remote"))
	require(len(remotes) > 0, "Add a remote in the Git panel before pushing.")
	remote := remotes[0]
	if contains(remotes, "origin") {
		remote = "origin"
	}
	return gitLong(root, "push", "--set-upstream", remote, branch)
}

func createPR(root, title, body string) map[string]any {
	s := gitSummary(root, false)
	branch, base := s["branch"].(string), s["default"].(string)
	into := base
	if into == "" {
		into = "the default branch"
	}
	require(branch != "" && branch != base,
		"Create a branch for this work first: pull requests go into "+into+".")
	if s["upstream"] == "" || s["ahead"].(int) > 0 {
		push(root)
	}
	forgetPullRequest(root, branch)
	if s["gh"] == true {
		args := []string{"gh", "pr", "create", "--head", branch}
		if base != "" {
			args = append(args, "--base", base)
		}
		if strings.TrimSpace(title) != "" {
			args = append(args, "--title", firstRunes(title, 300), "--body", firstRunes(body, 20000))
		} else {
			args = append(args, "--fill")
		}
		out := runCmd(root, args, 120*time.Second)
		link := ""
		words := strings.Fields(out)
		for i := len(words) - 1; i >= 0; i-- {
			if strings.HasPrefix(words[i], "https://") {
				link = words[i]
				break
			}
		}
		return map[string]any{"url": link, "output": out, "created": true}
	}
	web, _ := s["web"].(string)
	require(web != "", "Install the GitHub CLI (gh), or add a GitHub remote, to open a pull request from here.")
	if base == "" {
		base = "main"
	}
	return map[string]any{"url": web + "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(branch) + "?expand=1",
		"created": false}
}

// mergeBack merges the branch of a linked worktree into the branch of the
// repository's main folder; a conflicting merge is aborted.
func mergeBack(worktree string) map[string]any {
	root := gitRoot(worktree)
	main := mainWorktree(root)
	require(!samePath(main, root), "This conversation is not in a linked worktree.")
	branch := try(root, "branch", "--show-current")
	require(branch != "", "The worktree is not on a branch.")
	require(strings.TrimSpace(git(root, "status", "--porcelain=v1", "--untracked-files=no")) == "",
		"Commit the worktree's changes first: only commits are merged.", 409)
	target := try(main, "branch", "--show-current")
	require(target != "", "The main folder is not on a branch.", 409)
	require(target != branch, "The main folder has this branch checked out already.", 409)
	require(strings.TrimSpace(git(main, "status", "--porcelain=v1", "--untracked-files=no")) == "",
		"The main folder ("+main+") has uncommitted changes. Commit or stash them, then merge again.", 409)
	var out string
	func() {
		defer func() {
			if p := recover(); p != nil {
				e, ok := p.(*Error)
				if !ok {
					panic(p)
				}
				try(main, "merge", "--abort")
				panic(Fail(409, "The merge into %s conflicts, so it was undone; nothing changed in %s. "+
					"Merge in a terminal to resolve it.\n\n%s", target, main, e.Msg))
			}
		}()
		out = gitLong(main, "merge", "--no-ff", "--no-edit", branch)
	}()
	return map[string]any{"output": out, "into": target, "main": main, "branch": branch}
}
