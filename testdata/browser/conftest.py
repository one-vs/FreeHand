"""Browser tests run against the binary named by FREEHAND_BIN.

The harness differs from the in-process one only where it has to: `freehand` here is the package in shim/, which
starts `$FREEHAND_BIN web --port 0 --no-open --json` and talks to it over HTTP and through the files of FREEHAND_HOME.
A test that needs to patch the server's own process is marked `inprocess("why")` and skipped, with its reason."""
import argparse
import hashlib
import json
import os
import sys
import warnings
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).parent / "shim"))
collect_ignore = ["shim"]

if sys.platform == "win32":
    # Every process the tests start (the server, the browser, what they start) gets a hidden console of its own,
    # never a window on the desktop of whoever runs the suite.
    import subprocess

    class _Hidden(subprocess.Popen):
        def __init__(self, *args, **kwargs):
            kwargs["creationflags"] = kwargs.get("creationflags", 0) | subprocess.CREATE_NO_WINDOW
            super().__init__(*args, **kwargs)

    subprocess.Popen = _Hidden

    # The tests write text files as POSIX does (their expectations hold LF line ends), not with CRLF.
    _write_text = Path.write_text

    def _posix_write_text(self, data, encoding=None, errors=None, newline="\n"):
        return _write_text(self, data, encoding=encoding, errors=errors, newline=newline)

    Path.write_text = _posix_write_text


def shard(value):
    try:
        index, count = (int(part) for part in value.split("/"))
        if 1 <= index <= count:
            return index, count
    except ValueError:
        pass
    raise argparse.ArgumentTypeError("shard must be INDEX/COUNT with 1 <= INDEX <= COUNT")


def pytest_addoption(parser):
    parser.addoption("--suite", choices=("all", "core", "browser"), default="all",
                     help="Run all tests, non-browser tests, or real-browser tests")
    parser.addoption("--shard", type=shard, help="Run one deterministic shard, e.g. 1/3")
    parser.addoption("--require-browser", action="store_true", help="Fail instead of skipping missing browser tests")


def pytest_configure(config):
    config.addinivalue_line("markers", "inprocess(reason): patches the server's own process; skipped with the binary")
    config.addinivalue_line("markers", "browser: drives a real browser")


@pytest.hookimpl(tryfirst=True)
def pytest_collection_modifyitems(config, items):
    for item in items:
        mark = item.get_closest_marker("inprocess")
        if mark is not None:
            item.add_marker(pytest.mark.skip(reason="inprocess: " + (mark.args[0] if mark.args else "")))
    suite, partition = config.getoption("--suite"), config.getoption("--shard")
    selected, deselected = [], []
    for item in items:
        if "chrome_binary" in item.fixturenames:
            item.add_marker(pytest.mark.browser)
        browser = item.get_closest_marker("browser") is not None
        keep = suite == "all" or browser == (suite == "browser")
        if keep and partition:
            index, count = partition
            bucket = int.from_bytes(hashlib.sha256(item.nodeid.encode()).digest()[:8], "big") % count
            keep = bucket == index - 1
        (selected if keep else deselected).append(item)
    if deselected:
        config.hook.pytest_deselected(items=deselected)
        items[:] = selected


@pytest.fixture
def chrome_binary():
    # The dependency follows a page fixture when another module imports or renames it.
    from test_web_e2e import _find_chrome
    chrome = _find_chrome()
    if not chrome:
        pytest.skip("Chrome/Chromium not installed")
    return chrome


def pytest_sessionstart(session):
    # A shell without job control starts a background job (`pytest &`) with SIGINT ignored, and every process the
    # tests start would inherit that: the tests that interrupt one would then wait for an exit that never comes.
    import signal
    if signal.getsignal(signal.SIGINT) is signal.SIG_IGN:
        signal.signal(signal.SIGINT, signal.default_int_handler)
    if not os.environ.get("FREEHAND_BIN"):
        raise pytest.UsageError("Set FREEHAND_BIN to the freehand binary these tests run against.")
    if session.config.getoption("--require-browser"):
        from test_web_e2e import _find_chrome
        if not _find_chrome():
            raise pytest.UsageError("UI tests require Chrome/Chromium. Install it or set FREEHAND_CHROME.")


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_makereport(item, call):
    outcome = yield
    report = outcome.get_result()
    directory = os.environ.get("FREEHAND_UI_ARTIFACTS")
    if report.failed and directory:
        from test_web_e2e import CDPPage
        for index, page in enumerate(CDPPage.live):
            try:
                page.capture_failure(directory, f"{item.nodeid}-{index}")
            except Exception as error:
                warnings.warn(f"Could not capture UI failure artifacts: {type(error).__name__}")


@pytest.fixture(autouse=True)
def isolated_home(tmp_path, monkeypatch):
    """Never read or write the real ~/.freehand (a real sign-in must not reach the fake servers)."""
    home = tmp_path / "freehand-home"
    monkeypatch.setenv("FREEHAND_HOME", str(home))
    monkeypatch.delenv("FREEHAND_AUTH_BASE", raising=False)
    for key in ("COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "FREEHAND_COPILOT_PYTHON"):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.delenv("OPENAI_API_KEY", raising=False)      # tests talk to fake servers only
    # naming a session takes a model call of its own, which scripted fake servers do not expect; tests of it turn it on
    monkeypatch.setattr("freehand.session.auto_titles", lambda: False)
    # nor a model list fetched ahead of a picker (the tests of it turn it on); each test starts with none kept
    monkeypatch.setattr("freehand.ui.WARM", False)
    monkeypatch.setattr("freehand.ui._models_seen", {})
    # the binary's own switch for the same: no title call of its own
    home.mkdir(parents=True, exist_ok=True)
    (home / "config.json").write_text(json.dumps({"session_titles": "off"}) + "\n", encoding="utf-8")
    return home
