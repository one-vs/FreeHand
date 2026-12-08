package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/tidwall/gjson"
)

// elsewhere is an executor that runs nothing and says where it would.
type elsewhere struct{}

func (elsewhere) Start(context.Context, tool.SessionEnv) error { return nil }
func (elsewhere) Exec(context.Context, tool.ExecRequest) (int, bool, error) {
	return 0, false, nil
}
func (elsewhere) Describe() tool.ShellInfo {
	return tool.ShellInfo{Name: "bash", Note: "They run in a test box."}
}
func (elsewhere) Close() error { return nil }

// TestExecutorsChangeOnResumeIsNoted (H.8): a session resumed with another
// executor than it ran with tells the model once; resumed with the same one,
// it says nothing; a session that runs locally keeps no executor in meta.json.
func TestExecutorsChangeOnResumeIsNoted(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("ok", 100) }}
	name := "fresh"
	turn := func(ex tool.Executor) string {
		a, dir, stop := localSession(t, tmp, name, e, nil)
		defer stop()
		_ = dir
		a.Executor = ex
		defer a.Close()
		if _, _, err := a.Submit(context.Background(), "hi", nil); err != nil {
			t.Fatal(err)
		}
		reqs := e.requests()
		last := reqs[len(reqs)-1]
		return gjson.GetBytes(last, "messages").Raw + string(a.Meta())
	}
	if got := turn(elsewhere{}); strings.Contains(got, "commands now run elsewhere") || !strings.Contains(got, `"executor": "They run in a test box."`) {
		t.Fatalf("a new session in the box: %s", got)
	}
	name = "s"
	if got := turn(nil); strings.Contains(got, "elsewhere") || strings.Contains(got, `"executor"`) {
		t.Fatalf("first turn on the host: %s", got)
	}
	got := turn(elsewhere{})
	if strings.Count(got, "commands now run elsewhere") != 1 || !strings.Contains(got, "before: on this machine") ||
		!strings.Contains(got, `"executor": "They run in a test box."`) {
		t.Fatalf("resumed in the box: %s", got)
	}
	if got := turn(elsewhere{}); strings.Count(got, "commands now run elsewhere") != 1 {
		t.Fatalf("resumed in the same box again: %s", got)
	}
	got = turn(nil)
	if strings.Count(got, "commands now run elsewhere") != 2 || !strings.Contains(got, "They now run on this machine") ||
		strings.Contains(got, `"executor"`) {
		t.Fatalf("back on the host: %s", got)
	}
}
