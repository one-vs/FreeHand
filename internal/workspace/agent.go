package workspace

import (
	"context"
	"fmt"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/tidwall/gjson"
)

// HandIn submits the work of a finished headless run of a: when the run ended
// done, the draft is handed in with SubmitLoop, failed checks going back to
// the model as an ordinary user message (the transcript stays append-only)
// with the same lease. The run's result (log/result.md, meta.json) is
// rewritten with the final status: "done" when the work was taken,
// StatusChecksFailed or StatusStaleLease otherwise, and the turn's own status
// when a fixing turn did not end with a reply. Worktree work is taken as it
// is, so a's result is left unchanged.
func HandIn(ctx context.Context, ws Workspace, h Handle, a *agent.Agent, title string, maxResubmits int) (string, string, error) {
	meta := gjson.ParseBytes(a.Meta())
	status, summary := meta.Get("status").String(), meta.Get("finish_summary").String()
	if ws == nil || ws.Kind() == KindWorktree || status != agent.StatusDone {
		return status, summary, nil
	}
	turnStatus := ""
	turn := func(ctx context.Context, text string) (string, error) {
		st, sum, err := a.Submit(ctx, text, nil)
		if err != nil {
			return "", err
		}
		if st != agent.StatusReplied && st != agent.StatusDone {
			turnStatus = st
			return sum, fmt.Errorf("the fixing turn ended %s", st)
		}
		return sum, nil
	}
	lr, err := SubmitLoop(ctx, ws, h, Result{Title: title, Summary: summary}, turn, maxResubmits)
	switch {
	case turnStatus != "":
		status, summary = turnStatus, lr.Summary
	case err != nil:
		if ctx.Err() != nil {
			return status, summary, err
		}
		status, summary = agent.StatusError, err.Error()
	case lr.Status != "":
		status, summary = lr.Status, lr.Summary+"\n\nvg: "+lr.Outcome.Next
	default:
		status, summary = agent.StatusDone, lr.Summary+"\n\nvg: "+lr.Outcome.Next
		if lr.Outcome.Revision != "" {
			summary += " (revision " + lr.Outcome.Revision + ")"
		}
	}
	if ferr := a.Finish(status, summary); ferr != nil {
		return status, summary, ferr
	}
	return status, summary, nil
}
