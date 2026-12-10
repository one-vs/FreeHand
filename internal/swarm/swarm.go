package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/workspace"
)

// MaxParallel is the most agents a swarm runs at once.
const MaxParallel = 16

// StatusCancelled marks an agent stopped by Cancel or by the swarm's context.
const StatusCancelled = "cancelled"

// Task is one agent's work.
type Task struct {
	Title string
	Text  string
	// Addr names the Virtual Git task of a vg workspace; empty takes the
	// configured one.
	Addr string
}

// StatusNothing marks an agent that did not start because its workspace had
// no task for it (nothing to do, or the task is held by another worker).
const StatusNothing = "not_started"

// Config describes a swarm run.
type Config struct {
	// Workspace opens each agent's directory; nil is a workspace.Worktree on
	// Repo, Base, Root and RunID.
	Workspace workspace.Workspace
	// MaxResubmits bounds how often failed checks go back to an agent
	// (default workspace.DefaultMaxResubmits; negative: none).
	MaxResubmits int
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
	// Kind is the workspace kind of the run.
	Kind      string
	PrefixSHA string
	Results   []Result
}

// Swarm is a running set of agents.
type Swarm struct {
	cfg     Config
	mu      sync.Mutex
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
	if cfg.Workspace == nil {
		cfg.Workspace = &workspace.Worktree{Repo: cfg.Repo, Base: cfg.Base, Root: cfg.Root, RunID: cfg.RunID}
	}
	if cfg.MaxResubmits == 0 {
		cfg.MaxResubmits = workspace.DefaultMaxResubmits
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
	if p, ok := s.cfg.Workspace.(interface{ Prepare(context.Context) error }); ok {
		if err := p.Prepare(ctx); err != nil {
			return nil, err
		}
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
			results[i] = s.runOne(ctx, i, t)
		}()
	}
	wg.Wait()
	if err := s.cfg.Prefix.Check(); err != nil {
		return nil, err
	}
	return &Report{Kind: s.cfg.Workspace.Kind(), PrefixSHA: s.cfg.Prefix.SHA, Results: results}, ctx.Err()
}

func (s *Swarm) runOne(ctx context.Context, i int, t Task) Result {
	start := time.Now()
	r := Result{Index: i, Task: t.Title}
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
		r.Status, r.Err, r.Duration = StatusCancelled, context.Canceled, time.Since(start)
		return r
	}
	ws := s.cfg.Workspace
	h, err := ws.Open(ctx, workspace.Task{Index: i, Title: t.Title, Text: t.Text, Addr: t.Addr})
	r.Branch, r.Worktree = h.Label, h.Dir
	if errors.Is(err, workspace.ErrNothing) || errors.Is(err, workspace.ErrHeld) {
		r.Status, r.Summary, r.Duration = StatusNothing, err.Error(), time.Since(start)
		return r
	}
	if err != nil {
		return fail(err)
	}
	defer func() { _ = ws.Close(context.WithoutCancel(ctx), h) }()
	dir, err := s.cfg.NewSession(i, t, h.Dir)
	if err != nil {
		return fail(err)
	}
	r.Session = dir
	text := t.Text
	if strings.TrimSpace(text) == "" {
		text = h.Text
	}
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(text), 0o644); err != nil {
		return fail(err)
	}
	a, err := agent.New(dir)
	if err != nil {
		return fail(err)
	}
	defer a.Close()
	a.Prefix = s.cfg.Prefix.Items()
	a.WorkspaceNote = ws.Note()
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
	title := t.Title
	if h.Title != "" && workspace.IsAddr(title) {
		title = h.Title
	}
	if _, _, err := workspace.HandIn(ctx, ws, h, a, title, s.cfg.MaxResubmits); err != nil {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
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
	secrets := workspace.EnvSecrets(os.Environ())
	fmt.Fprintf(&b, "swarm: %d agents, prefix sha256 %s\n", len(r.Results), r.PrefixSHA)
	label, dir := "branch", "worktree"
	if r.Kind == workspace.KindVG {
		label, dir = "task", "draft"
	}
	for _, x := range r.Results {
		line := fmt.Sprintf("%2d. [%s] %s  %s %s  (%s)", x.Index+1, x.Status, x.Task, label, x.Branch,
			x.Duration.Round(time.Millisecond))
		if why := x.Reason(secrets); why != "" {
			line += "  reason: " + why
		}
		b.WriteString(line + "\n")
		if x.Worktree != "" {
			fmt.Fprintf(&b, "    %s %s\n", dir, x.Worktree)
		}
		if x.Session != "" {
			fmt.Fprintf(&b, "    session %s\n", x.Session)
		}
	}
	if r.Kind == workspace.KindVG {
		b.WriteString("Drafts were handed in through Virtual Git; the owner accepts or rejects each revision.\n")
	} else {
		b.WriteString("Nothing was merged; review each branch and merge it yourself.\n")
	}
	return b.String()
}
