// Package home describes the on-disk layout under $FREEHAND_HOME and provides the
// primitives every writer of that tree uses: atomic file replacement, JSON laid out
// the way the files are stored, and cross-process file locks.
package home

import (
	"os"
	"path/filepath"
)

// EnvHome names the environment variable that overrides the home directory.
const EnvHome = "FREEHAND_HOME"

// Dir returns the home directory: $FREEHAND_HOME when set and non-empty, else
// ~/.freehand. When the user's home directory cannot be determined, ".freehand"
// relative to the working directory is returned.
func Dir() string {
	if d := os.Getenv(EnvHome); d != "" {
		return d
	}
	u, err := os.UserHomeDir()
	if err != nil || u == "" {
		return ".freehand"
	}
	return filepath.Join(u, ".freehand")
}

// File and directory names inside the home directory.
const (
	ConfigFile     = "config.json"
	ConfigLockFile = "config.lock"
	AuthFile       = "auth.json"
	ModelsFile     = "models.json"
	WebFile        = "web.json"
	WorkbenchFile  = "workbench.sqlite3"
	SessionsDir    = "sessions"
	TraceDir       = "trace"
	SnapshotsDir   = "snapshots"
	WorktreesDir   = "worktrees"
	WorkspacesDir  = "workspaces"
	TrashDir       = "trash"
)

// Path joins elem onto the home directory.
func Path(elem ...string) string { return filepath.Join(append([]string{Dir()}, elem...)...) }

// ConfigPath is the user's settings file.
func ConfigPath() string { return Path(ConfigFile) }

// ConfigLockPath is the lock file that serialises read-modify-write of config.json and models.json.
func ConfigLockPath() string { return Path(ConfigLockFile) }

// AuthPath is the credentials file (written with mode 0600).
func AuthPath() string { return Path(AuthFile) }

// ModelsPath is the model metadata cache.
func ModelsPath() string { return Path(ModelsFile) }

// WebPath is the web server state file.
func WebPath() string { return Path(WebFile) }

// WorkbenchPath is the workbench database.
func WorkbenchPath() string { return Path(WorkbenchFile) }

// SessionsPath is the directory holding one directory per session.
func SessionsPath() string { return Path(SessionsDir) }

// SessionPath is the directory of session id.
func SessionPath(id string) string { return Path(SessionsDir, id) }

// TracePath is the request trace directory.
func TracePath() string { return Path(TraceDir) }

// SnapshotsPath is the file snapshot directory.
func SnapshotsPath() string { return Path(SnapshotsDir) }

// WorktreesPath is the directory of git worktrees made for sessions.
func WorktreesPath() string { return Path(WorktreesDir) }

// WorkspacesPath is the directory of working folders made for sessions without one.
func WorkspacesPath() string { return Path(WorkspacesDir) }

// TrashPath is the directory trashed sessions are moved to.
func TrashPath() string { return Path(TrashDir) }

// Session describes the layout of one session directory.
type Session string

// Dir returns the session directory itself.
func (s Session) Dir() string { return string(s) }

// Prompt is the system prompt file.
func (s Session) Prompt() string { return filepath.Join(string(s), "prompt.md") }

// Config is the session's config.json.
func (s Session) Config() string { return filepath.Join(string(s), "config.json") }

// Info is session.json (cwd, created, mode).
func (s Session) Info() string { return filepath.Join(string(s), "session.json") }

// Transcript is transcript.json, the items in the provider's native format.
func (s Session) Transcript() string { return filepath.Join(string(s), "transcript.json") }

// LogDir is the log directory.
func (s Session) LogDir() string { return filepath.Join(string(s), "log") }

// Journal is the append-only event journal.
func (s Session) Journal() string { return filepath.Join(string(s), "log", "journal.jsonl") }

// StateDir is the hidden state directory.
func (s Session) StateDir() string { return filepath.Join(string(s), ".state") }

// Meta is the counters-and-hashes file.
func (s Session) Meta() string { return filepath.Join(string(s), ".state", "meta.json") }

// LastGood is the copy of the last transcript the API accepted.
func (s Session) LastGood() string {
	return filepath.Join(string(s), ".state", "transcript.last_good.json")
}

// LastError is the text of the last model error.
func (s Session) LastError() string { return filepath.Join(string(s), ".state", "last_error.txt") }

// Lock is the lock file held while a process runs the session.
func (s Session) Lock() string { return filepath.Join(string(s), ".state", "session.lock") }
