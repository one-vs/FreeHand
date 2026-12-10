// Package snapshots keeps per-turn snapshots of the working directory, for /undo
// and rewind.
//
// Every folder worked in has one private git repository under
// $FREEHAND_HOME/snapshots/, shared by all its sessions: its work tree is the
// folder, and before every turn the current files are committed there; undo
// compares that checkpoint with the files now and restores what the turn changed.
// A session keeps the list of its own checkpoints (snapshots.json), its own
// index of the store (.state/snapshots.index) and its own chain of commits
// (refs/sessions/<session>), so sessions of one folder take their checkpoints
// at the same time; what changes the folder's files (undo, rewind, restore)
// runs alone. In a git
// repository the private one borrows the project's object store
// (objects/info/alternates), so files the project has committed are not stored
// again. Nothing is ever written to the project's own repository, index or
// branches. Files the project's .gitignore excludes are not snapshotted (and so
// not restored). Older sessions may keep their own <session>/snapshots.git.
package snapshots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/home"
)

// Timeout bounds every git command.
const Timeout = 30 * time.Second

// MaxFileBytes: a file larger than this is left out of snapshots, for good.
const MaxFileBytes = 1024 * 1024

// AlwaysLeftOut is excluded from every snapshot: what can be made again.
var AlwaysLeftOut = []string{"node_modules/", ".venv/", "venv/", "__pycache__/", "*.pyc", ".mypy_cache/",
	".pytest_cache/", ".ruff_cache/", ".tox/", ".DS_Store"}

var gitBase = []string{"-c", "core.fsmonitor=false", "-c", "core.quotePath=false"}
var identity = []string{"-c", "user.name=freehand", "-c", "user.email=freehand@localhost", "-c", "commit.gpgsign=false"}

// Error is a snapshot failure, in words for the person.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Conflict: someone changed the same lines a turn changed. Nothing was restored;
// force overwrites Paths.
type Conflict struct{ Paths []string }

func (e *Conflict) Error() string {
	shown := strings.Join(head(e.Paths, 10), ", ")
	if len(e.Paths) > 10 {
		shown += fmt.Sprintf(" and %d more", len(e.Paths)-10)
	}
	them := "it"
	if len(e.Paths) > 1 {
		them = "them"
	}
	return shown + " changed after the agent edited " + them + ", in the same places. Nothing was restored, so " +
		"those changes are kept."
}

func head(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// StoreFor is the folder's snapshot repository, shared by every session that works in it.
func StoreFor(workdir string) string {
	w := resolve(workdir)
	sum := sha256.Sum256([]byte(w))
	name := filepath.Base(w)
	if name == "" || name == string(filepath.Separator) || name == "." || strings.HasSuffix(name, ":\\") {
		name = "root"
	}
	return filepath.Join(home.SnapshotsPath(), name+"-"+hex.EncodeToString(sum[:])[:16])
}

func resolve(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// Entry is one checkpoint of a session.
type Entry struct {
	Commit  string
	Label   string
	Time    float64
	Owner   string
	End     string
	EndTime float64
}

// MarshalJSON writes the keys in the order they were recorded.
func (e Entry) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	c, _ := json.Marshal(e.Commit)
	l, _ := json.Marshal(e.Label)
	o, _ := json.Marshal(e.Owner)
	fmt.Fprintf(&b, `{"commit":%s,"label":%s,"time":%s,"owner":%s`, c, l, pyFloat(e.Time), o)
	if e.End != "" {
		en, _ := json.Marshal(e.End)
		fmt.Fprintf(&b, `,"end":%s,"end_time":%s`, en, pyFloat(e.EndTime))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON reads an entry.
func (e *Entry) UnmarshalJSON(raw []byte) error {
	var m struct {
		Commit  string   `json:"commit"`
		Label   string   `json:"label"`
		Time    float64  `json:"time"`
		Owner   string   `json:"owner"`
		End     string   `json:"end"`
		EndTime *float64 `json:"end_time"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	*e = Entry{m.Commit, m.Label, m.Time, m.Owner, m.End, 0}
	if m.EndTime != nil {
		e.EndTime = *m.EndTime
	}
	return nil
}

func pyFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// Change is a file that differs: Status A (added since), M (modified) or D (deleted).
type Change struct{ Status, Path string }

// Snapshots are one session's checkpoints of its working directory.
type Snapshots struct {
	GitDir  string
	Index   string
	Workdir string
	// Disabled says why undo is off; "" when it is on.
	Disabled string
	// Overwritten, after a forced restore: the commit of the files before it and
	// the paths it overwrote.
	Overwritten *Overwritten
	// LeftOut counts files left out for their size.
	LeftOut int
	// indexFile is the session's own index of the store ("" uses the store's).
	indexFile string
	// parent is the last commit of the session's chain, once read.
	parent     string
	parentRead bool
	// commits counts this session's commits, for gc --auto now and then.
	commits int

	mu sync.Mutex
}

// Overwritten is what a forced restore replaced.
type Overwritten struct {
	Commit string
	Paths  []string
}

// NoGit is Snapshots.Disabled when git is not installed.
const NoGit = "git is not installed: file checkpoints are off (/undo, /rewind of files and /diff are unavailable); " +
	"the agent works as usual. Install Git to turn them on."

// InDraft is Snapshots.Disabled in a session whose workspace is a Virtual Git
// draft (config key "workspace": "vg"): the harness runs no git command there.
const InDraft = "file checkpoints are off in a Virtual Git draft (/undo, /rewind of files and /diff are unavailable); " +
	"the draft is handed in with vg task submit and keeps its revisions in Virtual Git."

// inDraft reports whether the session config in sessionDir selects the vg workspace.
func inDraft(sessionDir string) bool {
	raw, err := home.ReadFile(filepath.Join(sessionDir, "config.json"))
	if err != nil {
		return false
	}
	var c struct {
		Workspace string `json:"workspace"`
	}
	return json.Unmarshal(raw, &c) == nil && strings.EqualFold(strings.TrimSpace(c.Workspace), "vg")
}

// New returns the snapshots of the session in sessionDir working in workdir.
func New(sessionDir, workdir string) *Snapshots {
	s := &Snapshots{Index: filepath.Join(sessionDir, "snapshots.json"), Workdir: workdir,
		indexFile: filepath.Join(sessionDir, ".state", "snapshots.index")}
	own := filepath.Join(sessionDir, "snapshots.git")
	if _, err := os.Stat(filepath.Join(own, "HEAD")); err == nil {
		s.GitDir = own
	} else {
		s.GitDir = StoreFor(workdir)
	}
	w := resolve(workdir)
	if inDraft(sessionDir) {
		s.Disabled = InDraft
	} else if h, err := os.UserHomeDir(); err == nil && w == resolve(h) || w == filepath.Dir(w) {
		s.Disabled = "undo is off when working directly in " + workdir
	} else if _, err := exec.LookPath("git"); err != nil {
		s.Disabled = NoGit
	}
	return s
}

// locked runs fn alone in the repository, across goroutines and processes: for
// what changes the folder's files or reads every session's checkpoints.
func (s *Snapshots) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Disabled == InDraft {
		// No store in a draft: fn sees the session's own list only, and git does not run.
		return fn()
	}
	if err := os.MkdirAll(s.GitDir, 0o755); err != nil {
		return &Error{err.Error()}
	}
	return home.WithLock(s.lockPath(), fn)
}

// shared runs fn alongside other sessions' shared work, never alongside locked
// work: for taking checkpoints and reading diffs, which write only objects (as
// git does, safely at once), the session's own index, ref and list. The store
// is made first, alone.
func (s *Snapshots) shared(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Disabled == InDraft {
		return fn()
	}
	if err := os.MkdirAll(s.GitDir, 0o755); err != nil {
		return &Error{err.Error()}
	}
	if !s.hasStore() {
		if err := home.WithLock(s.lockPath(), s.makeStore); err != nil {
			return err
		}
	}
	return home.WithSharedLock(s.lockPath(), fn)
}

func (s *Snapshots) lockPath() string { return filepath.Join(s.GitDir, "freehand.lock") }

func (s *Snapshots) hasStore() bool {
	_, err := os.Stat(filepath.Join(s.GitDir, "HEAD"))
	return err == nil
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
			env = append(env, kv)
		}
	}
	return env
}

func (s *Snapshots) run(dir string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	return s.runEnv(dir, stdin, nil, args...)
}

// runEnv is run with more environment variables.
func (s *Snapshots) runEnv(dir string, stdin []byte, extra []string, args ...string) ([]byte, []byte, int, error) {
	if s.Disabled == InDraft {
		return nil, nil, -1, &Error{InDraft}
	}
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(), extra...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, nil, -1, &Error{fmt.Sprintf("snapshot took longer than %ds (too many files?)", int(Timeout.Seconds()))}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), errb.Bytes(), ee.ExitCode(), nil
	}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, nil, -1, &Error{"git is not installed"}
		}
		return nil, nil, -1, &Error{err.Error()}
	}
	return out.Bytes(), errb.Bytes(), 0, nil
}

// git runs a git command on the snapshot repository with the folder as its work tree.
func (s *Snapshots) git(args ...string) (string, error) {
	return s.gitCheck(true, args...)
}

func (s *Snapshots) gitCheck(check bool, args ...string) (string, error) {
	full := append(append(append([]string{}, gitBase...), "--git-dir="+s.GitDir, "--work-tree="+s.Workdir),
		identity...)
	full = append(full, args...)
	var env []string
	if s.indexFile != "" {
		env = []string{"GIT_INDEX_FILE=" + s.indexFile}
	}
	out, errb, code, err := s.runEnv(s.Workdir, nil, env, full...)
	if err != nil {
		return "", err
	}
	if check && code != 0 {
		msg := strings.TrimSpace(string(errb))
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		return "", &Error{clipStr(msg, 500)}
	}
	return strings.ToValidUTF8(string(out), "�"), nil
}

func clipStr(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Entries are the session's checkpoints, oldest first; none when the list
// cannot be read.
func (s *Snapshots) Entries() []Entry {
	out, _ := s.entries()
	return out
}

// entries reads the list of checkpoints: none when there is no list yet or it
// is not valid JSON, an error when the file is there but cannot be read (held
// by another program past the wait of home.ReadFile). What changes the list
// reads it through here, so a list it could not read is never saved over.
func (s *Snapshots) entries() ([]Entry, error) {
	raw, err := home.ReadFile(s.Index)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &Error{"the list of checkpoints cannot be read: " + err.Error()}
	}
	var out []Entry
	if json.Unmarshal(raw, &out) != nil {
		return nil, nil
	}
	return out, nil
}

func (s *Snapshots) save(entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	out, err := home.FormatJSON(raw, true)
	if err != nil {
		return err
	}
	return home.WriteFile(s.Index, out, 0o644)
}

// Drop forgets the latest checkpoints, keeping the first n.
func (s *Snapshots) Drop(n int) error {
	return s.locked(func() error {
		e, err := s.entries()
		if err != nil {
			return err
		}
		if n < len(e) {
			e = e[:n]
		}
		return s.save(e)
	})
}

// makeStore makes the snapshot repository when it is not there; run alone.
func (s *Snapshots) makeStore() error {
	if s.hasStore() {
		return nil
	}
	if _, err := s.git("init", "-q"); err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Join(s.GitDir, "info"), 0o755)
	f, err := os.OpenFile(filepath.Join(s.GitDir, "info", "exclude"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = f.WriteString(strings.Join(AlwaysLeftOut, "\n") + "\n")
		_ = f.Close()
	}
	_ = os.WriteFile(filepath.Join(s.GitDir, "workdir"), []byte(resolve(s.Workdir)+"\n"), 0o644)
	s.borrowObjects()
	return nil
}

// ref is the session's chain of checkpoints in the store: it keeps them from
// being pruned.
func (s *Snapshots) ref() string {
	name := refUnsafe.ReplaceAllString(filepath.Base(filepath.Dir(s.Index)), "-")
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		name = "s" + name
	}
	return "refs/sessions/" + name
}

var refUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// seedIndex starts the session's own index as a copy of the store's, which
// the latest checkpoint of any session left (see publishIndex), so its first
// checkpoint does not read every file of the folder again.
func (s *Snapshots) seedIndex() {
	if s.indexFile == "" {
		return
	}
	if _, err := os.Stat(s.indexFile); err == nil {
		return
	}
	if os.MkdirAll(filepath.Dir(s.indexFile), 0o755) == nil {
		copyAtomic(filepath.Join(s.GitDir, "index"), s.indexFile)
	}
}

// publishIndex leaves the session's index as the store's, for the next new
// session to start from; best effort.
func (s *Snapshots) publishIndex() {
	if s.indexFile != "" {
		copyAtomic(s.indexFile, filepath.Join(s.GitDir, "index"))
	}
}

// copyAtomic replaces dst by a copy of src (through a temporary file and a
// rename, so a reader sees one or the other); errors leave dst as it was.
func copyAtomic(src, dst string) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.%d.tmp", dst, os.Getpid(), time.Now().UnixNano())
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, dst)
	}
	_ = os.Remove(tmp)
}

// gcEvery is how many checkpoints of a session pass between two gc --auto
// (which git commit would run every time).
const gcEvery = 64

// commit records the files as they are now and returns the commit: on the
// session's chain, never moving the store's HEAD, which other sessions share.
func (s *Snapshots) commit(message string) (string, error) {
	if err := s.makeStore(); err != nil {
		return "", err
	}
	s.seedIndex()
	nested, err := s.leaveOutLarge()
	if err != nil {
		return "", err
	}
	args := []string{"add", "-A", "--", "."}
	for _, p := range nested {
		if !s.hasCommit(p) {
			args = append(args, ":(exclude,literal)"+strings.TrimRight(p, "/"))
		}
	}
	if _, err := s.git(args...); err != nil {
		return "", err
	}
	tree, err := s.git("write-tree")
	if err != nil {
		return "", err
	}
	if !s.parentRead {
		out, _ := s.gitCheck(false, "rev-parse", "--verify", "-q", s.ref()+"^{commit}")
		if p := strings.TrimSpace(out); isOID(p) {
			s.parent = p
		}
		s.parentRead = true
	}
	ct := []string{"commit-tree", strings.TrimSpace(tree), "-m", message}
	if s.parent != "" {
		ct = append(ct, "-p", s.parent)
	}
	out, err := s.git(ct...)
	if err != nil {
		return "", err
	}
	c := strings.TrimSpace(out)
	if _, err := s.git("update-ref", s.ref(), c); err != nil {
		return "", err
	}
	s.parent = c
	s.publishIndex()
	if s.commits++; s.commits%gcEvery == 0 {
		_, _ = s.gitCheck(false, "gc", "--auto", "--quiet") // packs loose objects now and then
	}
	return c, nil
}

func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// borrowObjects: in a git repository, read the project's objects instead of
// storing a copy (never written to).
func (s *Snapshots) borrowObjects() {
	out, _, code, err := s.run(s.Workdir, nil, append(append([]string{}, gitBase...), "rev-parse", "--git-common-dir")...)
	common := strings.TrimSpace(string(out))
	if err != nil || code != 0 || common == "" {
		return
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(s.Workdir, filepath.FromSlash(common))
	}
	objects := filepath.Join(resolve(common), "objects")
	if st, err := os.Stat(objects); err != nil || !st.IsDir() || resolve(objects) == resolve(filepath.Join(s.GitDir, "objects")) {
		return
	}
	_ = os.MkdirAll(filepath.Join(s.GitDir, "objects", "info"), 0o755)
	_ = os.WriteFile(filepath.Join(s.GitDir, "objects", "info", "alternates"), []byte(filepath.ToSlash(objects)+"\n"), 0o644)
}

func (s *Snapshots) hasCommit(path string) bool {
	_, _, code, err := s.run(filepath.Join(s.Workdir, filepath.FromSlash(path)), nil,
		append(append([]string{}, gitBase...), "rev-parse", "--verify", "-q", "HEAD")...)
	return err == nil && code == 0
}

// leaveOutLarge excludes, for good, files not in the snapshots yet that are larger
// than MaxFileBytes; it returns the nested repositories not in the snapshots yet.
func (s *Snapshots) leaveOutLarge() ([]string, error) {
	out, err := s.git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var big, nested []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			nested = append(nested, p)
			continue
		}
		if st, err := os.Stat(filepath.Join(s.Workdir, filepath.FromSlash(p))); err == nil && st.Size() > MaxFileBytes {
			big = append(big, p)
		}
	}
	if len(big) > 0 {
		f, err := os.OpenFile(filepath.Join(s.GitDir, "info", "exclude"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			for _, p := range big {
				_, _ = f.WriteString("/" + literal(p) + "\n")
			}
			_ = f.Close()
		}
	}
	s.LeftOut += len(big)
	return nested, nil
}

// Checkpoint records the files as they are before a turn. It returns the commit,
// or "" when undo is unavailable (Disabled then says why).
func (s *Snapshots) Checkpoint(label string) string {
	if s.Disabled != "" {
		return ""
	}
	var c string
	err := s.shared(func() error {
		var err error
		if c, err = s.commit("before: " + clipStr(label, 200)); err != nil {
			return err
		}
		e, err := s.entries()
		if err != nil {
			return err
		}
		e = append(e, Entry{Commit: c, Label: clipStr(label, 200), Time: now(), Owner: filepath.Base(filepath.Dir(s.Index))})
		return s.save(e)
	})
	if err != nil {
		s.Disabled = "undo is off for this session: " + err.Error()
		return ""
	}
	return c
}

// Finish records the end of a turn, so undo cannot claim later edits as that turn's work.
func (s *Snapshots) Finish(commit, end string) error {
	return s.shared(func() error {
		e, err := s.entries()
		if err != nil {
			return err
		}
		for i := range e {
			if e[i].Commit == commit {
				e[i].End, e[i].EndTime = end, now()
			}
		}
		return s.save(e)
	})
}

// FinishLast records the end of the latest turn at the files as they are now.
func (s *Snapshots) FinishLast() error {
	if s.Disabled != "" {
		return nil
	}
	return s.shared(func() error {
		e, err := s.entries()
		if err != nil {
			return err
		}
		if len(e) == 0 || e[len(e)-1].End != "" {
			return nil
		}
		to, err := s.commit("now")
		if err != nil {
			return err
		}
		e[len(e)-1].End, e[len(e)-1].EndTime = to, now()
		return s.save(e)
	})
}

// version is a file in a commit (mode and object), merged bytes, or nothing.
type version struct {
	present bool
	mode    string
	oid     string
	data    []byte
	merged  bool
}

func (v version) equal(o version) bool {
	if v.present != o.present || v.merged != o.merged {
		return false
	}
	if v.merged {
		return bytes.Equal(v.data, o.data)
	}
	return v.mode == o.mode && v.oid == o.oid
}

type step struct {
	path   string
	how    string // restore, kept, conflict
	result version
	source string
}

func pairs(out string) [][2]string {
	var parts []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	var res [][2]string
	for i := 0; i+1 < len(parts); i += 2 {
		res = append(res, [2]string{parts[i], parts[i+1]})
	}
	return res
}

func (s *Snapshots) tree(commit string, paths []string) (map[string]version, error) {
	wanted := map[string]bool{}
	for _, p := range paths {
		wanted[p] = true
	}
	found := map[string]version{}
	for i := 0; i < len(paths); i += 200 {
		j := min(i+200, len(paths))
		out, err := s.git(append([]string{"ls-tree", "-r", "-z", "--full-tree", commit, "--"}, paths[i:j]...)...)
		if err != nil {
			return nil, err
		}
		for _, row := range strings.Split(out, "\x00") {
			meta, path, ok := strings.Cut(row, "\t")
			if !ok || !wanted[path] {
				continue
			}
			f := strings.Split(meta, " ")
			if len(f) == 3 {
				found[path] = version{present: true, mode: f[0], oid: f[2]}
			}
		}
	}
	return found, nil
}

func (s *Snapshots) blob(oid string) ([]byte, error) {
	out, errb, code, err := s.run(s.Workdir, nil, append(append([]string{}, gitBase...), "--git-dir="+s.GitDir,
		"cat-file", "blob", oid)...)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, &Error{clipStr(strings.TrimSpace(string(errb)), 500)}
	}
	return out, nil
}

// text is a version's bytes when lines can be merged: not absent, binary, a link
// or a nested repository.
func (s *Snapshots) text(v version) []byte {
	if !v.present {
		return nil
	}
	data := v.data
	if !v.merged {
		if v.mode != "100644" && v.mode != "100755" {
			return nil
		}
		b, err := s.blob(v.oid)
		if err != nil {
			return nil
		}
		data = b
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	if data == nil {
		data = []byte{}
	}
	return data
}

// merge applies the change from base to theirs onto ours; ok is false when they overlap.
func (s *Snapshots) merge(ours, base, theirs version) ([]byte, bool) {
	texts := [][]byte{s.text(ours), s.text(base), s.text(theirs)}
	for _, t := range texts {
		if t == nil {
			return nil, false
		}
	}
	tmp, err := os.MkdirTemp("", "freehand-merge-")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(tmp)
	var names []string
	for i, n := range []string{"current", "turn-end", "turn-start"} {
		p := filepath.Join(tmp, n)
		if os.WriteFile(p, texts[i], 0o644) != nil {
			return nil, false
		}
		names = append(names, p)
	}
	out, _, code, err := s.run(tmp, nil, append(append(append([]string{}, gitBase...), "merge-file", "-p"), names...)...)
	if err != nil || code != 0 {
		return nil, false
	}
	if out == nil {
		out = []byte{}
	}
	return out, true
}

var errNoEnd = errors.New("no end")

// plan is what going back before entries (oldest first) does to each file they
// changed. The turns' own edits are taken back newest first, as `git revert`
// would, so what changed between and after them stays.
func (s *Snapshots) plan(entries []Entry) (string, []step, error) {
	if len(entries) == 0 {
		return "", nil, errNoEnd
	}
	for _, e := range entries {
		if e.End == "" {
			return "", nil, errNoEnd
		}
	}
	first, last := entries[0], entries[len(entries)-1]
	mine := map[string]bool{}
	for _, e := range entries {
		mine[e.Commit] = true
	}
	root := filepath.Dir(filepath.Dir(s.Index))
	others, _ := filepath.Glob(filepath.Join(root, "*", "snapshots.json"))
	for _, idx := range others {
		if filepath.Clean(idx) == filepath.Clean(s.Index) {
			continue
		}
		raw, err1 := home.ReadFile(idx)
		cfgRaw, err2 := home.ReadFile(filepath.Join(filepath.Dir(idx), "config.json"))
		if err1 != nil || err2 != nil {
			continue
		}
		var list []Entry
		var cfg struct {
			Workdir string `json:"workdir"`
		}
		if json.Unmarshal(raw, &list) != nil || json.Unmarshal(cfgRaw, &cfg) != nil {
			continue
		}
		wd := cfg.Workdir
		if wd == "" {
			wd = "/"
		}
		if resolve(wd) != resolve(s.Workdir) {
			continue
		}
		owner := filepath.Base(filepath.Dir(idx))
		for _, o := range list {
			if o.Owner != owner || mine[o.Commit] {
				continue
			}
			end := o.EndTime
			if o.End == "" {
				end = 1e308
			}
			if o.Time < last.EndTime && end > first.Time {
				return "", nil, &Error{"Another session overlapped this turn in the same folder. Authorship is " +
					"ambiguous; review the diff and restore individual changes in Git, or use separate worktrees " +
					"for parallel work."}
			}
		}
	}
	nowC, err := s.commit("before safe restore")
	if err != nil {
		return "", nil, err
	}
	ownedSet := map[string]bool{}
	for _, e := range entries {
		out, err := s.git("diff", "--name-status", "--no-renames", "-z", e.Commit, e.End)
		if err != nil {
			return "", nil, err
		}
		for _, p := range pairs(out) {
			ownedSet[p[1]] = true
		}
	}
	owned := make([]string, 0, len(ownedSet))
	for p := range ownedSet {
		owned = append(owned, p)
	}
	sort.Strings(owned)
	trees := map[string]map[string]version{}
	commits := []string{nowC}
	for _, e := range entries {
		commits = append(commits, e.Commit, e.End)
	}
	for _, c := range commits {
		if _, ok := trees[c]; ok {
			continue
		}
		t, err := s.tree(c, owned)
		if err != nil {
			return "", nil, err
		}
		trees[c] = t
	}
	var out []step
	for _, path := range owned {
		result := trees[nowC][path]
		how, source := "restore", nowC
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			before, after := trees[e.Commit][path], trees[e.End][path]
			if before.equal(after) {
				continue
			}
			if result.equal(after) {
				result, source = before, e.Commit
				continue
			}
			merged, ok := s.merge(result, after, before)
			if !ok {
				how, source = "conflict", first.Commit
				result = trees[source][path]
				break
			}
			result, how = version{present: true, merged: true, data: merged}, "kept"
		}
		cur := trees[nowC][path]
		unchanged := result.equal(cur)
		if !unchanged && result.merged {
			if t := s.text(cur); t != nil && bytes.Equal(t, result.data) {
				unchanged = true
			}
		}
		if !unchanged {
			out = append(out, step{path, how, result, source})
		}
	}
	return nowC, out, nil
}

func status(now, result version) string {
	switch {
	case !now.present:
		return "D"
	case !result.present:
		return "A"
	}
	return "M"
}

// ChangesSince is every file that differs between commit and the files now.
func (s *Snapshots) ChangesSince(commit string) ([]Change, error) {
	var res []Change
	err := s.shared(func() error {
		var err error
		res, err = s.changesSince(commit)
		return err
	})
	return res, err
}

func (s *Snapshots) changesSince(commit string) ([]Change, error) {
	nowC, err := s.commit("now")
	if err != nil {
		return nil, err
	}
	out, err := s.git("diff", "--name-status", "--no-renames", "-z", commit, nowC)
	if err != nil {
		return nil, err
	}
	var res []Change
	for _, p := range pairs(out) {
		res = append(res, Change{p[0], p[1]})
	}
	return res, nil
}

// FileDiff is one file of a Diff.
type FileDiff struct {
	Path, Status   string
	Binary         bool
	Added, Deleted int
}

// DiffResult is what changed between two commits.
type DiffResult struct {
	Commit, To string
	Files      []FileDiff
	Patch      string
	Cut        bool
}

// Diff is what changed between commit and to (the files now when ""): each
// file with its status and line counts, and the unified diff cut at maxChars.
// path narrows it to a file or a folder.
func (s *Snapshots) Diff(commit, to string, maxChars int, path string) (DiffResult, error) {
	var res DiffResult
	err := s.shared(func() error {
		var err error
		if to == "" {
			if to, err = s.commit("now"); err != nil {
				return err
			}
		}
		var spec []string
		if path != "" {
			spec = []string{"--", ":(literal)" + path}
		}
		ns, err := s.git(append([]string{"diff", "--name-status", "--no-renames", "-z", commit, to}, spec...)...)
		if err != nil {
			return err
		}
		st := map[string]string{}
		for _, p := range pairs(ns) {
			st[p[1]] = p[0]
		}
		num, err := s.git(append([]string{"diff", "--numstat", "--no-renames", "-z", commit, to}, spec...)...)
		if err != nil {
			return err
		}
		res = DiffResult{Commit: commit, To: to}
		for _, row := range strings.Split(num, "\x00") {
			added, rest, _ := strings.Cut(row, "\t")
			deleted, p, _ := strings.Cut(rest, "\t")
			if p == "" {
				continue
			}
			a, _ := strconv.Atoi(added)
			d, _ := strconv.Atoi(deleted)
			stt := st[p]
			if stt == "" {
				stt = "M"
			}
			res.Files = append(res.Files, FileDiff{p, stt, added == "-", a, d})
		}
		if maxChars > 0 {
			patch, err := s.git(append([]string{"diff", "--no-renames", "--no-color", "--no-ext-diff", "--unified=3",
				commit, to}, spec...)...)
			if err != nil {
				return err
			}
			if len(patch) > maxChars {
				res.Cut = true
				n := maxChars
				for n > 0 && !utf8.RuneStart(patch[n]) {
					n--
				}
				patch = patch[:n]
			}
			res.Patch = patch
		}
		return nil
	})
	return res, err
}

// ErrNoEnd: checkpoints without a recorded turn end cannot establish authorship.
var ErrNoEnd = &Error{"This checkpoint has no recorded turn end. Its authorship cannot be established; " +
	"inspect the diff and restore individual files in Git instead."}

// ErrNotKept: the checkpoint asked for is no longer in the list, its turns'
// edits having been taken back already.
var ErrNotKept = &Error{"The files were already put back past this message; nothing was restored."}

// Undo takes back the last turn's edits and drops its checkpoint. It returns the
// checkpoint and the changes made; ok is false when there is nothing to undo.
func (s *Snapshots) Undo(requireEnd, force bool) (Entry, []Change, bool, error) {
	var last Entry
	var changes []Change
	ok := false
	err := s.locked(func() error {
		entries, err := s.entries()
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		last = entries[len(entries)-1]
		nowC, steps, err := s.plan([]Entry{last})
		switch {
		case errors.Is(err, errNoEnd):
			if requireEnd {
				return ErrNoEnd
			}
			if changes, err = s.restore(last.Commit, nil); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if changes, err = s.apply(nowC, steps, force); err != nil {
				return err
			}
		}
		ok = true
		return s.save(entries[:len(entries)-1])
	})
	return last, changes, ok, err
}

// RestoreTo rewinds: it takes back the edits of the turns from commit on, whose
// checkpoints (and the later ones) are dropped. A change someone else made to the
// same lines stops it (*Conflict) unless force; the files as they were are then
// in Overwritten for RestorePaths.
func (s *Snapshots) RestoreTo(commit string, requireEnd, force bool) ([]Change, error) {
	var changes []Change
	err := s.locked(func() error {
		entries, err := s.entries()
		if err != nil {
			return err
		}
		at := -1
		for i, e := range entries {
			if e.Commit == commit {
				at = i
				break
			}
		}
		if at < 0 {
			return ErrNotKept
		}
		nowC, steps, err := s.plan(entries[at:])
		switch {
		case errors.Is(err, errNoEnd):
			if requireEnd {
				return &Error{"These checkpoints have no recorded turn end. Use Git to restore reviewed files."}
			}
			if changes, err = s.restore(commit, nil); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if changes, err = s.apply(nowC, steps, force); err != nil {
				return err
			}
		}
		return s.save(entries[:at])
	})
	return changes, err
}

func (s *Snapshots) apply(nowC string, steps []step, force bool) ([]Change, error) {
	var conflicts []string
	for _, st := range steps {
		if st.how == "conflict" {
			conflicts = append(conflicts, st.path)
		}
	}
	if len(conflicts) > 0 && !force {
		return nil, &Conflict{conflicts}
	}
	paths := make([]string, len(steps))
	for i, st := range steps {
		paths[i] = st.path
	}
	current, err := s.tree(nowC, paths)
	if err != nil {
		return nil, err
	}
	changes := make([]Change, len(steps))
	for i, st := range steps {
		changes[i] = Change{status(current[st.path], st.result), st.path}
	}
	if err := s.checkRestore(changes); err != nil {
		return nil, err
	}
	bySource := map[string][]string{}
	var sources []string
	for _, st := range steps {
		target := filepath.Join(s.Workdir, filepath.FromSlash(st.path))
		switch {
		case !st.result.present:
			s.remove(st.path)
		case st.result.merged:
			s.clearDir(st.path)
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			if err := os.WriteFile(target, st.result.data, 0o644); err != nil {
				return nil, &Error{err.Error()}
			}
		default:
			s.clearDir(st.path)
			if _, ok := bySource[st.source]; !ok {
				sources = append(sources, st.source)
			}
			bySource[st.source] = append(bySource[st.source], st.path)
		}
	}
	for _, src := range sources {
		ps := bySource[src]
		for i := 0; i < len(ps); i += 200 {
			if _, err := s.git(append([]string{"checkout", src, "--"}, literals(ps[i:min(i+200, len(ps))])...)...); err != nil {
				return nil, err
			}
		}
	}
	if len(conflicts) > 0 {
		s.Overwritten = &Overwritten{nowC, conflicts}
	} else {
		s.Overwritten = nil
	}
	return changes, nil
}

// RestorePaths puts back only paths, of the files that changed since commit; the
// checkpoint stays.
func (s *Snapshots) RestorePaths(commit string, paths []string) ([]Change, error) {
	wanted := map[string]bool{}
	for _, p := range paths {
		wanted[p] = true
	}
	var res []Change
	err := s.locked(func() error {
		all, err := s.changesSince(commit)
		if err != nil {
			return err
		}
		var pick []Change
		for _, c := range all {
			if wanted[c.Path] {
				pick = append(pick, c)
			}
		}
		res, err = s.restore(commit, pick)
		return err
	})
	return res, err
}

// Restore puts back every file that changed since commit.
func (s *Snapshots) Restore(commit string) ([]Change, error) {
	var res []Change
	err := s.locked(func() error {
		var err error
		res, err = s.restore(commit, nil)
		return err
	})
	return res, err
}

// checkRestore refuses to touch a nested git repository: a checkpoint holds its
// commit ID, not its files.
func (s *Snapshots) checkRestore(changes []Change) error {
	isRepo := func(dir string) bool {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		return err == nil
	}
	fail := func(dir string) error {
		rel, _ := filepath.Rel(s.Workdir, dir)
		return &Error{"Cannot restore files: nested Git repository at " + filepath.ToSlash(rel) + ". " +
			"The checkpoint does not contain its files or history. No files were changed; checkpoints were kept. " +
			"Restore other files individually or use Git for this repository."}
	}
	checked := map[string]bool{}
	wd := filepath.Clean(s.Workdir)
	for _, c := range changes {
		target := filepath.Join(wd, filepath.FromSlash(c.Path))
		for p := filepath.Dir(target); p != wd && !checked[p] && p != filepath.Dir(p); p = filepath.Dir(p) {
			if isRepo(p) {
				return fail(p)
			}
			checked[p] = true
		}
		if st, err := os.Lstat(target); err == nil && st.IsDir() {
			err := filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() && isRepo(p) {
					return fail(p)
				}
				return nil
			})
			if err != nil {
				var se *Error
				if errors.As(err, &se) {
					return err
				}
				return &Error{"Cannot check restore paths: " + err.Error() + ". No files were changed; checkpoints were kept."}
			}
		}
	}
	return nil
}

func (s *Snapshots) remove(path string) {
	target := filepath.Join(s.Workdir, filepath.FromSlash(path))
	if st, err := os.Lstat(target); err == nil && st.IsDir() {
		_ = os.RemoveAll(target)
	} else {
		_ = os.Remove(target)
	}
	wd := filepath.Clean(s.Workdir)
	for p := filepath.Dir(target); p != wd && p != filepath.Dir(p); p = filepath.Dir(p) {
		ents, err := os.ReadDir(p)
		if err != nil || len(ents) > 0 {
			break
		}
		_ = os.Remove(p)
	}
}

func (s *Snapshots) clearDir(path string) {
	target := filepath.Join(s.Workdir, filepath.FromSlash(path))
	if st, err := os.Lstat(target); err == nil && st.IsDir() {
		_ = os.RemoveAll(target)
	}
}

func (s *Snapshots) restore(commit string, changes []Change) ([]Change, error) {
	if changes == nil {
		var err error
		if changes, err = s.changesSince(commit); err != nil {
			return nil, err
		}
	}
	if err := s.checkRestore(changes); err != nil {
		return nil, err
	}
	var checkout []string
	for _, c := range changes {
		if c.Status == "A" {
			s.remove(c.Path)
		} else {
			s.clearDir(c.Path)
			checkout = append(checkout, c.Path)
		}
	}
	for i := 0; i < len(checkout); i += 200 {
		if _, err := s.git(append([]string{"checkout", commit, "--"}, literals(checkout[i:min(i+200, len(checkout))])...)...); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// literals are paths as git pathspecs that match only themselves.
func literals(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = ":(literal)" + p
	}
	return out
}

// literal is a path as a gitignore pattern that matches only itself.
func literal(path string) string {
	var b strings.Builder
	for _, ch := range path {
		if strings.ContainsRune("*?[]\\!#", ch) {
			b.WriteByte('\\')
		}
		b.WriteRune(ch)
	}
	out := b.String()
	if strings.HasSuffix(out, " ") {
		out = out[:len(out)-1] + "\\ "
	}
	return out
}
