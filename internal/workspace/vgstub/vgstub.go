// Package vgstub is a stand-in for the `vg` command line tool and its
// wrapper, for tests. The wrapper puts a token into the environment of the
// command it runs, as a real wrapper does; the tool logs every call and
// answers with canned JSON documents and exit codes.
package vgstub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/workspace"
)

// Token is the secret the wrapper hands to the tool.
const Token = "vgtok-5e3c1a9f0d7b44c2"

// Stub is one stub tool in a directory of its own.
type Stub struct {
	// Dir holds the scripts, replies and the call log (host path).
	Dir string
	// Shell runs the command lines.
	Shell proc.Shell
	// Wrap and Bin are the wrapper and the tool as the shell names them.
	Wrap, Bin string
	// Drafts is the draft root as the shell names it.
	Drafts string
}

const wrapScript = `#!/bin/sh
VG_TOKEN='` + Token + `'
export VG_TOKEN
exec "$@"
`

// The tool: `vg <cmd> ...`. Replies for the k-th call of a command are read
// from <dir>/<name>.<k>[.exit|.stderr], else from <dir>/<name>[.exit|.stderr];
// @TOKEN@ in them becomes the token. `draft open` without a reply creates
// the --dir directory and prints {"dir", "base"}.
const vgScript = `#!/bin/sh
d='@DIR@'
printf '%s\n' "$*" >> "$d/calls.log"
if [ -n "$VG_TOKEN" ]; then : > "$d/token.seen"; fi
case "$1 $2" in
"task next") n=next ;;
"draft open") n=open ;;
"task submit") n=submit ;;
"version "*) n=version ;;
*) echo '{"schema":"vg.error/v1","error":{"code":"INVALID_INPUT","message":"unknown command"}}'; exit 2 ;;
esac
k=$(cat "$d/$n.count" 2>/dev/null || echo 0)
k=$((k+1))
echo "$k" > "$d/$n.count"
f="$d/$n.$k"
[ -f "$f" ] || f="$d/$n"
if [ "$n" = open ] && [ ! -f "$f" ]; then
  dir=; base=; prev=
  for a in "$@"; do
    case "$prev" in --dir) dir=$a ;; --base) base=$a ;; esac
    prev=$a
  done
  mkdir -p "$dir" || exit 3
  p=$(cd "$dir" && (pwd -W 2>/dev/null || pwd))
  printf '{"dir":"%s","base":"%s","files":3}\n' "$p" "$base"
  exit 0
fi
if [ -f "$f.stderr" ]; then sed "s/@TOKEN@/$VG_TOKEN/g" "$f.stderr" >&2; fi
if [ -f "$f" ]; then sed "s/@TOKEN@/$VG_TOKEN/g" "$f"; fi
exit $(cat "$f.exit" 2>/dev/null || echo 0)
`

// New makes a stub in a temporary directory; the test is skipped when no
// bash is found.
func New(t testing.TB) *Stub {
	t.Helper()
	sh, err := proc.FindShellNamed("bash")
	if err != nil || sh.Kind.IsPowerShell() {
		t.Skipf("no bash for the vg stub: %v", err)
	}
	dir := t.TempDir()
	s := &Stub{Dir: dir, Shell: sh}
	shDir := sh.HostPath(dir)
	write(t, filepath.Join(dir, "wrap"), wrapScript, 0o755)
	write(t, filepath.Join(dir, "vg"), strings.ReplaceAll(vgScript, "@DIR@", shDir), 0o755)
	s.Wrap, s.Bin, s.Drafts = shDir+"/wrap", shDir+"/vg", shDir+"/drafts"
	return s
}

func write(t testing.TB, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

// Reply sets the answer to the k-th call of cmd ("next", "open", "submit",
// "version"); k 0 sets the answer to every call without its own.
func (s *Stub) Reply(t testing.TB, cmd string, k, exit int, stdout, stderr string) {
	t.Helper()
	name := cmd
	if k > 0 {
		name = fmt.Sprintf("%s.%d", cmd, k)
	}
	base := filepath.Join(s.Dir, name)
	write(t, base, stdout+"\n", 0o644)
	write(t, base+".exit", fmt.Sprintf("%d\n", exit), 0o644)
	if stderr != "" {
		write(t, base+".stderr", stderr+"\n", 0o644)
	}
}

// Calls are the argument lists the tool got, in order.
func (s *Stub) Calls() []string {
	b, err := os.ReadFile(filepath.Join(s.Dir, "calls.log"))
	if err != nil {
		return nil
	}
	out := strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
	if len(out) == 1 && out[0] == "" {
		return nil
	}
	return out
}

// TokenSeen reports whether the tool got the wrapper's token.
func (s *Stub) TokenSeen() bool {
	_, err := os.Stat(filepath.Join(s.Dir, "token.seen"))
	return err == nil
}

// VG is a vg workspace that runs the stub through its wrapper.
func (s *Stub) VG() *workspace.VG {
	return &workspace.VG{
		Exec: &tool.Local{Shell: s.Shell}, Run: []string{s.Wrap}, Bin: s.Bin, Drafts: s.Drafts,
		HostPath: func(p string) string { return filepath.FromSlash(p) },
	}
}

// Next is a `vg task next` document leasing addr at generation gen.
func Next(addr string, gen int64, base, title string) string {
	return fmt.Sprintf(`{"schema":"vg.task-next/v1","work":true,"addr":%q,"generation":%d,"lease_until":"2026-12-08T12:00:00Z",`+
		`"title":%q,"open":{"base":%q},"goal":{"open":1,"done":0},"future_field":{"x":1}}`, addr, gen, title, base)
}

// SubmitDone is a `vg task submit` document whose checks passed.
func SubmitDone(addr string, gen int64, rev string) string {
	return fmt.Sprintf(`{"schema":"vg.task-submit/v1","addr":%q,"state":"done","completed":true,"generation":%d,"revision":%q,`+
		`"verdict":"compatible","next":"submitted; all checks passed. The owner accepts or rejects it in Pult — nothing more to do; stop here"}`,
		addr, gen, rev)
}

// SubmitFailed is a `vg task submit` document whose checks failed (exit 1).
func SubmitFailed(addr string, gen int64, diag string) string {
	return fmt.Sprintf(`{"schema":"vg.task-submit/v1","addr":%q,"state":"leased","completed":false,"stage":"check","generation":%d,`+
		`"revision":"rev-1","verdict":"incompatible","broken_consumers":["shop/api"],"diagnostics":[%q],"more":2,`+
		`"repro":"vg check --base vg1-abc --rev rev-1","next":"checks failed: fix the draft (see diagnostics, repro) and run vg task submit again with the same --generation"}`,
		addr, gen, diag)
}

// Stale is the error document of a submission under a lost lease (exit 2).
const Stale = `{"schema":"vg.error/v1","error":{"code":"STALE_LEASE","message":"the lease belongs to another worker","details":{"generation":9,"state":"leased"}}}`
