package swarm

import (
	"regexp"
	"slices"
	"strings"

	"github.com/one-vs/freehand-go/internal/agent"
)

// ReasonMax is how many characters of a reason the report shows.
const ReasonMax = 200

// Reason is why the agent ended as it did, in one short line for the report:
// empty when it is done or was cancelled; else its error, or the Virtual Git
// answer at the end of its summary ("vg: STALE_LEASE: ...", "vg: checks
// failed: ..."), or its summary. Known secret values (secrets) and text shaped
// like a credential are replaced by [secret].
func (r Result) Reason(secrets []string) string {
	if r.Status == agent.StatusDone || r.Status == StatusCancelled {
		return ""
	}
	var why string
	switch {
	case r.Err != nil:
		why = r.Err.Error()
	default:
		why = r.Summary
		paras := strings.Split(strings.ReplaceAll(why, "\r\n", "\n"), "\n\n")
		if last := strings.TrimSpace(paras[len(paras)-1]); strings.HasPrefix(last, "vg: ") {
			why = last
		}
	}
	why = Redact(strings.Join(strings.Fields(why), " "), secrets)
	if r := []rune(why); len(r) > ReasonMax {
		why = string(r[:ReasonMax-1]) + "…"
	}
	return why
}

// credential matches text shaped like a credential: a bearer token, API keys
// of common services, and a secret-named parameter with its value.
var credential = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}` +
	`|\bsk-[A-Za-z0-9_-]{8,}` +
	`|\b(?:ghp|gho|ghs|ghu|github_pat)_[A-Za-z0-9_]{8,}` +
	`|\bxox[abposr]-[A-Za-z0-9-]{8,}` +
	`|\bAKIA[0-9A-Z]{16}\b` +
	`|\b[A-Za-z0-9_]*(?:token|secret|password|passwd|api_?key)\s*[=:]\s*[^\s,;&'"]+`)

// Redact replaces the values in secrets (at least 4 characters) and text
// shaped like a credential in s by [secret].
func Redact(s string, secrets []string) string {
	// a secret that is part of a longer one must not be replaced first
	secrets = slices.Clone(secrets)
	slices.SortStableFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	for _, sec := range secrets {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, "[secret]")
		}
	}
	return credential.ReplaceAllStringFunc(s, func(m string) string {
		if i := strings.IndexAny(m, "=:"); i > 0 && !strings.HasPrefix(strings.ToLower(m), "bearer") &&
			!strings.HasPrefix(strings.ToLower(m), "sk-") {
			return strings.TrimRight(m[:i+1], " ") + "[secret]"
		}
		return "[secret]"
	})
}
