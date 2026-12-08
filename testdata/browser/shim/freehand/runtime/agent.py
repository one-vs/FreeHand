"""Agent(session_dir): a turn on that session run by another process — the binary's own command line."""
from __future__ import annotations

import json
import os
import subprocess
from pathlib import Path


class Agent:
    def __init__(self, d: Path) -> None:
        self.dir = Path(d)
        self.log_to_stderr = True

    def start(self) -> None:
        pass

    def submit(self, text: str) -> None:
        cwd = json.loads((self.dir / "session.json").read_text(encoding="utf-8")).get("cwd")
        subprocess.run([os.environ["FREEHAND_BIN"], "--resume", self.dir.name, "-p", text], cwd=cwd,
                       stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
