package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/one-vs/freehand-go/internal/workspace/vgstub"
)

// With no drafts directory configured the draft goes where the wrapper's
// environment says, and every call of one task carries one session value
// that differs between tasks.
func TestVGDraftsAndSessionFromWrapper(t *testing.T) {
	st := vgstub.New(t)
	sh := st.Shell.HostPath(st.Dir)
	wrap := "#!/bin/sh\nprintf '%s\n' \"$AGENT_ID\" >> '" + sh + "/ids.log'\n" +
		"PW_WORK='" + sh + "/ram/work'\nexport PW_WORK\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(st.Dir, "wrap2"), []byte(wrap), 0o755); err != nil {
		t.Fatal(err)
	}
	v := st.VG()
	v.Run, v.Drafts, v.SessionEnv, v.RunID = []string{sh + "/wrap2"}, "", "AGENT_ID", "run1"
	ctx := context.Background()
	var sessions []string
	for i, addr := range []string{"shop/g1/t1", "shop/g1/t2"} {
		st.ReplyFor(t, addr, "next", 0, 0, vgstub.Next(addr, 1, "vg1-fff", "x"), "")
		st.ReplyFor(t, addr, "submit", 0, 0, vgstub.SubmitDone(addr, 1, "rev-1"), "")
		task := workspace.Task{Index: i + 1, Title: "task " + addr, Addr: addr}
		h, err := v.Open(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		want := "/ram/work/run1/" + workspace.Name(task)
		if !strings.HasSuffix(filepath.ToSlash(h.ExecDir), want) {
			t.Fatalf("draft at %q, want it to end with %q", h.ExecDir, want)
		}
		if o, err := v.Submit(ctx, h, workspace.Result{Title: "done"}); err != nil || o.Kind != workspace.Done {
			t.Fatalf("%+v %v", o, err)
		}
		sessions = append(sessions, h.Session)
	}
	if len(sessions[0]) != 12 || sessions[0] == sessions[1] {
		t.Fatalf("sessions %q", sessions)
	}
	b, err := os.ReadFile(filepath.Join(st.Dir, "ids.log"))
	if err != nil {
		t.Fatal(err)
	}
	ids := strings.Fields(string(b))
	// Per task: task next, the drafts directory, draft open, task submit.
	if len(ids) != 8 {
		t.Fatalf("%d wrapper calls: %q", len(ids), ids)
	}
	for i, id := range ids {
		if id != sessions[i/4] {
			t.Fatalf("call %d ran as %q, want %q", i, id, sessions[i/4])
		}
	}
}
