package snapshots

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// PreviewRow is what rewinding would do to one file: its status and line counts,
// and whether someone else's change in it is kept or in conflict with the turns'
// own edits.
type PreviewRow struct {
	Path     string `json:"path"`
	Status   string `json:"status"`
	Kept     bool   `json:"kept"`
	Conflict bool   `json:"conflict"`
	Binary   bool   `json:"binary"`
	Added    int    `json:"added"`
	Deleted  int    `json:"deleted"`
}

// PreviewRestoreTo is what RestoreTo(commit) would do to each file, without doing it.
func (s *Snapshots) PreviewRestoreTo(commit string) ([]PreviewRow, error) {
	var rows []PreviewRow
	err := s.locked(func() error {
		entries := s.Entries()
		at := len(entries)
		for i, e := range entries {
			if e.Commit == commit {
				at = i
				break
			}
		}
		nowC, steps, err := s.plan(entries[at:])
		if errors.Is(err, errNoEnd) {
			return &Error{"These checkpoints have no recorded turn end. Use Git to restore reviewed files."}
		}
		if err != nil {
			return err
		}
		paths := make([]string, len(steps))
		for i, st := range steps {
			paths[i] = st.path
		}
		current, err := s.tree(nowC, paths)
		if err != nil {
			return err
		}
		changes := make([]Change, len(steps))
		for i, st := range steps {
			changes[i] = Change{status(current[st.path], st.result), st.path}
		}
		if err := s.checkRestore(changes); err != nil {
			return err
		}
		// line counts of files taken from a commit, one diff per source commit
		stats := map[string]FileDiff{}
		bySource := map[string][]string{}
		var order []string
		for _, st := range steps {
			if st.result.merged {
				continue
			}
			if _, ok := bySource[st.source]; !ok {
				order = append(order, st.source)
			}
			bySource[st.source] = append(bySource[st.source], st.path)
		}
		for _, source := range order {
			files, err := s.numstat(nowC, source, bySource[source])
			if err != nil {
				return err
			}
			for _, f := range files {
				stats[f.Path] = f
			}
		}
		rows = make([]PreviewRow, 0, len(steps))
		for i, st := range steps {
			row := PreviewRow{Path: st.path, Status: changes[i].Status, Kept: st.how == "kept",
				Conflict: st.how == "conflict"}
			if st.result.merged {
				old := s.text(current[st.path])
				row.Added, row.Deleted = lineCounts(old, st.result.data)
			} else if f, ok := stats[st.path]; ok {
				row.Binary, row.Added, row.Deleted = f.Binary, f.Added, f.Deleted
			}
			rows = append(rows, row)
		}
		return nil
	})
	return rows, err
}

// numstat is the line counts of paths between two commits.
func (s *Snapshots) numstat(from, to string, paths []string) ([]FileDiff, error) {
	var files []FileDiff
	for i := 0; i < len(paths); i += 200 {
		j := min(i+200, len(paths))
		args := []string{"diff", "--numstat", "--no-renames", "-z", from, to, "--"}
		for _, p := range paths[i:j] {
			args = append(args, ":(literal)"+p)
		}
		out, err := s.git(args...)
		if err != nil {
			return nil, err
		}
		for _, row := range strings.Split(out, "\x00") {
			added, rest, _ := strings.Cut(row, "\t")
			deleted, p, _ := strings.Cut(rest, "\t")
			if p == "" {
				continue
			}
			a, _ := strconv.Atoi(added)
			d, _ := strconv.Atoi(deleted)
			files = append(files, FileDiff{Path: p, Binary: added == "-", Added: a, Deleted: d})
		}
	}
	return files, nil
}

// lineCounts is how many lines going from old to new adds and deletes.
func lineCounts(old, new []byte) (added, deleted int) {
	a, b := splitLines(old), splitLines(new)
	for len(a) > 0 && len(b) > 0 && bytes.Equal(a[0], b[0]) {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && bytes.Equal(a[len(a)-1], b[len(b)-1]) {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a) == 0 || len(b) == 0 || len(a)*len(b) > 25_000_000 {
		return len(b), len(a)
	}
	// longest common subsequence, one row at a time
	prev, cur := make([]int, len(b)+1), make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			switch {
			case bytes.Equal(a[i-1], b[j-1]):
				cur[j] = prev[j-1] + 1
			case prev[j] >= cur[j-1]:
				cur[j] = prev[j]
			default:
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	common := prev[len(b)]
	return len(b) - common, len(a) - common
}

// splitLines splits at \n, \r\n and \r, without the line ends.
func splitLines(data []byte) [][]byte {
	var lines [][]byte
	for len(data) > 0 {
		i := bytes.IndexAny(data, "\r\n")
		if i < 0 {
			lines = append(lines, data)
			break
		}
		lines = append(lines, data[:i])
		if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			i++
		}
		data = data[i+1:]
	}
	return lines
}
