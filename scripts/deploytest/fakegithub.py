"""Fake GitHub checks API for scripts/test-deploy.sh.

  python3 -I fakegithub.py PORT DIR

GET /repos/<owner>/<repo>/commits/<sha>/check-runs answers from DIR/<sha>: pass (default when
the file is missing), pending, fail, queued, none (no check runs yet) or broken (HTTP 500).
"""
import json
import os
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port, base = int(sys.argv[1]), sys.argv[2]
PATH = re.compile(r"^/repos/[^/]+/[^/]+/commits/([0-9a-f]{7,40})/check-runs")


def run(status, conclusion):
    return {"id": 1, "name": "test", "status": status, "conclusion": conclusion,
            "head_sha": "x", "app": {"slug": "github-actions"}}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        m = PATH.match(self.path)
        if not m:
            self.send_error(404)
            return
        try:
            with open(os.path.join(base, m.group(1))) as f:
                state = f.read().strip()
        except FileNotFoundError:
            state = "pass"
        if state == "broken":
            self.send_error(500)
            return
        runs = {
            "pass": [run("completed", "success")],
            "fail": [run("completed", "failure")],
            "pending": [run("in_progress", None)],
            "queued": [run("queued", None)],
            "none": [],
        }[state]
        body = json.dumps({"total_count": len(runs), "check_runs": runs}, indent=2).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
