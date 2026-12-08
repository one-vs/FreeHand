package snapshots

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Sessions sharing a folder share its snapshot store and take turns on its
// lock: 16 checkpoints started at once all succeed, each in its own session's
// list. It notes how long each waited, against 16 folders of one session
// each (F-3d). FREEHAND_SNAPSHOT_FILES sets the folder size (default 200; the numbers in spec/log.md F-3d are for 2000).
func TestSharedFolderCheckpoints(t *testing.T) {
	_, _ = setup(t) // skips without git; sets FREEHAND_HOME
	files := 200
	if n, err := strconv.Atoi(os.Getenv("FREEHAND_SNAPSHOT_FILES")); err == nil && n > 0 {
		files = n
	}
	const sessions = 16
	fill := func(dir string) {
		for i := range files {
			write(t, dir, fmt.Sprintf("src/d%03d/f%05d.txt", i/100, i), fmt.Sprintf("file %d\n", i))
		}
	}
	measure := func(shared bool) (single, median, worst time.Duration) {
		var works []string
		if shared {
			w := t.TempDir()
			fill(w)
			works = slices.Repeat([]string{w}, sessions)
		} else {
			for range sessions {
				w := t.TempDir()
				fill(w)
				works = append(works, w)
			}
		}
		snaps := make([]*Snapshots, sessions)
		for i := range snaps {
			snaps[i] = New(t.TempDir(), works[i])
		}
		// every session takes a checkpoint first, one after another, as after
		// its first turn: the first one of a store reads every file
		for _, s := range snaps {
			if s.Checkpoint("warm") == "" {
				t.Fatalf("warm-up: %s", s.Disabled)
			}
		}
		write(t, works[0], "changed.txt", "x\n")
		t0 := time.Now()
		if snaps[0].Checkpoint("alone") == "" {
			t.Fatal(snaps[0].Disabled)
		}
		single = time.Since(t0)
		took := make([]time.Duration, sessions)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, s := range snaps {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				t0 := time.Now()
				if s.Checkpoint(fmt.Sprintf("turn %d", i)) == "" {
					t.Errorf("session %d: %s", i, s.Disabled)
				}
				took[i] = time.Since(t0)
			}()
		}
		close(start)
		wg.Wait()
		for i, s := range snaps {
			e := s.Entries()
			if len(e) == 0 || e[len(e)-1].Label != fmt.Sprintf("turn %d", i) {
				t.Fatalf("session %d: entries %+v", i, e)
			}
		}
		slices.Sort(took)
		return single, took[sessions/2], took[sessions-1]
	}
	s1, m1, w1 := measure(true)
	s2, m2, w2 := measure(false)
	t.Logf("%d files, %d sessions starting a turn at once — one folder: checkpoint alone %v, median %v, last %v; "+
		"%d folders: alone %v, median %v, last %v", files, sessions,
		s1.Round(time.Millisecond), m1.Round(time.Millisecond), w1.Round(time.Millisecond), sessions,
		s2.Round(time.Millisecond), m2.Round(time.Millisecond), w2.Round(time.Millisecond))
}
