"""The settings and session files under FREEHAND_HOME, read and written as the binary keeps them."""
from __future__ import annotations

import json
import os
import subprocess
import time
import uuid
from pathlib import Path
from typing import Any

from freehand.runtime import auth, providers

DEFAULT_MODEL = "gpt-6.1-sol"
PROVIDER_SETTINGS = ("model", "api_base", "auth", "api_key_env", "request_extra", "context_window",
                     "max_output_tokens", "model_options", "service_tier")
CONNECTION_SETTINGS = ("provider", "gateway", "reasoning_effort", *PROVIDER_SETTINGS)


def auto_titles() -> bool:          # patched by conftest; the binary reads `session_titles` (see conftest)
    return load_settings().get("session_titles", "auto") != "off"


def sessions_dir() -> Path:
    return auth.home() / "sessions"


def settings_path() -> Path:
    return auth.home() / "config.json"


def load_settings() -> dict[str, Any]:
    try:
        data = json.loads(settings_path().read_text(encoding="utf-8"))
    except (FileNotFoundError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def write_settings(data: dict[str, Any]) -> None:
    path = settings_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + f".{uuid.uuid4().hex[:6]}.tmp")
    tmp.write_text(json.dumps(data, indent=1) + "\n", encoding="utf-8")
    os.replace(tmp, path)


def sync_connection(data: dict[str, Any]) -> None:
    cid = data.get("active_connection")
    profiles = data.get("connections", {})
    if cid and isinstance(profiles, dict) and isinstance(profiles.get(cid), dict):
        profiles[cid]["config"] = {k: data[k] for k in CONNECTION_SETTINGS if k in data}


def save_setting(key: str, value: Any) -> None:
    data = load_settings()
    data[key] = value
    sync_connection(data)
    write_settings(data)


def set_default_provider(name: str, extra: dict[str, Any] | None = None) -> None:
    """Through the running server: the same request the page's provider switch makes."""
    from freehand import server
    service = {providers.RESPONSES: "openai", providers.ANTHROPIC: "anthropic"}[name]
    server.current.hub.api("POST", "/api/provider", {"service": service})


def git_root(cwd: Path) -> Path | None:
    try:
        out = subprocess.run(["git", "rev-parse", "--show-toplevel"], cwd=cwd, capture_output=True, text=True)
    except OSError:
        return None
    return Path(out.stdout.strip()).resolve() if out.returncode == 0 and out.stdout.strip() else None


def project_key(cwd: Path) -> str:
    cwd = Path(cwd).resolve()
    return str(git_root(cwd) or cwd)


def set_trust(cwd: Path, trusted: bool) -> None:
    data = load_settings()
    projects = dict(data["projects"]) if isinstance(data.get("projects"), dict) else {}
    projects[project_key(cwd)] = "trusted" if trusted else "untrusted"
    data["projects"] = projects
    write_settings(data)


def create(cwd: Path, *, interactive: bool, **_) -> Path:
    """A session folder as a new session leaves it, before anything is said in it."""
    sid = time.strftime("%Y%m%d-%H%M%S") + "-" + uuid.uuid4().hex[:6]
    d = sessions_dir() / sid
    d.mkdir(parents=True)
    (d / "prompt.md").write_text("", encoding="utf-8")
    (d / "config.json").write_text(json.dumps({"cwd": str(cwd)}, indent=1) + "\n", encoding="utf-8")
    info = {"id": sid, "cwd": str(cwd), "project": str(cwd),
            "created": time.strftime("%Y-%m-%dT%H:%M:%S%z"), "interactive": interactive}
    (d / "session.json").write_text(json.dumps(info, indent=1) + "\n", encoding="utf-8")
    return d


def project_path(info: dict[str, Any]) -> str | None:
    return info.get("project", info.get("cwd"))


def info(d: Path) -> dict[str, Any]:
    try:
        data = json.loads((d / "session.json").read_text(encoding="utf-8"))
    except (FileNotFoundError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def set_title(d: Path, title: str) -> None:
    path = d / "session.json"
    data = json.loads(path.read_text(encoding="utf-8"))
    data["title"] = title
    path.write_text(json.dumps(data, indent=1) + "\n", encoding="utf-8")


__all__ = ["providers"]
