"""`failing` of the in-process suite's test_failures module, which a browser test imports (its own tests are not
here: they run the in-process runtime)."""
from __future__ import annotations

from http.server import BaseHTTPRequestHandler

from fakes import send_json


def failing(status, payload, hits, headers=None):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass

        def do_POST(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            hits.append(1)
            if isinstance(payload, bytes):
                self.send_response(status)
                self.send_header("Content-Type", "text/html")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
            else:
                send_json(self, status, payload, headers)
    return Handler
