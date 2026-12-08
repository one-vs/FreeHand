package home

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TrashedAtFile is the file a trashed session gets, whose time says when.
const TrashedAtFile = ".trashed-at"

// GCOptions say what GC removes.
type GCOptions struct {
	// Days: trash, command output and (with Traces) traces older than this go.
	Days float64
	// DryRun only reports.
	DryRun bool
	// Traces also removes the request traces of sessions idle for Days, not
	// only those of sessions that are gone.
	Traces bool
	// Git packs the snapshot repositories (git gc --auto).
	Git bool
}

// Removed is one thing GC removed (or would remove).
type Removed struct {
	Label string
	Bytes int64
}

// GCReport is what GC did.
type GCReport struct {
	Removed []Removed
	Freed   int64
}

// GC reclaims disk space under the home directory: trash older than Days,
// traces of sessions that are gone (and with Traces of idle ones), command
// output of sessions idle for Days, snapshot repositories whose folder is
// gone, and rotated web.log files.
func GC(o GCOptions) GCReport {
	cutoff := time.Now().Add(-time.Duration(max(0, o.Days) * 86400 * float64(time.Second)))
	var rep GCReport
	remove := func(path, label string) {
		size := DirBytes(path)
		rep.Freed += size
		rep.Removed = append(rep.Removed, Removed{Label: label, Bytes: size})
		if !o.DryRun {
			_ = os.RemoveAll(path)
		}
	}
	trashed := map[string]bool{}
	if ents, err := os.ReadDir(TrashPath()); err == nil {
		for _, e := range ents {
			p := filepath.Join(TrashPath(), e.Name())
			when := time.Time{}
			if st, err := os.Stat(filepath.Join(p, TrashedAtFile)); err == nil {
				when = st.ModTime()
			} else if st, err := os.Stat(p); err == nil {
				when = st.ModTime()
			}
			if when.Before(cutoff) {
				remove(p, "trash/"+e.Name())
				continue
			}
			trashed[e.Name()] = true
			if i := strings.LastIndex(e.Name(), "-"); i > 0 {
				tail := e.Name()[i+1:]
				if _, err := strconv.Atoi(tail); err == nil && len(tail) == 10 {
					trashed[e.Name()[:i]] = true
				}
			}
		}
	}
	known := map[string]bool{}
	for k := range trashed {
		known[k] = true
	}
	sessEnts, _ := os.ReadDir(SessionsPath())
	idle := map[string]bool{}
	for _, e := range sessEnts {
		if !e.IsDir() {
			continue
		}
		known[e.Name()] = true
		d := SessionPath(e.Name())
		var mtime time.Time
		if st, err := os.Stat(Session(d).Meta()); err == nil {
			mtime = st.ModTime()
		} else if st, err := os.Stat(d); err == nil {
			mtime = st.ModTime()
		} else {
			continue
		}
		idle[e.Name()] = mtime.Before(cutoff)
	}
	if ents, err := os.ReadDir(TracePath()); err == nil {
		for _, e := range ents {
			switch {
			case !e.IsDir():
			case !known[e.Name()]:
				remove(filepath.Join(TracePath(), e.Name()), "trace/"+e.Name()+" (orphaned)")
			case o.Traces && idle[e.Name()]:
				remove(filepath.Join(TracePath(), e.Name()), "trace/"+e.Name()+" (idle)")
			}
		}
	}
	for _, e := range sessEnts { // files a process killed in the middle of a write left behind
		if !e.IsDir() {
			continue
		}
		d := SessionPath(e.Name())
		for _, pattern := range []string{filepath.Join(d, ".*.tmp"), filepath.Join(d, ".state", ".*.tmp")} {
			left, _ := filepath.Glob(pattern)
			for _, p := range left {
				if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > time.Hour {
					rel, _ := filepath.Rel(Dir(), p)
					remove(p, filepath.ToSlash(rel)+" (unfinished write)")
				}
			}
		}
	}
	for _, e := range sessEnts {
		if !idle[e.Name()] {
			continue
		}
		out := filepath.Join(SessionPath(e.Name()), "log", "outputs")
		if files, err := os.ReadDir(out); err == nil && len(files) > 0 {
			remove(out, "sessions/"+e.Name()+"/log/outputs")
		}
	}
	if ents, err := os.ReadDir(SnapshotsPath()); err == nil {
		_, gitErr := exec.LookPath("git")
		for _, e := range ents {
			repo := filepath.Join(SnapshotsPath(), e.Name())
			if !e.IsDir() {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(repo, "workdir")); err == nil {
				target := strings.TrimSpace(string(b))
				st, _ := os.Stat(repo)
				if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) && st != nil && st.ModTime().Before(cutoff) {
					remove(repo, "snapshots/"+e.Name()+" (missing workdir)")
					continue
				}
			}
			if _, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil && o.Git && !o.DryRun && gitErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				_ = exec.CommandContext(ctx, "git", "--git-dir="+repo, "gc", "--auto", "--quiet").Run()
				cancel()
			}
		}
	}
	logs, _ := filepath.Glob(Path("web.log.*"))
	sort.Strings(logs)
	for _, l := range logs {
		remove(l, filepath.Base(l))
	}
	return rep
}

// Reclaimable is how many bytes GC could free at most: trash, traces, command
// output and rotated logs.
func Reclaimable() int64 {
	n := DirBytes(TrashPath()) + DirBytes(TracePath())
	sessEnts, _ := os.ReadDir(SessionsPath())
	for _, e := range sessEnts {
		if e.IsDir() {
			n += DirBytes(filepath.Join(SessionPath(e.Name()), "log", "outputs"))
		}
	}
	logs, _ := filepath.Glob(Path("web.log.*"))
	for _, l := range logs {
		n += DirBytes(l)
	}
	return n
}

// AutoGCSteps are the ages (days) automatic GC goes down through until what
// can be reclaimed is under the threshold; output of the last day is kept.
var AutoGCSteps = []float64{30, 7, 1}

// AutoGC runs GC when Reclaimable exceeds limit bytes (limit < 1: never),
// with ever younger cut-offs until it no longer does. ran reports whether it
// removed anything.
func AutoGC(limit int64) (rep GCReport, ran bool) {
	if limit < 1 || Reclaimable() <= limit {
		return rep, false
	}
	for _, days := range AutoGCSteps {
		r := GC(GCOptions{Days: days, Traces: true})
		rep.Removed = append(rep.Removed, r.Removed...)
		rep.Freed += r.Freed
		if Reclaimable() <= limit {
			break
		}
	}
	return rep, len(rep.Removed) > 0
}

// DirBytes is the size of a file, or of everything under a directory.
func DirBytes(path string) int64 {
	var n int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
