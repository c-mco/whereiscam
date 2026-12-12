"""Keeps requests going through nginx during a deploy and counts the ones that fail.

  python3 -I load.py BASE_URL STOP_FILE RESULT_FILE

Runs until STOP_FILE exists, then writes {"ok": n, "failed": n, "failing_for_s": s, ...} to
RESULT_FILE, with how many seconds lay between the first and last failure. A failure is a 5xx or a connection error. Mixes page loads, the status API,
static files and a POST that the app rejects (bad email), so POSTs are covered too.
"""
import json
import os
import sys
import threading
import time
import urllib.error
import urllib.request

base, stop_file, result_file = sys.argv[1], sys.argv[2], sys.argv[3]
REQUESTS = [
    ("GET", "/", None),
    ("GET", "/api/status", None),
    ("GET", "/static/home.css", None),
    ("POST", "/api/alerts/subscribe", b'{"email":"not-an-email"}'),
]
lock = threading.Lock()
ok = 0
failed = 0
errors = {}
first_fail = None
last_fail = None


def worker(n):
    global ok, failed, first_fail, last_fail
    i = n
    while not os.path.exists(stop_file):
        method, path, body = REQUESTS[i % len(REQUESTS)]
        i += 1
        req = urllib.request.Request(base + path, data=body, method=method,
                                     headers={"Content-Type": "application/json"})
        problem = None
        try:
            with urllib.request.urlopen(req, timeout=10) as r:
                r.read()
        except urllib.error.HTTPError as e:
            if e.code >= 500:
                problem = f"{method} {path} -> {e.code}"
        except Exception as e:  # noqa: BLE001 - any failure to get an answer counts
            problem = f"{method} {path} -> {type(e).__name__}"
        with lock:
            if problem:
                now = time.time()
                first_fail = first_fail or now
                last_fail = now
                failed += 1
                errors[problem] = errors.get(problem, 0) + 1
            else:
                ok += 1
        time.sleep(0.02)


threads = [threading.Thread(target=worker, args=(n,)) for n in range(4)]
for t in threads:
    t.start()
for t in threads:
    t.join()
with open(result_file, "w") as f:
    window = round(last_fail - first_fail, 1) if first_fail else 0
    json.dump({"ok": ok, "failed": failed, "failing_for_s": window, "errors": errors}, f)
