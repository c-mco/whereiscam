"""A tiny stand-in for launchd, for scripts/test-deploy.sh.

  python3 -I fakelaunchd.py daemon DIR       run the supervisor (until killed)
  python3 -I fakelaunchd.py client DIR ARGS  what the fake `launchctl` runs

Jobs are JSON files in DIR/jobs/<label>.json:
  {"program": [...], "cwd": "...", "env": {...}, "run_at_load": true,
   "keep_alive": true | false | "crashed", "stdout": "...", "stderr": "..."}
("crashed" is launchd's KeepAlive {SuccessfulExit: false}.)

Supported launchctl commands, with gui/<uid>/<label> targets:
  print, kickstart [-k], kill SIGTERM|SIGKILL|TERM|KILL, bootstrap gui/<uid> <plist-or-label>, bootout
Like launchd, a KeepAlive job isn't restarted sooner than 10 s after it last started.

To act out macOS killing the first launch of a new build (login-item launch constraint), create
DIR/codesign-kill/<label>: the job's next start fails, `print` shows
"last exit reason = OS_REASON_CODESIGNING", and the file is removed.
"""
import json
import os
import signal
import socket
import subprocess
import sys
import threading
import time

THROTTLE = 10.0


class Job:
    def __init__(self, label, spec):
        self.label = label
        self.spec = spec
        self.proc = None
        self.started = 0.0
        self.last_exit = None
        self.last_reason = None
        self.want_stop = False
        self.base = None

    def running(self):
        return self.proc is not None and self.proc.poll() is None

    def start(self):
        if self.running():
            return
        flag = os.path.join(self.base or "", "codesign-kill", self.label)
        if self.base and os.path.exists(flag):
            os.unlink(flag)
            self.proc = None
            self.last_exit = None
            self.last_reason = "OS_REASON_CODESIGNING"
            self.started = time.time()
            if self.spec.get("keep_alive") is True:
                self.restart_at = self.started + THROTTLE
            return
        self.last_reason = None
        env = dict(os.environ)
        env.update(self.spec.get("env", {}))
        out = open(self.spec["stdout"], "ab")
        err = open(self.spec["stderr"], "ab")
        try:
            self.proc = subprocess.Popen(self.spec["program"], cwd=self.spec["cwd"], env=env,
                                         stdout=out, stderr=err, stdin=subprocess.DEVNULL,
                                         start_new_session=True)
        except OSError as e:
            err.write(f"fakelaunchd: can't start {self.label}: {e}\n".encode())
            self.proc = None
            self.last_exit = 78
        finally:
            out.close()
            err.close()
        self.started = time.time()


class Launchd:
    def __init__(self, base):
        self.base = base
        self.jobs = {}
        self.lock = threading.Lock()

    def load(self, label):
        with open(os.path.join(self.base, "jobs", label + ".json")) as f:
            spec = json.load(f)
        job = Job(label, spec)
        job.base = self.base
        self.jobs[label] = job
        if spec.get("run_at_load"):
            job.start()

    def tick(self):
        with self.lock:
            for job in self.jobs.values():
                if job.proc is None or job.proc.poll() is None:
                    continue
                code = job.proc.returncode
                job.proc = None
                job.last_exit = code
                ka = job.spec.get("keep_alive")
                again = ka is True or (ka == "crashed" and code != 0)
                if again:
                    job.restart_at = max(time.time(), job.started + THROTTLE)
            now = time.time()
            for job in self.jobs.values():
                at = getattr(job, "restart_at", None)
                if at is not None and job.proc is None and now >= at:
                    job.restart_at = None
                    job.start()

    def handle(self, args):
        if not args:
            return 64, "usage"
        cmd, rest = args[0], args[1:]
        with self.lock:
            if cmd == "bootstrap":
                label = os.path.basename(rest[-1])
                for ext in (".plist", ".json"):
                    if label.endswith(ext):
                        label = label[: -len(ext)]
                if label in self.jobs:
                    return 37, "already loaded"
                self.load(label)
                return 0, ""
            target = rest[-1] if rest else ""
            label = target.split("/")[-1]
            job = self.jobs.get(label)
            if job is None:
                return 113, f'Could not find service "{label}" in domain'
            if cmd == "print":
                lines = [f"{target} = {{", "\tstate = " + ("running" if job.running() else "not running")]
                if job.running():
                    lines.append(f"\tpid = {job.proc.pid}")
                if job.last_exit is not None:
                    lines.append(f"\tlast exit code = {job.last_exit}")
                if job.last_reason:
                    lines.append(f"\tlast exit reason = {job.last_reason}")
                lines.append("}")
                return 0, "\n".join(lines)
            if cmd == "kickstart":
                if "-k" in rest and job.running():
                    job.proc.send_signal(signal.SIGTERM)
                    try:
                        job.proc.wait(20)
                    except subprocess.TimeoutExpired:
                        job.proc.kill()
                        job.proc.wait()
                    job.last_exit = job.proc.returncode
                    job.proc = None
                job.restart_at = None
                job.start()
                return 0, ""
            if cmd == "kill":
                sig = rest[0].upper().replace("SIG", "")
                if job.running():
                    job.proc.send_signal(getattr(signal, "SIG" + sig))
                return 0, ""
            if cmd == "bootout":
                if job.running():
                    job.proc.send_signal(signal.SIGTERM)
                    try:
                        job.proc.wait(20)
                    except subprocess.TimeoutExpired:
                        job.proc.kill()
                del self.jobs[label]
                return 0, ""
        return 64, f"unsupported: {cmd}"


def daemon(base):
    ld = Launchd(base)
    path = os.path.join(base, "sock")
    if os.path.exists(path):
        os.unlink(path)
    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    srv.bind(path)
    srv.listen(16)

    def stop(*_):
        for job in ld.jobs.values():
            if job.running():
                job.proc.send_signal(signal.SIGTERM)
        deadline = time.time() + 10
        for job in ld.jobs.values():
            if job.proc is not None:
                try:
                    job.proc.wait(max(0.1, deadline - time.time()))
                except subprocess.TimeoutExpired:
                    job.proc.kill()
        os._exit(0)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)

    def ticker():
        while True:
            ld.tick()
            time.sleep(0.1)

    threading.Thread(target=ticker, daemon=True).start()
    while True:
        conn, _ = srv.accept()
        with conn:
            data = b""
            while not data.endswith(b"\n"):
                chunk = conn.recv(4096)
                if not chunk:
                    break
                data += chunk
            try:
                code, out = ld.handle(json.loads(data))
            except Exception as e:  # noqa: BLE001 - report anything back to the client
                code, out = 1, f"fakelaunchd error: {e}"
            conn.sendall(json.dumps([code, out]).encode())


def client(base, args):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.connect(os.path.join(base, "sock"))
    s.sendall(json.dumps(args).encode() + b"\n")
    data = b""
    while True:
        chunk = s.recv(65536)
        if not chunk:
            break
        data += chunk
    code, out = json.loads(data)
    if out:
        print(out, file=sys.stdout if code == 0 else sys.stderr)
    return code


if __name__ == "__main__":
    if sys.argv[1] == "daemon":
        daemon(sys.argv[2])
    else:
        sys.exit(client(sys.argv[2], sys.argv[3:]))
