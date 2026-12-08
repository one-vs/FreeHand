// Package control runs sessions for the web and desktop interfaces: one actor
// goroutine per session owns its agent, and every change is reported as an event
// in the session's EventLog.
package control

import "sync"

// Event is one thing that happened in a session, as an interface receives it: a
// JSON object with a "type" and, once emitted, a "seq".
type Event map[string]any

// Type is the event's kind.
func (e Event) Type() string { s, _ := e["type"].(string); return s }

// Seq is the event's sequence number (0 before it is emitted).
func (e Event) Seq() int64 { n, _ := e["seq"].(int64); return n }

// BufferSize is how many recent events are kept for a stream that reconnects.
const BufferSize = 500

// subscriberBuffer is how many events a slow stream may fall behind before it
// is dropped (its client reconnects with Last-Event-ID).
const subscriberBuffer = 1024

// EventLog numbers a session's events and hands them to its subscribers.
// Sequence numbers grow by one per event; the last BufferSize events can be
// replayed to a stream that reconnects.
type EventLog struct {
	mu   sync.Mutex
	seq  int64
	buf  []Event // ring of the last BufferSize events, oldest at head
	head int
	subs map[*Subscription]struct{}
	// onEmit runs under the log's lock before an event is numbered; the session
	// uses it to keep what an event says about the turn (retry, doing) in step.
	onEmit func(Event)
}

// NewEventLog returns an empty log.
func NewEventLog() *EventLog {
	return &EventLog{subs: map[*Subscription]struct{}{}}
}

// Subscription is one stream's view of the log.
type Subscription struct {
	log    *EventLog
	ch     chan Event
	closed bool
}

// C delivers the events emitted after the subscription; it is closed when the
// subscription ends or falls too far behind.
func (s *Subscription) C() <-chan Event { return s.ch }

// Close ends the subscription.
func (s *Subscription) Close() {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	s.log.drop(s)
}

// drop ends s; the caller holds the lock.
func (l *EventLog) drop(s *Subscription) {
	if s.closed {
		return
	}
	s.closed = true
	delete(l.subs, s)
	close(s.ch)
}

// Seq is the number of the last event.
func (l *EventLog) Seq() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq
}

// Emit numbers ev, keeps it and hands it to every subscriber. It returns the
// numbered event (a copy; ev is not changed).
func (l *EventLog) Emit(ev Event) Event {
	out := make(Event, len(ev)+1)
	for k, v := range ev {
		out[k] = v
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.onEmit != nil {
		l.onEmit(out)
	}
	l.seq++
	out["seq"] = l.seq
	if len(l.buf) < BufferSize {
		l.buf = append(l.buf, out)
	} else {
		l.buf[l.head] = out
		l.head = (l.head + 1) % BufferSize
	}
	for s := range l.subs {
		select {
		case s.ch <- out:
		default:
			l.drop(s) // too far behind: its client reconnects and replays
		}
	}
	return out
}

// buffered is the kept events, oldest first; the caller holds the lock.
func (l *EventLog) buffered() []Event {
	out := make([]Event, 0, len(l.buf))
	out = append(out, l.buf[l.head:]...)
	return append(out, l.buf[:l.head]...)
}

// replayLocked is ReplayAfter under the lock.
func (l *EventLog) replayLocked(last int64) ([]Event, bool) {
	if last < 0 || last > l.seq {
		return nil, false
	}
	if last == l.seq {
		return []Event{}, true
	}
	kept := l.buffered()
	if len(kept) == 0 || kept[0].Seq() > last+1 {
		return nil, false
	}
	var out []Event
	for _, ev := range kept {
		if ev.Seq() > last {
			out = append(out, ev)
		}
	}
	return out, true
}

// ReplayAfter is the events after last while they are still kept; ok is false
// when some of them are gone (or last is not a number this log gave).
func (l *EventLog) ReplayAfter(last int64) (events []Event, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.replayLocked(last)
}

// Subscribe starts a subscription. With after set, missed is the events after
// it (resumed reports whether they could all be replayed). seq is the number of
// the last event before the subscription: the stream's hello.
func (l *EventLog) Subscribe(after *int64) (sub *Subscription, missed []Event, resumed bool, seq int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.subscribeLocked(after)
}

func (l *EventLog) subscribeLocked(after *int64) (sub *Subscription, missed []Event, resumed bool, seq int64) {
	if after != nil {
		missed, resumed = l.replayLocked(*after)
	}
	sub = &Subscription{log: l, ch: make(chan Event, subscriberBuffer)}
	l.subs[sub] = struct{}{}
	return sub, missed, resumed, l.seq
}

// Subscribers is how many subscriptions are open.
func (l *EventLog) Subscribers() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.subs)
}

// CloseAll ends every subscription.
func (l *EventLog) CloseAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for s := range l.subs {
		l.drop(s)
	}
}

// SubscribeAtMost is Subscribe while fewer than limit subscriptions are open
// (limit < 1: no bound); ok is false when the log has that many already.
func (l *EventLog) SubscribeAtMost(after *int64, limit int) (sub *Subscription, missed []Event, resumed bool, seq int64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit > 0 && len(l.subs) >= limit {
		return nil, nil, false, 0, false
	}
	sub, missed, resumed, seq = l.subscribeLocked(after)
	return sub, missed, resumed, seq, true
}
