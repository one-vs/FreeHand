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
	sub, missed, resumed, seq := c.Events.Subscribe(after)
	defer sub.Close()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	send := func(ev control.Event) bool {
		var err error
		if n, ok := ev["seq"]; ok {
			_, err = fmt.Fprintf(w, "id: %v\ndata: %s\n\n", n, marshal(ev))
		} else {
			_, err = fmt.Fprintf(w, "data: %s\n\n", marshal(ev))
		}
		if flusher != nil {
			flusher.Flush()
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
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}
