"""make_server/address over a `web` process of the binary named by FREEHAND_BIN."""
from __future__ import annotations

import json
import os
import subprocess
import threading
import time
import urllib.parse
import urllib.request
from pathlib import Path
from types import SimpleNamespace

MAX_LISTED = 60
current = None                          # the server started last: session.* helpers that need one use it


class Hub:
    def __init__(self, url: str, cwd: Path) -> None:
        self.url = url
        parts = urllib.parse.urlsplit(url)
        self.base = f"{parts.scheme}://{parts.netloc}"
        self.token = urllib.parse.parse_qs(parts.query)["token"][0]
        self.cwd = cwd

    def api(self, method: str, path: str, body=None, timeout: float = 30.0):
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(self.base + path, data=data, method=method,
                                     headers={"Authorization": f"Bearer {self.token}",
                                              "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
        return json.loads(raw) if raw else {}

    def create(self, cwd: Path):
        sid = self.api("POST", "/api/sessions", {"cwd": str(cwd)})["id"]
        return self.controller(sid)

    def controller(self, sid: str):
        from freehand import session
        self.api("GET", f"/api/sessions/{sid}")             # opens it, as the hub's controller() does
        return Controller(self, sid, session.sessions_dir() / sid)

    def remove(self, sid: str) -> None:
        self.api("POST", f"/api/sessions/{sid}/delete", {})

    def busy(self) -> bool:
        return bool(self.api("GET", "/api/ping").get("busy"))

    @property
    def controllers(self) -> dict:
        """The sessions there are (the binary does not list which of them it holds open)."""
        from freehand import session
        d = session.sessions_dir()
        return {p.name: SimpleNamespace(dir=p) for p in d.iterdir() if p.is_dir()} if d.is_dir() else {}


class Controller:
    """A session of the server, as the tests use one: its folder, and a message sent to it over the API."""

    def __init__(self, hub: Hub, sid: str, d: Path) -> None:
        self.hub, self.sid, self.dir = hub, sid, d

    def send(self, text: str) -> None:
        self.hub.api("POST", f"/api/sessions/{self.sid}/message", {"text": text})


class Httpd:
    def __init__(self, proc: subprocess.Popen, hub: Hub) -> None:
        self.proc = proc
        self.hub = hub
        port = urllib.parse.urlsplit(hub.url).port
        self.server_address = ("127.0.0.1", port)
        self.RequestHandlerClass = SimpleNamespace(hub=hub)
        self._stopped = threading.Event()

    def serve_forever(self) -> None:          # the process serves; a thread running this just waits for the stop
        self._stopped.wait()

    def shutdown(self) -> None:
        global current
        if self.proc.poll() is None and os.name == "nt":
            # the whole tree: a git or a command the server started must not outlive it (and hold files open)
            subprocess.run(["taskkill", "/T", "/F", "/PID", str(self.proc.pid)], capture_output=True)
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        if current is self:
            current = None
        self._stopped.set()

    def server_close(self) -> None:
        pass


def make_server(cwd, port=0):
    global current
    binary = os.environ["FREEHAND_BIN"]
    proc = subprocess.Popen([binary, "web", "--port", str(port), "--no-open", "--json"], cwd=str(cwd),
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, stdin=subprocess.DEVNULL)
    line = proc.stdout.readline().decode("utf-8", "replace").strip()
    if not line:
        err = proc.stderr.read().decode("utf-8", "replace")
        raise RuntimeError(f"`{binary} web` did not start: {err[:2000]}")
    threading.Thread(target=_drain, args=(proc.stderr,), daemon=True).start()
    threading.Thread(target=_drain, args=(proc.stdout,), daemon=True).start()
    hub = Hub(json.loads(line)["url"], Path(cwd))
    httpd = Httpd(proc, hub)
    current = httpd
    deadline = time.time() + 10
    while time.time() < deadline:
        try:
            hub.api("GET", "/api/ping", timeout=2)
            break
        except OSError:
            time.sleep(0.05)
    return httpd, hub


def _drain(stream) -> None:
    for _ in iter(lambda: stream.read(65536), b""):
        pass


def address(httpd, hub) -> str:
    return hub.url
