package swarm

import (
	"context"
	"net/http"
	"testing"

	"github.com/one-vs/freehand-go/internal/agent"
)

func TestAnAgentCancelledBeforeItStartsIsReportedCancelled(t *testing.T) {
	e := &engine{answer: func(*http.Request, int, int) (int, string) { return 200, reply("done") }}
	cfg, _ := fixture(t, 2, e)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Cancel(1)
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Results[0]; r.Status != agent.StatusDone {
		t.Errorf("agent 0: %s (%v)", r.Status, r.Err)
	}
	if r := rep.Results[1]; r.Status != StatusCancelled {
		t.Errorf("agent 1: %s (%v), want %s", r.Status, r.Err, StatusCancelled)
	}
}
