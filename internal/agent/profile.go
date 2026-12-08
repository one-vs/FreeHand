package agent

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
	// TrainLog writes log/train.jsonl.
	TrainLog bool
}

// CheckpointPolicy says when the history is restarted from a summary.
type CheckpointPolicy struct {
	// Ratio of the context window at which a checkpoint is made.
	Ratio float64
}

// CloudProfile is the default profile.
var CloudProfile = Profile{Name: "cloud"}

// reloads reports whether edits of transcript.json are adopted.
func (p Profile) reloads() bool { return !p.AppendOnly }

// compacts reports whether opt-in compaction may run.
func (p Profile) compacts() bool { return p.Checkpoint == nil }
