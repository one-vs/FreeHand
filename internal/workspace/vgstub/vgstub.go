// Package vgstub is a stand-in for the `vg` command line tool and its
// wrapper, for tests. The wrapper puts a token into the environment of the
// command it runs, as a real wrapper does; the tool logs every call and
// answers with canned JSON documents and exit codes.
package vgstub

import (
	"bytes"
	"context"
	"errors"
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

	t testing.TB
}

const wrapScript = `#!/bin/sh
VG_TOKEN='` + Token + `'
export VG_TOKEN
exec "$@"
`

// Marker is what the stub prints for `vg __vgstub_marker`; Verify looks for
// it after making sure the command line resolves to the stub.
const Marker = "freehand-vgstub-7d1c3e"

// The tool: `vg <cmd> ...`. Replies for the k-th call of a command are read
// from <dir>/<name>.<k>[.exit|.stderr], else from <dir>/<name>[.exit|.stderr];
// @TOKEN@ in them becomes the token. A call with --addr A whose directory
// <dir>/by/<A with / as _> exists counts its calls and logs them there and
// takes its replies from there first, so agents of one run get answers of
// their own. `draft open` without a reply creates the --dir directory and
// prints {"dir", "base"}.
const vgScript = `#!/bin/sh
d='@DIR@'
if [ "$1" = __vgstub_marker ]; then echo '` + Marker + `'; exit 0; fi
printf '%s\n' "$*" >> "$d/calls.log"
if [ -n "$VG_TOKEN" ]; then : > "$d/token.seen"; fi
case "$1 $2" in
"task next") n=next ;;
"draft open") n=open ;;
"task submit") n=submit ;;
"version "*) n=version ;;
*) echo '{"schema":"vg.error/v1","error":{"code":"INVALID_INPUT","message":"unknown command"}}'; exit 2 ;;
esac
r=$d
addr=; prev=
for a in "$@"; do
  [ "$prev" = --addr ] && addr=$a
  prev=$a
done
if [ -n "$addr" ]; then
  a2=$(printf '%s' "$addr" | tr '/' '_')
  if [ -d "$d/by/$a2" ]; then r="$d/by/$a2"; printf '%s\n' "$*" >> "$r/calls.log"; fi
fi
k=$(cat "$r/$n.count" 2>/dev/null || echo 0)
k=$((k+1))
echo "$k" > "$r/$n.count"
f="$r/$n.$k"
[ -f "$f" ] || f="$r/$n"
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
	s := &Stub{Dir: dir, Shell: sh, t: t}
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
	reply(t, s.Dir, cmd, k, exit, stdout, stderr)
}

// ReplyFor sets the answer to the k-th call of cmd made with --addr addr
// ("next", "submit"), counted per address; calls without an answer of the
// address take the answers set by Reply.
func (s *Stub) ReplyFor(t testing.TB, addr, cmd string, k, exit int, stdout, stderr string) {
	t.Helper()
	dir := s.addrDir(addr)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	reply(t, dir, cmd, k, exit, stdout, stderr)
}

func (s *Stub) addrDir(addr string) string {
	return filepath.Join(s.Dir, "by", strings.ReplaceAll(addr, "/", "_"))
}

func reply(t testing.TB, dir, cmd string, k, exit int, stdout, stderr string) {
	t.Helper()
	name := cmd
	if k > 0 {
		name = fmt.Sprintf("%s.%d", cmd, k)
	}
	base := filepath.Join(dir, name)
	write(t, base, stdout+"\n", 0o644)
	write(t, base+".exit", fmt.Sprintf("%d\n", exit), 0o644)
	if stderr != "" {
		write(t, base+".stderr", stderr+"\n", 0o644)
	}
}

// Calls are the argument lists the tool got, in order.
func (s *Stub) Calls() []string { return readCalls(filepath.Join(s.Dir, "calls.log")) }

// CallsFor are the argument lists of the calls made with --addr addr, in
// order, when ReplyFor set an answer for addr.
func (s *Stub) CallsFor(addr string) []string {
	return readCalls(filepath.Join(s.addrDir(addr), "calls.log"))
}

func readCalls(path string) []string {
	b, err := os.ReadFile(path)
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

// VG is a vg workspace that runs the stub through its wrapper; the test
// stops at once when its command line does not resolve to the stub.
func (s *Stub) VG() *workspace.VG {
	v := &workspace.VG{
		Exec: &tool.Local{Shell: s.Shell}, Run: []string{s.Wrap}, Bin: s.Bin, Drafts: s.Drafts,
		HostPath: func(p string) string { return filepath.FromSlash(p) },
	}
	s.Check(s.t, v)
	return v
}

// Check stops the test when v would run anything but this stub (see Verify).
func (s *Stub) Check(t testing.TB, v *workspace.VG) {
	t.Helper()
	if err := s.Verify(context.Background(), v); err != nil {
		t.Fatalf("vg guard: %v", err)
	}
}

// Verify makes sure v runs this stub and nothing else: the wrapper v.Run (one
// word or none) and the tool v.Bin (default "vg") are resolved by v.Exec
// with `command -v`, which runs neither, and must be the stub's own files;
// only then the tool is asked for its Marker. A test that would reach a vg
// found on PATH (for example because a config key was not read) fails here
// before any vg command runs.
func (s *Stub) Verify(ctx context.Context, v *workspace.VG) error {
	if v == nil || v.Exec == nil {
		return errors.New("no executor to resolve the vg command line")
	}
	bin := v.Bin
	if bin == "" {
		bin = workspace.DefaultVGBin
	}
	type word struct{ name, got, want string }
	words := []word{{name: "vg.bin", got: bin, want: s.Bin}}
	switch len(v.Run) {
	case 0:
	case 1:
		words = append([]word{{name: "vg.run", got: v.Run[0], want: s.Wrap}}, words...)
	default:
		return fmt.Errorf("vg.run %q is not the stub's wrapper %s", v.Run, s.Wrap)
	}
	line := make([]string, 0, len(words)+1)
	for _, w := range words {
		got, err := s.run(ctx, v, "command -v "+shQuote(w.got))
		if err != nil {
			return fmt.Errorf("%s %q: %v", w.name, w.got, err)
		}
		if got = strings.TrimSpace(got); got != w.want {
			return fmt.Errorf("%s %q resolves to %q, not the stub %s: no vg command is run", w.name, w.got, got, w.want)
		}
		line = append(line, shQuote(w.got))
	}
	out, err := s.run(ctx, v, strings.Join(line, " ")+" __vgstub_marker")
	if err != nil {
		return err
	}
	if !strings.Contains(out, Marker) {
		return fmt.Errorf("the vg command line did not answer with the stub's marker: %q", out)
	}
	return nil
}

func (s *Stub) run(ctx context.Context, v *workspace.VG, line string) (string, error) {
	var out bytes.Buffer
	exit, killed, err := v.Exec.Exec(ctx, tool.ExecRequest{Command: line, Out: &out})
	switch {
	case err != nil:
		return "", err
	case killed:
		return "", errors.New("killed")
	case exit != 0:
		return "", fmt.Errorf("%s: exit %d: %s", line, exit, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func shQuote(w string) string { return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'" }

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
