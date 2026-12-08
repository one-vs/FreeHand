package server

import (
	"fmt"
	"net/http"
	"time"

	"github.com/one-vs/freehand-go/internal/control"
)

// PingEvery is how often a comment line keeps an idle event stream open through
// proxies and sleeps.
var PingEvery = 15 * time.Second

// events is a session's server-sent events: its state first ("hello"), then
// the buffered events after Last-Event-ID, then live ones. A gap the buffer no
// longer covers gets a hello with resumed false: the page reads the session
// again.
func (s *Server) events(w http.ResponseWriter, r *http.Request, c *control.Session, after *int64) {
	sub, missed, resumed, seq, ok := c.Events.SubscribeAtMost(after, s.Limits.Subscribers)
	if !ok {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": "too_many_streams",
			"error": fmt.Sprintf("This conversation is open in %d places already; close one of them.", s.Limits.Subscribers)})
		return
	}
	defer sub.Close()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	send := func(ev control.Event) bool {
		if s.Limits.EventWrite > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(s.Limits.EventWrite))
		}
		var err error
		if n, ok := ev["seq"]; ok {
			_, err = fmt.Fprintf(w, "id: %v\ndata: %s\n\n", n, marshal(ev))
		} else {
			_, err = fmt.Fprintf(w, "data: %s\n\n", marshal(ev))
		}
		if err == nil {
			err = rc.Flush()
		}
		return err == nil
	}
	if !send(control.Event{"type": "hello", "state": c.State(), "resumed": after != nil && resumed, "seq": seq}) {
		return
	}
	for _, ev := range missed {
		if !send(ev) {
			return
		}
	}
	ping := time.NewTicker(PingEvery)
	defer ping.Stop()
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				return
			}
			if !send(ev) {
				return
			}
		case <-ping.C:
			if s.Limits.EventWrite > 0 {
				_ = rc.SetWriteDeadline(time.Now().Add(s.Limits.EventWrite))
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}
