package agent

import "time"

// Progress updates are opt-in (config progress_updates): the prompt asks for short
// updates, and a reminder rides an existing model request after a stretch of
// silence; it never starts a request of its own.

const progressPrompt = `
## Progress updates
Before your first tool call, state in one sentence what you are about to do. While working, give short updates at
key moments: when you find something, change direction, or hit a blocker. Brief is good; silent is not. One sentence
per update is almost always enough. Use the person's language.
Share useful findings, decisions and next steps, not your internal deliberation. Group related operations into one
update rather than narrating each tool call. Do not invent progress or repeat an update when nothing has changed.
Before a lengthy operation, briefly say what you are doing and why. If work remains, include your update with the
next tool call in the same response: a reply without a tool call ends your turn. Finish with the result, not a promise
to keep working.
`

const progressReminder = "[harness] The user hasn't heard from you in a while. As you continue, keep them updated when there's " +
	"something to tell: a finding, a change of plan, or a blocker. One short sentence is enough; don't " +
	"narrate internal deliberation or invent progress. If work remains, include the update with your next " +
	"tool call in the same response."

const (
	silentResponses = 5
	silentFor       = 60 * time.Second
	maxReminders    = 3
)

// reminder is one user turn's silence budget. Tool output and reasoning are not
// user-facing progress reports.
type reminder struct {
	clock  func() time.Time
	since  time.Time
	silent int
	sent   int
}

func newReminder(clock func() time.Time) *reminder {
	return &reminder{clock: clock, since: clock()}
}

func (r *reminder) observe(text string) {
	if trimSpace(text) != "" {
		r.since = r.clock()
		r.silent, r.sent = 0, 0
	} else {
		r.silent++
	}
}

func (r *reminder) note() string {
	if r.silent == 0 || r.sent >= maxReminders {
		return ""
	}
	if r.silent < silentResponses && r.clock().Sub(r.since) < silentFor {
		return ""
	}
	r.sent++
	// Re-armed from this reminder, so time-based reminders cannot pile up.
	r.silent = 0
	r.since = r.clock()
	return progressReminder
}
