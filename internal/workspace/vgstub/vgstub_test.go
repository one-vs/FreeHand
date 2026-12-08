package vgstub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/workspace"
)

// The guard passes the stub's own command line and refuses, without running
// it, any vg the shell would find elsewhere: the default "vg" from PATH, a
// file with the stub's name in another directory, a wrapper that is not the
// stub's, a missing executor.
func TestGuardRefusesAnythingButTheStub(t *testing.T) {
	st := New(t)
	ok := st.VG() // checks itself
	if err := st.Verify(context.Background(), ok); err != nil {
		t.Fatalf("the stub itself: %v", err)
	}
	if calls := st.Calls(); len(calls) != 0 {
		t.Fatalf("the guard is logged as vg calls: %q", calls)
	}

	decoyDir := t.TempDir()
	ran := filepath.Join(decoyDir, "ran")
	decoy := "#!/bin/sh\n: > '" + st.Shell.HostPath(ran) + "'\necho '" + Marker + "'\n"
	for _, name := range []string{"vg", "vg-pult"} {
		if err := os.WriteFile(filepath.Join(decoyDir, name), []byte(decoy), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	decoyBin := st.Shell.HostPath(decoyDir) + "/vg"
	cases := map[string]*workspace.VG{
		"default vg from PATH": {Exec: ok.Exec, Run: ok.Run},
		"bare vg":              {Exec: ok.Exec, Run: ok.Run, Bin: "vg"},
		"another vg file":      {Exec: ok.Exec, Run: ok.Run, Bin: decoyBin},
		"no wrapper, other vg": {Exec: ok.Exec, Bin: decoyBin},
		"other wrapper":        {Exec: ok.Exec, Run: []string{st.Shell.HostPath(decoyDir) + "/vg-pult"}, Bin: ok.Bin},
		"wrapper words":        {Exec: ok.Exec, Run: []string{"vg-pult", "run"}, Bin: ok.Bin},
		"no executor":          {Run: ok.Run, Bin: ok.Bin},
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			err := st.Verify(context.Background(), v)
			if err == nil {
				t.Fatal("accepted")
			}
			t.Logf("refused: %v", err)
		})
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the guard ran a vg that is not the stub")
	}
	if calls := st.Calls(); len(calls) != 0 {
		t.Fatalf("vg calls: %q", calls)
	}
	if !strings.HasPrefix(ok.Bin, st.Shell.HostPath(st.Dir)) {
		t.Fatalf("stub bin %q outside %s", ok.Bin, st.Dir)
	}
}

// Replies set for an address answer that address only, counted per address.
func TestReplyFor(t *testing.T) {
	st := New(t)
	st.Reply(t, "next", 0, 0, Next("p/g/any", 1, "b", "x"), "")
	st.ReplyFor(t, "p/g/a", "next", 0, 0, Next("p/g/a", 5, "b", "x"), "")
	st.ReplyFor(t, "p/g/a", "submit", 2, 0, SubmitDone("p/g/a", 5, "r"), "")
	v := st.VG()
	h, err := v.Open(context.Background(), workspace.Task{Addr: "p/g/a", Title: "a"})
	if err != nil || h.Generation != 5 {
		t.Fatalf("%+v %v", h, err)
	}
	h2, err := v.Open(context.Background(), workspace.Task{Index: 1, Addr: "p/g/b", Title: "b"})
	if err != nil || h2.Generation != 1 {
		t.Fatalf("%+v %v", h2, err)
	}
	if _, err := v.Submit(context.Background(), h, workspace.Result{}); err == nil {
		t.Fatal("first submit of p/g/a has no reply and should fail")
	}
	o, err := v.Submit(context.Background(), h, workspace.Result{})
	if err != nil || o.Kind != workspace.Done {
		t.Fatalf("%+v %v", o, err)
	}
	if got := st.CallsFor("p/g/a"); len(got) != 3 || st.CallsFor("p/g/b") != nil {
		t.Fatalf("calls for p/g/a %q, p/g/b %q", got, st.CallsFor("p/g/b"))
	}
}
