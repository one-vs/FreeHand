"""Records the compatibility data under testdata/compat (cli/ and sessions/) by running the reference
implementation against local fake providers, and checks Go-created sessions with it.

    python testdata/compat/gen/gen.py record        # rewrite cli/ and sessions/
    python testdata/compat/gen/gen.py check HOME    # read a Go-created FREEHAND_HOME; prints JSON

On Windows it re-runs itself inside WSL (as testdata/golden/gen/record.py does). No real API is called.
"""
from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
COMPAT = HERE.parent
REF = Path(os.environ.get("FREEHAND_REF") or "A:/DEV/freehend/FreeHand")


def to_wsl(p: Path | str) -> str:
    s = str(p).replace("\\", "/")
    if len(s) > 1 and s[1] == ":":
        return f"/mnt/{s[0].lower()}{s[2:]}"
    return s


if sys.platform == "win32" and __name__ == "__main__":
    uv = os.environ.get("FHGOLDEN_WSL_UV", "$(command -v uv || echo ~/.uvtool/bin/uv)")
    args = " ".join(f"'{to_wsl(a) if ':' in a else a}'" for a in sys.argv[1:])
    cmd = (f"export UV_PROJECT_ENVIRONMENT=$HOME/.fhgolden-venv FREEHAND_REF='{to_wsl(REF)}'; "
           f"{uv} run --project '{to_wsl(REF)}' python '{to_wsl(Path(__file__))}' {args}")
    sys.exit(subprocess.call(["wsl", "--", "bash", "-lc", cmd]))

sys.path[:0] = [str(REF / "tests"), str(REF / "src")]
from fakes import FakeResponses, call, say  # noqa: E402

HELP = [[], ["login"], ["logout"], ["status"], ["models"], ["sessions"], ["sessions", "list"],
        ["sessions", "export"], ["sessions", "rm"], ["doctor"], ["gc"]]


def freehand(args, home, cwd, stdin=""):
    env = dict(os.environ, FREEHAND_HOME=str(home), COLUMNS="100", OPENAI_API_KEY="sk-test-not-real",
               PYTHONPATH=str(REF / "src"))
    return subprocess.run([sys.executable, "-m", "freehand.cli", *args], cwd=cwd, env=env, input=stdin,
                          capture_output=True, text=True, timeout=120)


def record_help():
    out = COMPAT / "cli"
    out.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as t:
        for argv in HELP:
            r = freehand([*argv, "--help"], t, t)
            (out / ("_".join(argv or ["root"]) + ".txt")).write_text(r.stdout)


def record_session(name, script, messages):
    dest = COMPAT / "sessions" / name
    shutil.rmtree(dest, ignore_errors=True)
    with tempfile.TemporaryDirectory() as t:
        home, work = Path(t) / "home", Path(t) / "work"
        work.mkdir()
        srv = FakeResponses(script)
        try:
            for i, m in enumerate(messages):
                args = ["--api-base", srv.url + "/v1", "--model", "fake", "-p", m]
                r = freehand((["-c"] if i else []) + args, home, work)
                if r.returncode:
                    raise SystemExit(f"{name}: {r.returncode} {r.stderr}")
        finally:
            srv.close()
        (sid,) = [p.name for p in (home / "sessions").iterdir()]
        shutil.copytree(home / "sessions" / sid, dest / sid,
                        ignore=shutil.ignore_patterns("session.lock", "*.lock", "snapshots.git"))
        files = sorted(p.relative_to(work).as_posix() for p in work.rglob("*") if p.is_file())
        (dest / "recorded.json").write_text(json.dumps({"id": sid, "work": str(work), "files": files,
                                                       "requests": len(srv.requests)}, indent=1) + "\n")


def record():
    record_help()
    record_session("simple", [[say("hello from the reference")]], ["say hello"])
    record_session("tools", [[call("bash", 0, command="echo hi > a.txt && cat a.txt")], [say("wrote a.txt")],
                             [say("second answer")]],
                   ["write a.txt", "and then?"])


def check(home: str):
    """Reads a FREEHAND_HOME written by the Go build: lists, exports and continues its session."""
    home = Path(home)
    sessions = [p for p in (home / "sessions").iterdir() if p.is_dir()]
    out = {"sessions": [p.name for p in sessions]}
    with tempfile.TemporaryDirectory() as t:
        work = Path(t)
        cfg_path = sessions[0] / "config.json"
        cfg = json.loads(cfg_path.read_text())
        cfg["workdir"] = str(work)
        cfg_path.write_text(json.dumps(cfg, indent=1, ensure_ascii=True) + "\n")
        r = freehand(["sessions", "list", "--all"], home, work)
        out["list"] = {"rc": r.returncode, "stdout": r.stdout, "stderr": r.stderr[-2000:]}
        r = freehand(["sessions", "export", sessions[0].name], home, work)
        out["export"] = {"rc": r.returncode, "stdout": r.stdout, "stderr": r.stderr[-2000:]}
        srv = FakeResponses([[say("python continued")]])
        cfg["api_base"] = srv.url + "/v1"
        cfg_path.write_text(json.dumps(cfg, indent=1, ensure_ascii=True) + "\n")
        try:
            r = freehand(["--resume", sessions[0].name, "-p", "continue please"],
                         home, work)
        finally:
            srv.close()
        out["resume"] = {"rc": r.returncode, "stdout": r.stdout, "stderr": r.stderr[-2000:],
                         "request": srv.requests[0] if srv.requests else None}
    print(json.dumps(out))


if __name__ == "__main__":
    if sys.argv[1:2] == ["record"]:
        record()
    elif sys.argv[1:2] == ["check"]:
        check(sys.argv[2])
    else:
        raise SystemExit(__doc__)
