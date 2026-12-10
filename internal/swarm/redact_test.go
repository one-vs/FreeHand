package swarm

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/workspace"
)

func TestRedactHidesALongSecretThatContainsAShortOne(t *testing.T) {
	if got := Redact("failed with abcdefgh", []string{"abcd", "abcdefgh"}); strings.Contains(got, "efgh") {
		t.Fatalf("part of the long secret is left: %q", got)
	}
}

// printingExec answers every command with out and exit 1; it runs nothing.
type printingExec struct{ out string }

func (p printingExec) Start(context.Context, tool.SessionEnv) error { return nil }
func (p printingExec) Describe() tool.ShellInfo                     { return tool.ShellInfo{Name: "sh"} }
func (p printingExec) Close() error                                 { return nil }
func (p printingExec) Exec(_ context.Context, req tool.ExecRequest) (int, bool, error) {
	_, _ = io.WriteString(req.Out, p.out)
	return 1, false, nil
}

// TestRedactSecretSpelledWithJSONEscapes: a secret the vg tool prints with
// JSON escapes reaches neither the report line built from the vg error nor
// the one built from a summary that quotes the escaped text.
func TestRedactSecretSpelledWithJSONEscapes(t *testing.T) {
	const secret = "tok&en-77d0c2b1"
	t.Setenv("SWARMTEST_TOKEN", secret)
	escaped := strings.ReplaceAll(secret, "&", `\`+"u0026")
	out := `{"error":{"code":"INVALID_INPUT","message":"bad ` + escaped + `"},"next":"retry with ` + escaped + `"}`
	v := &workspace.VG{Exec: printingExec{out: out}, Drafts: "/d"}
	_, err := v.Submit(context.Background(), workspace.Handle{Addr: "p/g/t", ExecDir: "/d/x"}, workspace.Result{})
	if err == nil {
		t.Fatal("submission without an outcome accepted")
	}
	secrets := workspace.EnvSecrets(os.Environ())
	for _, r := range []Result{
		{Status: "failed", Err: err},
		{Status: "failed", Summary: "Tried.\n\nvg: " + out},
	} {
		if why := r.Reason(secrets); strings.Contains(why, secret) || why == "" {
			t.Fatalf("reason %q", why)
		}
	}
}
