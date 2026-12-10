package server

import (
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/control"
)

// DefaultSessionIdle is how long an open session may sit unused before the
// server closes it (settings key session_idle_close_min; 0 keeps every
// session open).
const DefaultSessionIdle = 30 * time.Minute

// opened is what the server remembers of its open sessions besides the
// sessions themselves.
type opened struct {
	// used is when a request last reached each open session.
	used map[string]time.Time
	// seq is the last event number of each session closed while idle: a new
	// opening continues after it.
	seq map[string]int64
	// closing holds the sessions being closed while idle or being deleted;
	// opening one again waits for the channel.
	closing map[string]chan struct{}
	// closed counts sessions closed while idle.
	closed int64
}

// touch notes that a request reached sid; the caller holds s.mu.
func (s *Server) touch(sid string, now time.Time) {
	if s.open.used == nil {
		s.open.used = map[string]time.Time{}
	}
	s.open.used[sid] = now
}

// waitClosing waits while sid is being closed as idle; the caller holds s.mu,
// which is released while waiting.
func (s *Server) waitClosing(sid string) {
	for {
		ch, ok := s.open.closing[sid]
		if !ok {
			return
		}
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
	}
}

// CloseIdle closes every open session nothing has used for at least idle as
// of now: no turn, shell command, waiting message or turn of another process,
// no open event stream, no running terminal of the workbench, and no request
// or event for that long. Its files stay; the next request opens it again. It
// returns the ids of the sessions it closed.
func (s *Server) CloseIdle(now time.Time, idle time.Duration) []string {
	if idle <= 0 {
		return nil
	}
	s.mu.Lock()
	type cand struct {
		sid string
		c   *control.Session
	}
	var cands []cand
	for sid, c := range s.sessions {
		if now.Sub(s.open.used[sid]) >= idle {
			cands = append(cands, cand{sid, c})
		}
	}
	s.mu.Unlock()
	var gone []*control.Session
	var ids []string
	for _, x := range cands {
		if x.c.IdleFor(now) < idle || s.terminalsOf(x.sid) {
			continue
		}
		s.mu.Lock()
		// still the same session, still unused (a request may have come meanwhile)
		if s.sessions[x.sid] != x.c || now.Sub(s.open.used[x.sid]) < idle || x.c.IdleFor(now) < idle {
			s.mu.Unlock()
			continue
		}
		delete(s.sessions, x.sid)
		delete(s.open.used, x.sid)
		if s.open.seq == nil {
			s.open.seq = map[string]int64{}
		}
		if s.open.closing == nil {
			s.open.closing = map[string]chan struct{}{}
		}
		s.open.seq[x.sid] = x.c.Events.Seq()
		s.open.closing[x.sid] = make(chan struct{})
		s.open.closed++
		s.mu.Unlock()
		gone = append(gone, x.c)
		ids = append(ids, x.sid)
	}
	var wg sync.WaitGroup
	for i, c := range gone {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Close()
			s.mu.Lock()
			close(s.open.closing[ids[i]])
			delete(s.open.closing, ids[i])
			s.mu.Unlock()
		}()
	}
	wg.Wait()
	for _, sid := range ids {
		s.logger().Info("session closed while idle", "session", sid, "idle_s", int(idle.Seconds()))
	}
	return ids
}

// closeIdleEvery is how often idle sessions are looked for: a quarter of the
// limit, at most a minute.
func closeIdleEvery(idle time.Duration) time.Duration {
	return min(max(idle/4, time.Second), time.Minute)
}

// closeIdleLoop closes idle sessions until stop is closed.
func (s *Server) closeIdleLoop(stop <-chan struct{}) {
	idle := s.Limits.SessionIdle
	if idle <= 0 {
		return
	}
	t := time.NewTicker(closeIdleEvery(idle))
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			s.CloseIdle(now, idle)
		}
	}
}
