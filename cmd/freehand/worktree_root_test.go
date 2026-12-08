package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/sandbox"
)

// wsl.worktree_root (R22): with "executor": "wsl" the swarm's worktrees go
// to <root>/<repo>-swarm/<run> inside the distribution; unset, they stay next
// to the repository; without the wsl executor the key is refused.
func TestSwarmWorktreeRootKey(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q")
	type call struct{ distro, root string }
	var calls []call
	host := t.TempDir()
	was := worktreeRootIn
	worktreeRootIn = func(_ context.Context, distro, root string) (string, string, error) {
		calls = append(calls, call{distro, root})
		return host, "/home/u/x", nil
	}
	defer func() { worktreeRootIn = was }()
	doc := func(raw string) *config.Doc {
		d, err := config.ParseDoc([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	ctx := context.Background()
	for _, raw := range []string{`{}`, `{"executor":"wsl"}`, `{"executor":"wsl","wsl":{"worktree_root":false}}`,
		`{"executor":"wsl","wsl":{"worktree_root":null}}`} {
		if got, err := swarmWorktreeRoot(ctx, doc(raw), repo, "r1"); got != "" || err != nil {
			t.Fatalf("%s: %q %v", raw, got, err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("WSL reached without the key: %v", calls)
	}
	want := filepath.Join(host, "proj-swarm", "r1")
	got, err := swarmWorktreeRoot(ctx, doc(`{"executor":"WSL","wsl":{"worktree_root":true,"distro":"Ubuntu"}}`), repo, "r1")
	if err != nil || got != want || len(calls) != 1 || calls[0] != (call{"Ubuntu", sandbox.DefaultWorktreeRoot}) {
		t.Fatalf("true: %q %v %v", got, err, calls)
	}
	got, err = swarmWorktreeRoot(ctx, doc(`{"executor":"wsl","wsl":{"worktree_root":" /srv/wt "}}`), repo, "r1")
	if err != nil || got != want || calls[1] != (call{"", "/srv/wt"}) {
		t.Fatalf("path: %q %v %v", got, err, calls)
	}
	for raw, msg := range map[string]string{
		`{"wsl":{"worktree_root":true}}`:                    `"executor": "wsl"`,
		`{"executor":"local","wsl":{"worktree_root":"/x"}}`: `"executor": "wsl"`,
		`{"executor":"wsl","wsl":{"worktree_root":3}}`:      "use true or a Linux path",
		`{"executor":"wsl","wsl":{"worktree_root":["/x"]}}`: "use true or a Linux path",
	} {
		if _, err := swarmWorktreeRoot(ctx, doc(raw), repo, "r1"); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("WSL reached for a refused key: %v", calls)
	}
}

// Swarm sessions in a worktree take the executor keys of the settings, as
// those in a vg draft do; nothing is added when the settings have none.
func TestSetExecutor(t *testing.T) {
	wcfg, _ := config.ParseDoc([]byte(`{"executor":"wsl","wsl":{"network":"none","worktree_root":true},"model":"m"}`))
	doc := config.NewDoc()
	setExecutor(doc, wcfg)
	if doc.String("executor") != "wsl" || doc.GetPath(config.Path("wsl", "network")).String() != "none" || doc.Get("model").Exists() {
		t.Fatalf("%s", doc.Bytes())
	}
	empty := config.NewDoc()
	setExecutor(empty, config.NewDoc())
	if string(empty.Bytes()) != string(config.NewDoc().Bytes()) {
		t.Fatalf("%s", empty.Bytes())
	}
}
