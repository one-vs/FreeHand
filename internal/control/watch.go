package control

import (
	"errors"
	"os"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

// watchEvery is how often the journal is looked at for what another Freehand
// process does with this session.
const watchEvery = 500 * time.Millisecond

func journalSize(dir string) int64 {
	st, err := os.Stat(home.Session(dir).Journal())
	if err != nil {
		return 0
	}
	return st.Size()
}

// lockedElsewhere is whether another process runs a turn of this session now:
// it holds the session's lock. Never asked while a turn of this one runs.
func (s *Session) lockedElsewhere() bool {
	l, err := home.TryLock(home.Session(s.Dir).Lock())
	if errors.Is(err, home.ErrLocked) {
		return true
	}
	if err == nil {
		_ = l.Unlock()
	}
	return false
}

// mine counts what this process wrote to the journal as not another's work.
func (s *Session) mine() { s.journal = journalSize(s.Dir) }

// watch follows another process's turn: when the journal grows while nothing
// runs here, the page gets the session again as it now is ("external"), with
// whether that turn still runs; once it ends, this agent takes up its
// transcript, so the next message here goes on from it.
func (s *Session) watch() {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
		}
		select {
		case s.inbox <- s.look:
		case <-s.quit:
			return
		}
	}
}

// look is one look of watch, on the actor.
func (s *Session) look() {
	s.mu.Lock()
	busy, was := s.busy, s.elsewhere
	s.mu.Unlock()
	if busy {
		return
	}
	size := journalSize(s.Dir)
	if size == s.journal && !was {
		return
	}
	now := s.lockedElsewhere()
	if size == s.journal && now == was {
		return
	}
	shown := History(s.Dir)
	s.sugg.cancel(nil)
	s.journal = size
	var since any
	if now {
		since = session.Now()
		for i := len(shown) - 1; i >= 0; i-- {
			if shown[i]["type"] == "user" && shown[i]["queued"] != true {
				if at, ok := shown[i]["at"]; ok && at != nil {
					since = at
				}
				break
			}
		}
	} else {
		s.ag.Sync()
		s.fresh = s.fresh && len(s.ag.Items()) == 0
		s.refresh()
	}
	s.mu.Lock()
	s.suggestionTurn = nil
	s.elsewhere, s.elsewhereSince = now, since
	s.mu.Unlock()
	s.Emit(Event{"type": "external", "state": s.State(), "history": shown, "done": was && !now})
}
