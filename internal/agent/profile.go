package agent

import (
	"strings"

	"github.com/one-vs/freehand-go/internal/tool"
)

// Profile names, as the session config key "profile" takes them.
const (
	ProfileCloud       = "cloud"
	ProfileLocalEngine = "local-engine"
)

// Profile selects how the loop treats the transcript and the model's context.
// The cloud profile is the default: the model manages its context by editing
// transcript.json, and compaction is available on request. A local inference
// engine that caches by exact token prefix needs the history append-only instead.
type Profile struct {
	Name string // "cloud" | "local-engine"
	// AppendOnly: edits of transcript.json are not adopted; items once sent are
	// never changed or removed.
	AppendOnly bool
	// StaticPrompt: the system prompt is used without substitutions, so its bytes
	// do not depend on the session.
	StaticPrompt bool
	// Checkpoint replaces compaction when set (nil in the cloud profile).
	Checkpoint *CheckpointPolicy
	// Filter configures the bash output filter; the zero value keeps the
	// default (cleanup and truncation in the middle). The session config key
	// "output_filter" is applied over it.
	Filter tool.FilterConfig
	// TrainLog writes log/train.jsonl.
	TrainLog bool
}

// CheckpointPolicy says when the history is restarted from a summary.
type CheckpointPolicy struct {
	// Ratio of the context window at which a checkpoint is made.
	Ratio float64
	// Window is the context window in tokens used when the config has no
	// "context_window"; 0 falls back to the model catalog. With no window known,
	// only an exhausted KV cache causes a checkpoint.
	Window int64
	// MaxSummaryChars caps the summary kept in the new chain (default 8000).
	MaxSummaryChars int
	// MaxSummaryTokens caps the summary reply (default 2048).
	MaxSummaryTokens int64
}

// CloudProfile is the default profile.
var CloudProfile = Profile{Name: ProfileCloud}

// LocalEngineProfile is the profile of a local inference engine that caches by
// exact prefix: append-only history, a static prompt, checkpoints at 80% of the
// context window, the local-engine output filter and the training log.
func LocalEngineProfile() Profile {
	return Profile{
		Name:         ProfileLocalEngine,
		AppendOnly:   true,
		StaticPrompt: true,
		Checkpoint:   &CheckpointPolicy{Ratio: 0.8},
		Filter:       tool.DefaultFilterConfig(tool.ProfileLocalEngine),
		TrainLog:     true,
	}
}

// ProfileByName returns the named profile; ok is false for an unknown name.
func ProfileByName(name string) (Profile, bool) {
	switch strings.TrimSpace(name) {
	case "", ProfileCloud:
		return CloudProfile, true
	case ProfileLocalEngine:
		return LocalEngineProfile(), true
	}
	return CloudProfile, false
}

// reloads reports whether edits of transcript.json are adopted.
func (p Profile) reloads() bool { return !p.AppendOnly }

// compacts reports whether opt-in compaction may run.
func (p Profile) compacts() bool { return p.Checkpoint == nil }

// filters reports whether Filter is set.
func (p Profile) filters() bool {
	f := p.Filter
	return f.MaxChars != 0 || f.MaxLines != 0 || f.MaxBytes != 0 || len(f.Patterns) > 0 || len(f.Command) > 0
}

func (p Profile) filterProfile() tool.FilterProfile {
	if p.Name == ProfileLocalEngine {
		return tool.ProfileLocalEngine
	}
	return tool.ProfileCloud
}
