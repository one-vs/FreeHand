"""Record golden fixtures from the reference Python harness against its scripted fake model APIs.

Usage (from testdata/golden):
    uv run --project <reference checkout> python gen/record.py [--out DIR] [scenario ...]

On Windows the script re-executes itself inside WSL (the harness kills timed-out commands with os.killpg, which
win32 lacks); see ../README.md. No real model API is ever called: every request goes to a local fake server.
"""
from __future__ import annotations

import argparse
import copy
import json
import os
import re
import shutil
import subprocess
import sys
import threading
from pathlib import Path

GEN = Path(__file__).resolve().parent
GOLDEN = GEN.parent
REF = Path(os.environ.get("FREEHAND_REF") or GOLDEN.parents[2] / "FreeHand").resolve()
SCRATCH = Path("/tmp/fhgolden")          # fixed so paths are stable even before masking


def to_wsl(p: Path) -> str:
    s = str(p).replace("\\", "/")
    m = re.match(r"^([A-Za-z]):/(.*)$", s)
    return f"/mnt/{m.group(1).lower()}/{m.group(2)}" if m else s


def reexec_in_wsl() -> int:
    distro = os.environ.get("FHGOLDEN_WSL_DISTRO", "")
    uv = os.environ.get("FHGOLDEN_WSL_UV", "$(command -v uv || echo ~/.uvtool/bin/uv)")
    args = " ".join(f"'{a}'" for a in sys.argv[1:])
    cmd = (f"export UV_PROJECT_ENVIRONMENT=$HOME/.fhgolden-venv FREEHAND_REF='{to_wsl(REF)}'; "
           f"{uv} run --project '{to_wsl(REF)}' python '{to_wsl(Path(__file__).resolve())}' {args}")
    argv = ["wsl"] + (["-d", distro] if distro else []) + ["--", "bash", "-lc", cmd]
    return subprocess.call(argv)


if sys.platform == "win32" and __name__ == "__main__":
    sys.exit(reexec_in_wsl())

# getpass.getuser() reads these first; the bash tool description names the user ("as golden").
for _v in ("LOGNAME", "USER", "LNAME", "USERNAME"):
    os.environ[_v] = "golden"

sys.path[:0] = [str(REF / "tests"), str(REF / "src")]
import fake_providers  # noqa: E402
import fake_ws  # noqa: E402
import fakes  # noqa: E402
from fake_providers import FakeAnthropic, FakeChat, text as a_text, thinking, tool_use  # noqa: E402
from fake_ws import FakeResponsesWS  # noqa: E402
from fakes import call, load_runtime, make_session, say  # noqa: E402

# ---- response capture ------------------------------------------------------------------------------------------- #
# The fakes write their answers through these helpers; wrapping them records exactly what went over the wire.
RESPONSES: list[dict] = []
WS_FRAMES: list[dict] = []
_lock = threading.Lock()


def _wrap_send_json(orig):
    def send_json(handler, status, payload, headers=None):
        with _lock:
            RESPONSES.append({"status": status, "content_type": "application/json", "body": payload})
        return orig(handler, status, payload, headers)
    return send_json


def _wrap_send_sse(orig):
    def send_sse(handler, events, content_type="text/event-stream"):
        events = list(events)
        with _lock:
            RESPONSES.append({"status": 200, "content_type": content_type,
                              "sse": [{"event": e["type"], "data": e} for e in events]})
        return orig(handler, events, content_type)
    return send_sse


def _wrap_sse_tuples(orig):
    def _sse(handler, events, content_type="text/event-stream"):
        events = list(events)
        with _lock:
            RESPONSES.append({"status": 200, "content_type": content_type,
                              "sse": [{"event": n, "data": p} for n, p in events]})
        return orig(handler, events, content_type)
    return _sse


def _wrap_frame(orig):
    def _frame(obj):
        with _lock:
            WS_FRAMES.append(obj)
        return orig(obj)
    return _frame


fakes.send_json = _wrap_send_json(fakes.send_json)
fakes.send_sse = _wrap_send_sse(fakes.send_sse)
fake_providers.send_json = _wrap_send_json(fake_providers.send_json)
fake_providers._sse = _wrap_sse_tuples(fake_providers._sse)
fake_ws._frame = _wrap_frame(fake_ws._frame)
# fake_providers imported send_json by name before the wrap above; it now has its own wrapped copy. fakes.FakeResponses
# looks send_sse/send_json up as module globals, so the wraps above apply to it too.


class ScriptedResponses(fakes.FakeResponses):
    """FakeResponses whose script entries may also be ("error", status, payload), or a callable returning that."""

    def __init__(self, script):
        entries = list(script)

        def pick(k, body):
            e = entries[k] if k < len(entries) else [say("script exhausted")]
            return e(body) if callable(e) else e

        class Err(Exception):
            pass

        def as_output(k):
            def f(body):
                e = pick(k, body)
                if isinstance(e, tuple) and e[0] == "error":
                    raise Err(e)
                return e
            return f

        super().__init__([as_output(k) for k in range(len(entries))])
        handler_cls = self.httpd.RequestHandlerClass
        orig = handler_cls.do_POST

        def do_POST(handler):
            try:
                orig(handler)
            except Err as err:
                _, status, payload = err.args[0]
                fakes.send_json(handler, status, payload)
        handler_cls.do_POST = do_POST


# ---- scenario plumbing ---------------------------------------------------------------------------------------------- #
ANTHROPIC_KEY_ENV = "FH_ANTHROPIC_KEY"


def session_for(fmt, tmp, url, **cfg):
    if fmt == "openai-responses":
        return make_session(tmp, url + "/v1", **cfg)
    if fmt == "openai-chat":
        return make_session(tmp, url + "/v1", provider="openai-chat",
                            **{"model": "some/model", "pricing_per_token": None, **cfg})
    os.environ[ANTHROPIC_KEY_ENV] = "sk-ant-test"
    return make_session(tmp, url, provider="anthropic", api_key_env=ANTHROPIC_KEY_ENV,
                        **{"model": "claude-opus-5-5", "pricing_per_token": None, **cfg})


def server_for(fmt, script):
    return {"openai-responses": ScriptedResponses, "openai-chat": FakeChat, "anthropic": FakeAnthropic}[fmt](script)


SIMPLE = {
    "openai-responses": [[say("Hello! Nothing to do.")]],
    "openai-chat": [{"content": "Hello! Nothing to do."}],
    "anthropic": [[a_text("Hello! Nothing to do.")]],
}
BASH_CMD = "echo hello > hello.txt && cat hello.txt"
BASH = {
    "openai-responses": [[say("Let me create the file."), call("bash", 1, command=BASH_CMD)], [say("hello.txt written")]],
    "openai-chat": [{"reasoning": "let me look", "content": "Let me create the file.",
                     "tool_calls": [("bash", {"command": BASH_CMD})]}, {"content": "hello.txt written"}],
    "anthropic": [[thinking("Create the file first.", "sig-abc"), tool_use("bash", 1, command=BASH_CMD)],
                  [a_text("hello.txt written")]],
}


def headless(fmt, script, tmp, setup=None, **cfg):
    srv = server_for(fmt, script)
    try:
        h = session_for(fmt, tmp, srv.url, **cfg)
        if setup:
            setup(h)
        rc = load_runtime(h).Agent(h).run()
    finally:
        srv.close()
    return srv, h, {"mode": "headless", "exit_code": rc}


def sc_simple(fmt):
    def run(tmp):
        return headless(fmt, SIMPLE[fmt], tmp, setup=lambda h: (h / "task.md").write_text("Say hello.\n"))
    return run, SIMPLE[fmt], f"Headless run; the model replies without a tool call ({fmt})."


def sc_bash(fmt):
    return (lambda tmp: headless(fmt, BASH[fmt], tmp), BASH[fmt],
            f"Headless run; one bash call, then a final reply ({fmt}).")


TIMEOUT = [[call("bash", 1, command="sleep 30; echo late", timeout_s=1)], [say("ok")]]

EDIT_CMD = "\n".join([
    "python3 - <<'PY'",
    "import json, os",
    "from pathlib import Path",
    "p = Path(os.environ['FREEHAND_SESSION']) / 'transcript.json'",
    "t = json.loads(p.read_text())",
    "t['items'][0]['content'][0]['text'] = 'Create hello.txt containing hello. (edited by the model)\\n'",
    "p.write_text(json.dumps(t))",
    "PY",
])
EDIT = [[call("bash", 1, command=EDIT_CMD)], [say("edited")]]

ORPHAN_CMD = "\n".join([
    "python3 - <<'PY'",
    "import json, os",
    "from pathlib import Path",
    "p = Path(os.environ['FREEHAND_SESSION']) / 'transcript.json'",
    "t = json.loads(p.read_text())",
    "t['items'] = t['items'][:1] + [{'type': 'function_call_output', 'call_id': 'orphan', 'output': 'invalid edit'}]",
    "p.write_text(json.dumps(t))",
    "PY",
])
ORPHAN_ERR = ("error", 400, {"error": {"code": "validation_error",
                                       "message": "No tool call found for function call output with call_id orphan."}})


def orphan_entry(ok):
    def f(body):
        return ORPHAN_ERR if any(i.get("call_id") == "orphan" for i in body["input"]) else ok
    f.describe = {"if_input_has_call_id_orphan": list(ORPHAN_ERR), "else": ok}
    return f


API_ERROR = [orphan_entry([call("bash", 1, command=ORPHAN_CMD)]), orphan_entry([say("recovered")]),
             orphan_entry([say("recovered")])]

IMAGE_CMD = "\n".join([
    "python3 - <<'PY'",
    "import base64, json, os",
    "from pathlib import Path",
    "p = Path(os.environ['FREEHAND_SESSION']) / 'transcript.json'",
    "t = json.loads(p.read_text())",
    "data = base64.b64encode(Path('img.png').read_bytes()).decode()",
    "t['items'].append({'type': 'message', 'role': 'user', 'content': [",
    "    {'type': 'input_image', 'image_url': 'data:image/png;base64,' + data}]})",
    "p.write_text(json.dumps(t))",
    "PY",
])
IMAGE = [[call("bash", 1, command=IMAGE_CMD)], [say("seen")]]
PNG = b"\x89PNG\r\n\x1a\n" + b"\x00" * 16


def sc_image(tmp):
    def setup(h):
        (tmp / "work" / "img.png").write_bytes(PNG)
    return headless("openai-responses", IMAGE, tmp, setup=setup)


STEER = [{"output": [say("Half a poem.")], "hold": True, "continue": [say("Steered.")]}]


def sc_steer(tmp):
    srv = FakeResponsesWS(copy.deepcopy(STEER))
    try:
        h = make_session(tmp, srv.url, mid_turn_steering=True)
        agent = load_runtime(h).Agent(h)
        agent.start()
        agent.steerable = True

        def steer():
            srv.holding.wait(10)
            agent.queue_message("stop, say steered")
        threading.Thread(target=steer, daemon=True).start()
        status, reply = agent.submit("write a poem")
    finally:
        srv.close()
    return srv, h, {"mode": "interactive", "submits": [["write a poem", status, reply]],
                    "steered_message": "stop, say steered"}


CONTEXT_FULL = [("error", 400, {"error": {"code": "context_length_exceeded", "type": "invalid_request_error",
                                          "message": "Your input exceeds the context window of this model."}})]


def sc_context_full(tmp):
    srv = ScriptedResponses(CONTEXT_FULL)
    try:
        h = make_session(tmp, srv.url, context_window=272000)
        agent = load_runtime(h).Agent(h)
        agent.start()
        status, summary = agent.submit("hello")
    finally:
        srv.close()
    return srv, h, {"mode": "interactive", "submits": [["hello", status, summary]]}


INTERRUPT = [[call("bash", 1, command="echo one"), call("bash", 2, command="echo two")], [say("ok")]]


def sc_interrupt(tmp):
    srv = ScriptedResponses(INTERRUPT)

    def ctrl_c_on_second_tool(kind, data):
        if kind == "tool_start" and data["args"].get("command") == "echo two":
            raise KeyboardInterrupt
    try:
        h = make_session(tmp, srv.url)
        agent = load_runtime(h).Agent(h)
        agent.start()
        agent.observer = ctrl_c_on_second_tool
        try:
            agent.submit("run two commands")
            first = "no interrupt"
        except KeyboardInterrupt:
            first = "KeyboardInterrupt"
        agent.interrupted()
        agent.observer = None
        status, reply = agent.submit("never mind")
    finally:
        srv.close()
    return srv, h, {"mode": "interactive", "interrupt_on": "tool_start of the second call (echo two)",
                    "submits": [["run two commands", first], ["never mind", status, reply]]}


COMPACTION = {
    "openai-responses": [[say("checkpoint")], [say("finished")]],
    "openai-chat": [{"content": "checkpoint"}, {"content": "finished"}],
    "anthropic": [[a_text("checkpoint")], [a_text("finished")]],
}


def sc_compaction(fmt):
    from freehand.runtime import providers

    def run(tmp):
        srv = server_for(fmt, COMPACTION[fmt])
        try:
            if fmt == "anthropic":
                os.environ[ANTHROPIC_KEY_ENV] = "sk-ant-test"
            h = make_session(tmp, srv.url, provider=fmt, reasoning_effort="low",
                             compaction={"enabled": True, "threshold_tokens": 2000, "keep_recent_tokens": 200})
            mod = load_runtime(h)
            a = mod.Agent(h)
            a.load_config()
            a.provider = mod._providers.get(fmt)
            a.credentials = lambda force_refresh=False: ("test-key", "api_key")
            a.load_prompt()
            user = lambda t: {"type": "message", "role": "user", "content": [{"type": "input_text", "text": t}]}  # noqa: E731
            hist = [user("old user request\n" + "x" * 12000), say("old progress\n" + "y" * 6000),
                    user("recent request\n" + "z" * 1200)]
            a.items = providers.convert(hist, providers.RESPONSES, fmt)
            a.save_transcript()
            a.save_meta()
            status, reply = a.run_turn(interactive=True)
            a.save_meta()
        finally:
            srv.close()
        return srv, h, {"mode": "run_turn", "seeded_history": "old user request + x*12000, old progress + y*6000, "
                        "recent request + z*1200", "status": status, "reply": reply}
    return run, COMPACTION[fmt], f"Opt-in compaction (threshold 2000 tokens): summary call, then the continuation ({fmt})."


def _hl(script, desc, **cfg):
    return (lambda tmp: headless("openai-responses", script, tmp, **cfg)), script, desc


SCENARIOS = {}
for _f, _tag in (("openai-responses", "responses"), ("openai-chat", "chat"), ("anthropic", "anthropic")):
    SCENARIOS[f"simple_{_tag}"] = sc_simple(_f)
    SCENARIOS[f"bash_{_tag}"] = sc_bash(_f)
SCENARIOS["timeout_responses"] = _hl(TIMEOUT, "bash call with timeout_s=1 on `sleep 30`; the process group is killed.")
SCENARIOS["transcript_edit_responses"] = _hl(EDIT, "The model edits transcript.json via bash; the next request carries the edit.")
SCENARIOS["api_error_last_good_responses"] = _hl(
    API_ERROR, "The model's transcript edit leaves an orphan tool result; the API rejects it with HTTP 400; the harness "
    "restores transcript.last_good.json and retries.", max_turns=4)
SCENARIOS["image_responses"] = (sc_image, IMAGE, "The model appends an input_image part to transcript.json; the next "
                                "request carries it.")
SCENARIOS["steer_responses_ws"] = (sc_steer, STEER, "Responses WebSocket mode: a message queued while the response is "
                                   "held is sent as response.steer; the response is continued.")
for _f, _tag in (("openai-responses", "responses"), ("openai-chat", "chat"), ("anthropic", "anthropic")):
    SCENARIOS[f"compaction_{_tag}"] = sc_compaction(_f)
SCENARIOS["context_full_responses"] = (sc_context_full, CONTEXT_FULL, "HTTP 400 context_length_exceeded ends the "
                                       "interactive turn as context_full.")
SCENARIOS["interrupt_responses"] = (sc_interrupt, INTERRUPT, "Ctrl-C at the second of two tool calls; interrupted() "
                                    "closes the open call; the next submit tells the model.")


# ---- normalization -------------------------------------------------------------------------------------------------- #
VOLATILE_KEYS = {"ts", "t0", "t1", "time", "started", "ended", "session_id", "src_hash", "transcript_sha", "sha",
                 "duration_s", "latency_s", "model_latency_s", "elapsed_s", "wall_s", "mtime"}


COMPACTION_ARCHIVE = re.compile(r"(compaction-\d{4}-)[0-9a-f]{8}\.json")


def make_masker(tmp: Path):
    subs = [(str(tmp / "session"), "<SESSION>"), (str(tmp / "work"), "<WORK>"), (str(tmp), "<TMP>"),
            (str(REF), "<REF>")]
    rx = [(re.compile(r"(?:http|ws)://127\.0\.0\.1:\d+"), "<API>"),
          (re.compile(r"\d+\.\d min elapsed"), "<ELAPSED> min elapsed"),
          (re.compile(r"\[exit (-?\d+), \d+\.\ds\]"), r"[exit \1, <DUR>s]"),
          (re.compile(r"\b[0-9a-f]{32}\b"), "<HEX32>"),
          (COMPACTION_ARCHIVE, r"\1<RAND8>.json")]

    def s(text: str) -> str:
        for a, b in subs:
            text = text.replace(a, b)
        for r, b in rx:
            text = r.sub(b, text)
        return text

    def walk(v, key=None):
        if key in VOLATILE_KEYS and v is not None:
            return f"<{key}>"
        if isinstance(v, dict):
            return {k: walk(x, k) for k, x in v.items()}
        if isinstance(v, list):
            return [walk(x) for x in v]
        if isinstance(v, str):
            return s(v)
        return v
    return s, walk


def dump(path: Path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj, indent=2, ensure_ascii=False, sort_keys=False) + "\n", encoding="utf-8")


def describe_script(script):
    def d(e):
        if callable(e):
            return getattr(e, "describe", {"callable": getattr(e, "__name__", "fn")})
        if isinstance(e, tuple):
            return {"tuple": [d(x) for x in e]}
        if isinstance(e, list):
            return [d(x) for x in e]
        if isinstance(e, dict):
            return {k: d(x) for k, x in e.items()}
        return e
    return [d(e) for e in script]


KEEP_HEADERS = {"content-type", "accept", "anthropic-version", "anthropic-beta", "openai-beta", "authorization",
                "x-api-key", "user-agent"}


def record(name: str, out_root: Path):
    run, script, desc = SCENARIOS[name]
    tmp = SCRATCH / name
    shutil.rmtree(tmp, ignore_errors=True)
    tmp.mkdir(parents=True)
    os.environ["FREEHAND_HOME"] = str(tmp / "home")
    RESPONSES.clear()
    WS_FRAMES.clear()
    srv, h, result = run(tmp)
    s, walk = make_masker(tmp)
    out = out_root / name
    shutil.rmtree(out, ignore_errors=True)
    dump(out / "scenario.json", walk({"description": desc, "result": result}))
    dump(out / "script.json", walk(describe_script(script)))
    if isinstance(srv, FakeResponsesWS):
        for k, body in enumerate(srv.creates):
            dump(out / "requests" / f"{k + 1:03d}.ws_create.json", walk(body))
        for k, body in enumerate(srv.steers):
            dump(out / "requests" / f"{k + 1:03d}.ws_steer.json", walk(body))
        for k, body in enumerate(srv.http):
            dump(out / "requests" / f"{k + 1:03d}.http.json", walk(body))
        dump(out / "responses" / "ws_frames.json", walk(WS_FRAMES))
    else:
        for k, body in enumerate(srv.requests):
            dump(out / "requests" / f"{k + 1:03d}.json", walk(body))
            hdrs = {k2.lower(): v for k2, v in srv.headers[k].items() if k2.lower() in KEEP_HEADERS}
            for secret in ("authorization", "x-api-key"):
                if secret in hdrs:
                    hdrs[secret] = re.sub(r"(Bearer )?.*", lambda m: (m.group(1) or "") + "<KEY:" + hdrs[secret][-4:] + ">",
                                          hdrs[secret], count=1)
            if "user-agent" in hdrs:
                hdrs["user-agent"] = re.sub(r"Python/[\d.]+", "Python/<V>", hdrs["user-agent"])
            dump(out / "requests" / f"{k + 1:03d}.http.json", walk({"path": srv.paths[k], "headers": hdrs}))
        for k, resp in enumerate(RESPONSES):
            dump(out / "responses" / f"{k + 1:03d}.json", walk(resp))
    sess = out / "session"
    for rel in ("transcript.json", ".state/meta.json", ".state/transcript.last_good.json"):
        p = h / rel
        if p.exists():
            dump(sess / rel, walk(json.loads(p.read_text(encoding="utf-8"))))
    j = h / "log" / "journal.jsonl"
    if j.exists():
        lines = [json.dumps(walk(json.loads(ln)), ensure_ascii=False) for ln in j.read_text(encoding="utf-8").splitlines() if ln]
        (sess / "log").mkdir(parents=True, exist_ok=True)
        (sess / "log" / "journal.jsonl").write_text("\n".join(lines) + "\n", encoding="utf-8")
    for p in sorted((h / "log").glob("result.md")) + sorted((h / "log" / "outputs").glob("*")):
        rel = Path(s(str(p.relative_to(h))))
        (sess / rel).parent.mkdir(parents=True, exist_ok=True)
        if p.suffix == ".json":
            dump(sess / rel, walk(json.loads(p.read_text(encoding="utf-8"))))
        else:
            (sess / rel).write_text(s(p.read_text(encoding="utf-8", errors="replace")), encoding="utf-8")
    shutil.rmtree(tmp, ignore_errors=True)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=str(GOLDEN))
    ap.add_argument("scenarios", nargs="*")
    a = ap.parse_args()
    names = a.scenarios or list(SCENARIOS)
    for n in names:
        print(f"recording {n}", flush=True)
        record(n, Path(a.out))
    return 0


if __name__ == "__main__":
    sys.exit(main())
