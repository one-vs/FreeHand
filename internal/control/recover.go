package control

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Log is where a session reports what the person does not see: recovered
// panics and failures of background work. It discards by default.
var Log = slog.New(slog.DiscardHandler)

// safely runs f and turns a panic in it into an error, so that one bad command
// or turn does not end the process with every other session in it.
func safely(where string, f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error in %s: %v", where, r)
			Log.Error("panic recovered", "where", where, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
	}()
	f()
	return nil
}

// recovered reports a panic of a function the actor ran for a turn (not for a
// command, whose sender gets the error): the session says so, and if no turn
// runs any more it goes idle rather than stay busy for good.
func (s *Session) recovered(err error) {
	s.Emit(Event{"type": "error", "error": err.Error()})
	if s.cancel != nil {
		return // a turn still runs; its end makes the session idle
	}
	s.mu.Lock()
	stuck := s.busy
	s.busy, s.stopping = false, false
	s.queued, s.waiting = nil, nil
	s.mu.Unlock()
	s.deferred = nil
	if stuck {
		s.Emit(Event{"type": "turn_end", "status": "error", "summary": err.Error()})
		s.Emit(Event{"type": "idle", "state": s.State()})
	}
}
