package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
)

// MaxParallel is the most agents a swarm runs at once.
const MaxParallel = 16

// StatusCancelled marks an agent stopped by Cancel or by the swarm's context.
const StatusCancelled = "cancelled"

// Task is one agent's work.
type Task struct {
	Title string
	Text  string
}

// Config describes a swarm run.
type Config struct {
	// Repo is a directory inside the git repository the agents work on.
	Repo string
	// Base is the commit the worktrees start from (default HEAD).
	Base string
	// Root holds the worktrees (default: <repo>-swarm/<RunID> next to the repository, so its tree stays clean).
	Root string
	// RunID names the run in branch names (default: the start time).
	RunID  string
	Prefix *Prefix
	Tasks  []Task
	// Max is how many agents run at once (default and ceiling MaxParallel).
	Max int
	// NewSession makes the session directory of agent i working in worktree and
	// returns it; the swarm writes task.md into it.
	NewSession func(i int, t Task, worktree string) (string, error)
	// Setup, when set, adjusts each agent before it runs.
	Setup func(i int, a *agent.Agent)
	// Started, when set, is told about each agent as it starts (for progress).
	Started func(i int, r Result)
}

// Result is the outcome of one agent.
type Result struct {
	Index    int
	Task     string
	Branch   string
	Worktree string
	Session  string
	Status   string
	Summary  string
	Err      error
	Duration time.Duration
}

// Report is the outcome of a swarm run.
type Report struct {
	PrefixSHA string
	Results   []Result
}

// Swarm is a running set of agents.
type Swarm struct {
	cfg     Config
	mu      sync.Mutex
	gitMu   sync.Mutex
	cancels map[int]context.CancelFunc
	stopped map[int]bool
}

// New checks cfg and fills its defaults.
func New(cfg Config) (*Swarm, error) {
	if cfg.Prefix == nil || cfg.NewSession == nil {
		return nil, errors.New("swarm: prefix and session factory are required")
	}
	if len(cfg.Tasks) == 0 {
		return nil, errors.New("swarm: no tasks")
	}
	if cfg.Max <= 0 || cfg.Max > MaxParallel {
		cfg.Max = MaxParallel
	}
	if cfg.Base == "" {
		cfg.Base = "HEAD"
	}
	if cfg.RunID == "" {
		cfg.RunID = time.Now().Format("20060102-150405")
	}
	return &Swarm{cfg: cfg, cancels: map[int]context.CancelFunc{}, stopped: map[int]bool{}}, nil
}

// Cancel stops agent i alone; the others go on.
func (s *Swarm) Cancel(i int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped[i] = true
	if c := s.cancels[i]; c != nil {
		c()
	}
}

// Run starts every task, at most Max at a time, and waits for all of them.
// Cancelling ctx stops every agent: running model calls are dropped and the
// process trees of running commands are killed.
func (s *Swarm) Run(ctx context.Context) (*Report, error) {
	repo, err := RepoRoot(ctx, s.cfg.Repo)
	if err != nil {
		return nil, err
	}
	root := s.cfg.Root
	if root == "" {
		root = filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-swarm", s.cfg.RunID)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	results := make([]Result, len(s.cfg.Tasks))
	sem := make(chan struct{}, s.cfg.Max)
	var wg sync.WaitGroup
	for i, t := range s.cfg.Tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = Result{Index: i, Task: t.Title, Status: StatusCancelled, Err: ctx.Err()}
				return
			}
			defer func() { <-sem }()
			results[i] = s.runOne(ctx, repo, root, i, t)
		}()
	}
	wg.Wait()
	if err := s.cfg.Prefix.Check(); err != nil {
		return nil, err
	}
	return &Report{PrefixSHA: s.cfg.Prefix.SHA, Results: results}, ctx.Err()
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9]+`)

func slug(title string) string {
	s := strings.Trim(unsafeChars.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	if s == "" {
		s = "task"
	}
	return s
}

func (s *Swarm) runOne(ctx context.Context, repo, root string, i int, t Task) Result {
	start := time.Now()
	name := fmt.Sprintf("%02d-%s", i+1, slug(t.Title))
	r := Result{Index: i, Task: t.Title, Branch: "swarm/" + s.cfg.RunID + "/" + name,
		Worktree: filepath.Join(root, name)}
	defer func() { r.Duration = time.Since(start) }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	s.cancels[i] = cancel
	stopped := s.stopped[i]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.cancels, i)
		s.mu.Unlock()
	}()
	fail := func(err error) Result {
		r.Status, r.Err = agent.StatusError, err
		if ctx.Err() != nil {
			r.Status = StatusCancelled
		}
		r.Duration = time.Since(start)
		return r
	}
	if stopped {
		return fail(context.Canceled)
	}
	// git takes locks in the shared repository; worktrees are added one at a time.
	s.gitMu.Lock()
	err := AddWorktree(ctx, repo, r.Worktree, r.Branch, s.cfg.Base)
	s.gitMu.Unlock()
	if err != nil {
		return fail(err)
	}
	dir, err := s.cfg.NewSession(i, t, r.Worktree)
	if err != nil {
		return fail(err)
	}
	r.Session = dir
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(t.Text), 0o644); err != nil {
		return fail(err)
	}
	a, err := agent.New(dir)
	if err != nil {
		return fail(err)
	}
	a.Prefix = s.cfg.Prefix.Items()
	if s.cfg.Setup != nil {
		s.cfg.Setup(i, a)
	}
	if s.cfg.Started != nil {
		s.cfg.Started(i, r)
	}
	_, err = a.Run(ctx)
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if err != nil {
		return fail(err)
	}
	r.Status, r.Summary = readResult(dir)
	r.Duration = time.Since(start)
	return r
}

// readResult reads the status and summary a headless run leaves in log/result.md.
func readResult(dir string) (string, string) {
	b, err := os.ReadFile(filepath.Join(dir, "log", "result.md"))
	if err != nil {
		return agent.StatusError, "no result: " + err.Error()
	}
	head, body, _ := strings.Cut(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	return strings.TrimSpace(strings.TrimPrefix(head, "# ")), strings.TrimSpace(body)
}

// ParseTasks splits a task list: each "## " heading starts a task (its title is
// the heading); without headings, each top-level "- " or "* " item is a task.
func ParseTasks(text string) []Task {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var tasks []Task
	add := func(title string, body []string) {
		tasks = append(tasks, Task{Title: title, Text: strings.TrimSpace(strings.Join(body, "\n"))})
	}
	var title string
	var body []string
	in := false
	for _, l := range lines {
		if strings.HasPrefix(l, "## ") {
			if in {
				add(title, body)
			}
			title, body, in = strings.TrimSpace(l[3:]), []string{l}, true
			continue
		}
		if in {
			body = append(body, l)
		}
	}
	if in {
		add(title, body)
		return tasks
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "- ") || strings.HasPrefix(l, "* ") {
			item := strings.TrimSpace(l[2:])
			title, body = item, []string{item}
			add(title, body)
			continue
		}
		if len(tasks) > 0 && strings.TrimSpace(l) != "" && (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) {
			tasks[len(tasks)-1].Text += "\n" + strings.TrimSpace(l)
		}
	}
	return tasks
}

// Format writes the report as text: one line per agent, then how to merge.
func (r *Report) Format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "swarm: %d agents, prefix sha256 %s\n", len(r.Results), r.PrefixSHA)
	for _, x := range r.Results {
		line := fmt.Sprintf("%2d. [%s] %s  branch %s  (%s)", x.Index+1, x.Status, x.Task, x.Branch,
			x.Duration.Round(time.Millisecond))
		if x.Err != nil && x.Status != StatusCancelled {
			line += "  error: " + x.Err.Error()
		}
		b.WriteString(line + "\n")
		if x.Worktree != "" {
			fmt.Fprintf(&b, "    worktree %s\n", x.Worktree)
		}
		if x.Session != "" {
			fmt.Fprintf(&b, "    session %s\n", x.Session)
		}
	}
	b.WriteString("Nothing was merged; review each branch and merge it yourself.\n")
	return b.String()
}
