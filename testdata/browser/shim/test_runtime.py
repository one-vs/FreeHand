"""`serve` of the in-process suite's test_runtime module, which a browser test imports."""
from __future__ import annotations

import threading
from http.server import ThreadingHTTPServer


def serve(handler_cls):
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server, f"http://127.0.0.1:{server.server_address[1]}"
