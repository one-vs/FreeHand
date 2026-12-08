package swarm

import (
	"errors"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/workspace"
)

// The report's reason: none for done and cancelled agents; the error, the
// Virtual Git answer after the model's text, or the summary otherwise — one
// line, clipped, secrets removed.
func TestReasonInTheReport(t *testing.T) {
	secrets := []string{"s3cr3t-value-123"}
	cases := []struct {
		r          Result
		want, deny []string
	}{
		{Result{Status: agent.StatusDone, Summary: "all good\n\nvg: submitted; all checks passed"}, nil, nil},
		{Result{Status: StatusCancelled, Err: errors.New("context canceled")}, nil, nil},
		{Result{Status: workspace.StatusStaleLease, Summary: "I renamed it.\n\nvg: STALE_LEASE: the lease belongs to another worker"},
			[]string{"vg: STALE_LEASE: the lease belongs to another worker"}, []string{"renamed"}},
		{Result{Status: workspace.StatusChecksFailed, Summary: "fixed, try 3\r\n\r\nvg: checks failed: fix the draft"},
			[]string{"vg: checks failed: fix the draft"}, []string{"fixed"}},
		{Result{Status: agent.StatusError, Summary: "vg task submit: exit 2: submitting ...\npanic: runtime error: nil\n\ngoroutine 1 [running]:"},
			[]string{"vg task submit: exit 2: submitting ... panic: runtime error: nil goroutine 1 [running]:"}, []string{"\n"}},
		{Result{Status: agent.StatusError, Err: errors.New("worktree: git worktree add: exit 128\nfatal: bad ref")},
			[]string{"worktree: git worktree add: exit 128 fatal: bad ref"}, nil},
		{Result{Status: StatusNothing, Summary: "vg: nothing to do: the goal is complete"},
			[]string{"vg: nothing to do: the goal is complete"}, nil},
		{Result{Status: agent.StatusError, Summary: "API said: invalid key s3cr3t-value-123 (Authorization: Bearer abcdefghijklmnop) " +
			"sk-proj-ABCDEFGH12345678 ghp_abcdefghijklmnopqrstuvwx VG_TOKEN=tok123456 password: hunter22 AKIAABCDEFGHIJKLMNOP " +
			"prompt_tokens: 10"},
			[]string{"invalid key [secret]", "Authorization: [secret]", "VG_TOKEN=[secret]", "password:[secret]", "prompt_tokens: 10"},
			[]string{"s3cr3t", "abcdefghijklmnop", "ABCDEFGH12345678", "ghp_", "tok123456", "hunter22", "AKIA"}},
		{Result{Status: agent.StatusError, Summary: strings.Repeat("é", 500)}, []string{strings.Repeat("é", ReasonMax-1) + "…"},
			[]string{strings.Repeat("é", ReasonMax)}},
	}
	for i, c := range cases {
		got := c.r.Reason(secrets)
		if c.want == nil && got != "" {
			t.Errorf("case %d (%s): reason %q", i, c.r.Status, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("case %d: %q lacks %q", i, got, w)
			}
		}
		for _, d := range c.deny {
			if strings.Contains(got, d) {
				t.Errorf("case %d: %q has %q", i, got, d)
			}
		}
		if len([]rune(got)) > ReasonMax {
			t.Errorf("case %d: %d characters", i, len([]rune(got)))
		}
	}
	// Format takes the secrets from the environment, as the vg workspace does
	t.Setenv("FH_REPORT_TEST_TOKEN", "env-secret-987654")
	rep := &Report{Kind: workspace.KindWorktree, Results: []Result{{Status: agent.StatusError, Task: "T", Branch: "b",
		Summary: "failed with env-secret-987654"}}}
	if out := rep.Format(); strings.Contains(out, "env-secret-987654") || !strings.Contains(out, "reason: failed with [secret]") {
		t.Fatalf("report:\n%s", out)
	}
}
