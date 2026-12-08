// Package workspace gives an agent the directory it works in and takes its
// work back. Two kinds exist: Worktree, a git worktree on a branch of its own
// that the person merges by hand, and VG, a Virtual Git draft leased from a
// task and handed in with the `vg` command line tool. The agent loop, the
// providers and the shared prefix do not depend on the kind; only the fixed
// Note is added to the tool description.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Kinds, the values of the config key "workspace" and of --workspace.
const (
	KindWorktree = "worktree"
	KindVG       = "vg"
)

// DefaultMaxResubmits is how many times a failed submission is handed back to
// the model when vg.max_resubmits is not set.
const DefaultMaxResubmits = 3

var (
	// ErrNothing: there is no task to work on (finished, cancelled or none
	// ready in time). The agent is not started.
	ErrNothing = errors.New("workspace: nothing to do")
	// ErrHeld: another worker holds the task. The agent is not started.
	ErrHeld = errors.New("workspace: the task is held by another worker")
)

// Task is one agent's work as the workspace sees it.
type Task struct {
	// Index numbers the task within a run (0-based); it names the directory.
	Index int
	Title string
	Text  string
	// Addr names a Virtual Git task (project/goal/task); empty takes the
	// configured one.
	Addr string
}

// Handle is an opened workspace.
type Handle struct {
	// Dir is the directory the agent works in, as the host sees it.
	Dir string
	// Label names the workspace in the report: the branch of a worktree, the
	// task address of a draft.
	Label string
	// Title is the task title the workspace knows (from the task source),
	// possibly empty.
	Title string
	// Text is the task statement the workspace knows, possibly empty.
	Text string

	// VG lease.
	Addr       string
	Generation int64
	Base       string
	// ExecDir is Dir as the vg tool sees it.
	ExecDir string
	// Session is the value the wrapper tells this task's agent by.
	Session string
}

// Result is what the agent hands in.
type Result struct {
	Title   string
	Summary string
}

// OutcomeKind is how a submission ended.
type OutcomeKind int

const (
	// Done: the work is handed in; the agent stops.
	Done OutcomeKind = iota
	// Fix: checks failed; Diagnostics go back to the model, and the same
	// lease is submitted again after its next turn.
	Fix
	// Stale: the lease belongs to someone else now; stop without retrying.
	Stale
)

func (k OutcomeKind) String() string {
	switch k {
	case Done:
		return "done"
	case Fix:
		return "fix"
	case Stale:
		return "stale"
	}
	return fmt.Sprintf("outcome(%d)", int(k))
}

// Outcome is the result of one submission.
type Outcome struct {
	Kind OutcomeKind
	// Next is the tool's own line about what to do next.
	Next string
	// Diagnostics is the text the model gets for a Fix.
	Diagnostics string
	// Revision is the revision the submission produced, if any.
	Revision string
	// Relet: the lease had expired and the submission took it again.
	Relet bool
}

// Workspace opens directories for agents and takes their work back.
type Workspace interface {
	// Kind is KindWorktree or KindVG.
	Kind() string
	// Open prepares the directory for task; ErrNothing and ErrHeld mean the
	// agent must not start.
	Open(ctx context.Context, t Task) (Handle, error)
	// Submit hands the work in h over.
	Submit(ctx context.Context, h Handle, r Result) (Outcome, error)
	// Close releases what Open took; the directory itself is kept.
	Close(ctx context.Context, h Handle) error
	// Note is a fixed sentence for the tool description and the system
	// prompt; it holds nothing that depends on the task, so every agent of a
	// run sends the same bytes.
	Note() string
}

// Loop statuses, as the session result records them.
const (
	// StatusChecksFailed: the checks still failed after the last resubmission.
	StatusChecksFailed = "checks_failed"
	// StatusStaleLease: the lease was lost; the work stays in the directory.
	StatusStaleLease = "stale_lease"
)

// Turn gives the model text as an ordinary user message and runs its turn;
// it returns the summary of the turn.
type Turn func(ctx context.Context, text string) (string, error)

// LoopResult is how SubmitLoop ended.
type LoopResult struct {
	Outcome Outcome
	// Resubmits counts submissions after the first.
	Resubmits int
	// Status is "" when the work was handed in, else StatusChecksFailed or
	// StatusStaleLease.
	Status string
	// Summary is the last turn's summary.
	Summary string
}

// SubmitLoop hands the work in h over. When the checks fail, their
// diagnostics go to turn and the same lease is submitted again, at most
// maxResubmits times; a stale lease stops at once. After a fixing turn its
// summary is handed in instead of r.Summary.
func SubmitLoop(ctx context.Context, ws Workspace, h Handle, r Result, turn Turn, maxResubmits int) (LoopResult, error) {
	if maxResubmits < 0 {
		maxResubmits = 0
	}
	lr := LoopResult{Summary: r.Summary}
	for {
		o, err := ws.Submit(ctx, h, r)
		if err != nil {
			return lr, err
		}
		lr.Outcome = o
		switch o.Kind {
		case Done:
			return lr, nil
		case Stale:
			lr.Status = StatusStaleLease
			return lr, nil
		}
		if lr.Resubmits >= maxResubmits {
			lr.Status = StatusChecksFailed
			return lr, nil
		}
		summary, err := turn(ctx, o.Diagnostics)
		if err != nil {
			return lr, err
		}
		lr.Resubmits++
		if strings.TrimSpace(summary) != "" {
			r.Summary, lr.Summary = summary, summary
		}
	}
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9]+`)

// Slug makes a short directory-safe name of a title.
func Slug(title string) string {
	s := strings.Trim(unsafeChars.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	if s == "" {
		s = "task"
	}
	return s
}

// Name is the directory name of task t: its number and slug.
func Name(t Task) string { return fmt.Sprintf("%02d-%s", t.Index+1, Slug(t.Title)) }

var addrRE = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// IsAddr reports whether s looks like a task address project/goal/task.
func IsAddr(s string) bool { return addrRE.MatchString(strings.TrimSpace(s)) }
