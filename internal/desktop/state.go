// Package desktop is Freehand's desktop window: the browser interface's server
// running in this process, shown in the system WebView, with what the page
// cannot do by itself (folders, menu, notifications, updates).
package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Bounds is where the window was.
type Bounds struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// State is what the app keeps between starts: the folder last worked in,
// where the window was, the page's place and the person's shortcuts.
type State struct {
	Folder    *string           `json:"folder,omitempty"`
	Bounds    *Bounds           `json:"bounds,omitempty"`
	Session   string            `json:"session,omitempty"`
	Shortcuts map[string]string `json:"shortcuts,omitempty"`
}

// Store reads and writes state.json in dir.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore keeps the app's state in dir.
func NewStore(dir string) *Store { return &Store{dir: dir} }

// Dir is where the store keeps its files.
func (s *Store) Dir() string { return s.dir }

func (s *Store) path() string { return filepath.Join(s.dir, "state.json") }

// Read is the kept state; an empty one on the first start.
func (s *Store) Read() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read()
}

func (s *Store) read() State {
	var st State
	raw, err := os.ReadFile(s.path())
	if err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

// Update changes the kept state with fn; a failure to write is not worth
// stopping for.
func (s *Store) Update(fn func(*State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.read()
	fn(&st)
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	if os.MkdirAll(s.dir, 0o700) != nil {
		return
	}
	tmp := s.path() + ".tmp"
	if os.WriteFile(tmp, append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(tmp, s.path())
	}
}

func isFolder(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// SelectedFolder is the folder chosen last, when it still exists.
func (s *Store) SelectedFolder() string {
	st := s.Read()
	if st.Folder != nil && isFolder(*st.Folder) {
		return *st.Folder
	}
	return ""
}

// LastFolder is where a new server starts: the folder chosen last, else home.
func (s *Store) LastFolder() string {
	if f := s.SelectedFolder(); f != "" {
		return f
	}
	h, _ := os.UserHomeDir()
	return h
}

// RememberFolder keeps folder (empty: none chosen) when it is one.
func (s *Store) RememberFolder(folder string, clear bool) {
	if clear {
		s.Update(func(st *State) { st.Folder = nil })
		return
	}
	if isFolder(folder) {
		s.Update(func(st *State) { st.Folder = &folder })
	}
}
