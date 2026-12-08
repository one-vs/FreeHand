package tool

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

type fakeExec struct{ got ExecRequest }

func (f *fakeExec) Start(context.Context, SessionEnv) error { return nil }
func (f *fakeExec) Exec(_ context.Context, r ExecRequest) (int, bool, error) {
	f.got = r
	_, _ = io.WriteString(r.Out, "from executor\n")
	return 4, false, nil
}
func (f *fakeExec) Describe() ShellInfo { return ShellInfo{Name: "fake"} }
func (f *fakeExec) Close() error        { return nil }

func TestBashExecutor(t *testing.T) {
	f := &fakeExec{}
	dir := t.TempDir()
	res, err := Bash(context.Background(), BashRequest{
		Command: "anything", OutFile: filepath.Join(dir, "o.txt"), Executor: f,
		Workdir: filepath.Join(dir, "missing"), SessionDir: "S", Env: []string{"A=1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Text, "from executor\n[exit 4, ") || res.ExitCode != 4 || !res.Ran {
		t.Errorf("result %+v", res)
	}
	if f.got.Command != "anything" || f.got.Timeout.Seconds() != DefaultTimeoutS {
		t.Errorf("request %+v", f.got)
	}
	if !strings.Contains(strings.Join(f.got.Env, "|"), "FREEHAND_SESSION=S") {
		t.Errorf("env %v", f.got.Env)
	}
}
