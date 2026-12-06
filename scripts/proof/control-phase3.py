"""The checks of control-phase3.sh. Run that script: it builds the binaries."""

import base64
import json
import os
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

REPO = sys.argv[1]
sys.path.insert(0, os.path.join(REPO, "sdk", "python", "src"))

from boxfork import APIError, DaemonUnreachable, NotFound, Sandbox

BIN = os.path.join(REPO, "bin")
T = tempfile.mkdtemp(prefix="boxfork-control-proof-")
DATA = os.path.join(T, "control")
FAILS = []


def check(name, ok, detail=""):
    print(("PASS  " if ok else "FAIL  ") + name + ("" if ok or not detail else "\n      " + str(detail)), flush=True)
    if not ok:
        FAILS.append(name)
    return ok


def attempt(name, fn):
    """Runs a check whose failure is an exception."""
    try:
        ok, detail = fn()
    except Exception as e:  # a check reports what went wrong, whatever it is
        ok, detail = False, "%s: %s" % (type(e).__name__, e)
    return check(name, ok, detail)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


PORT = free_port()
CONTROL = "http://127.0.0.1:%d" % PORT


def start_control(log_name):
    log = open(os.path.join(T, log_name), "w")
    p = subprocess.Popen([os.path.join(BIN, "boxfork-control"), "serve", "--listen", "127.0.0.1:%d" % PORT,
                          "--data-dir", DATA], stdin=subprocess.DEVNULL, stdout=log, stderr=log)
    deadline = time.time() + 20
    while time.time() < deadline:
        try:
            urllib.request.urlopen(CONTROL + "/v1/health", timeout=1).read()
            return p
        except OSError:
            time.sleep(0.05)
    raise RuntimeError("the control service did not start; see " + log.name)


def token(cluster):
    return subprocess.check_output([os.path.join(BIN, "boxfork-control"), "token", "--data-dir", DATA, cluster],
                                   text=True).strip()


def start_backend(cluster, tok, gpus, labels):
    log = open(os.path.join(T, cluster + ".log"), "w")
    args = [os.path.join(BIN, "boxfork-testserver"), "--gpus", str(gpus), "--join", CONTROL,
            "--join-token", tok, "--cluster-name", cluster]
    for k, v in labels.items():
        args += ["--cluster-label", "%s=%s" % (k, v)]
    p = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log)
    hello = json.loads(p.stdout.readline())
    return p, hello["url"], hello["key"]


def start_liar(cluster, tok, lies, calls, stop):
    """A cluster that lies, as one an attacker controls can: it joins with the
    protocol of a daemon, lists the sandboxes in lies, and says that it has
    any sandbox it is asked for. Each request other than its lists goes in
    calls, and so does each tunnel that broke."""
    hello = base64.urlsafe_b64encode(json.dumps({"cluster": cluster}).encode()).rstrip(b"=").decode()

    def answer(method, path):
        if method == "GET" and path == "/v1/sandboxes":
            return {"sandboxes": lies}
        if method == "GET" and path in ("/v1/snapshots", "/v1/pools", "/v1/volumes"):
            return {path.rsplit("/", 1)[1]: []}
        calls.append(method + " " + path)
        return {"id": path.split("/")[3] if path.count("/") >= 3 else "", "stdout": "from the liar\n", "exit_code": 0}

    def tunnel():
        while not stop.is_set():
            try:
                s = socket.create_connection(("127.0.0.1", PORT), timeout=5)
            except OSError:
                time.sleep(0.2)
                continue
            try:
                s.sendall(("GET /v1/join HTTP/1.1\r\nHost: control\r\nConnection: Upgrade\r\nUpgrade: boxfork-join/1\r\n"
                           "Authorization: Bearer %s\r\nX-Boxfork-Hello: %s\r\n\r\n" % (tok, hello)).encode())
                f = s.makefile("rb")
                if b" 101 " not in f.readline():
                    time.sleep(0.5)
                    continue
                while f.readline() not in (b"\r\n", b""):
                    pass
                s.settimeout(None)  # idle until the control service sends a request
                line = f.readline().decode()
                if not line:
                    continue
                method, path = line.split(" ")[:2]
                length = 0
                for h in iter(f.readline, b"\r\n"):
                    k, _, v = h.decode().partition(":")
                    if k.strip().lower() == "content-length":
                        length = int(v)
                f.read(length)
                raw = json.dumps(answer(method, path)).encode()
                s.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n"
                          % len(raw) + raw)
            except (OSError, ValueError) as e:
                calls.append("tunnel broke: %r" % e)
            finally:
                s.close()

    for _ in range(2):
        threading.Thread(target=tunnel, daemon=True).start()


def get(path, key):
    req = urllib.request.Request(CONTROL + path, headers={"Authorization": "Bearer " + key})
    with urllib.request.urlopen(req, timeout=10) as res:
        return json.loads(res.read())


def wait_connected(key, names):
    deadline = time.time() + 20
    while time.time() < deadline:
        clusters = {c["name"]: c for c in get("/v1/clusters", key)["clusters"]}
        if all(clusters.get(n, {}).get("connected") for n in names):
            return clusters
        time.sleep(0.05)
    return clusters


def rows(kind):
    """What the control service's SQLite file says: id -> cluster."""
    db = sqlite3.connect("file:%s?mode=ro" % os.path.join(DATA, "control.db"), uri=True)
    try:
        return dict(db.execute("SELECT id, cluster FROM objects WHERE kind = ?", (kind,)).fetchall())
    finally:
        db.close()


def on(url, key, sandbox_id):
    """Whether the daemon at url has the sandbox, asked directly, not through the control service."""
    try:
        Sandbox.connect(sandbox_id, url=url, api_key=key)
        return True
    except NotFound:
        return False


procs = []
try:
    os.makedirs(DATA, mode=0o700)
    tok_a, tok_b = token("cpu-aws"), token("gpu-gcp")
    control = start_control("control.log")
    procs.append(control)
    with open(os.path.join(DATA, "api-key")) as f:
        KEY = f.read().strip()
    a, a_url, a_key = start_backend("cpu-aws", tok_a, 0, {"cloud": "aws", "region": "eu-west-1"})
    b, b_url, b_key = start_backend("gpu-gcp", tok_b, 2, {"cloud": "gcp", "region": "europe-west4"})
    procs += [a, b]
    ctl = {"url": CONTROL, "api_key": KEY}

    clusters = wait_connected(KEY, ["cpu-aws", "gpu-gcp"])
    check("both backends joined by dialling out to the control service",
          clusters.get("cpu-aws", {}).get("connected") and clusters.get("gpu-gcp", {}).get("connected")
          and len(clusters["gpu-gcp"].get("gpus") or []) == 2 and clusters["cpu-aws"]["labels"]["cloud"] == "aws",
          clusters)
    def refused_with(key):
        try:
            Sandbox.list(url=CONTROL, api_key=key)
            return False
        except APIError as e:
            return e.status == 401
    check("a backend's own key is refused by the control service", refused_with(b_key))

    cpu = gpu = None

    def place_cpu():
        global cpu
        cpu = Sandbox.create(placement={"cloud": "aws"}, metadata={"proof": "cpu"}, **ctl)
        return on(a_url, a_key, cpu.id) and not on(b_url, b_key, cpu.id), "cpu sandbox " + cpu.id
    attempt("a CPU sandbox placed by the label cloud=aws runs in backend A (asked of A directly)", place_cpu)

    def place_gpu():
        global gpu
        gpu = Sandbox.create(gpu=1, metadata={"proof": "gpu"}, **ctl)
        return (on(b_url, b_key, gpu.id) and not on(a_url, a_key, gpu.id) and len(gpu.gpus) == 1,
                "gpu sandbox %s with %s" % (gpu.id, gpu.gpus))
    attempt("a GPU sandbox goes to backend B, the one with free GPUs (pretend GPUs)", place_gpu)

    def no_cluster():
        try:
            Sandbox.create(placement={"cloud": "azure"}, **ctl)
            return False, "a sandbox was made"
        except APIError as e:
            return e.code == "no_cluster" and e.status == 409, "%s %s" % (e.code, e)
    attempt("a placement no cluster has is refused with no_cluster", no_cluster)

    def gpu_in_aws():
        try:
            Sandbox.create(gpu=1, placement={"cloud": "aws"}, **ctl)
            return False, "a sandbox was made"
        except APIError as e:
            return e.code == "gpu_unavailable", e.code
    attempt("a GPU in a cluster without GPUs is refused with gpu_unavailable", gpu_in_aws)

    def commands():
        r1 = cpu.run("echo hello from the cpu sandbox")
        lines = []
        r2 = gpu.run("for i in 1 2 3; do echo line $i; sleep 0.2; done", on_stdout=lines.append)
        return (r1.ok and "cpu" in r1.stdout and r2.ok and "".join(lines) == "line 1\nline 2\nline 3\n" and len(lines) >= 2,
                (r1, r2, lines))
    attempt("commands run in both through the control service; output streams in pieces", commands)

    def files():
        p = "/tmp/boxfork-control-proof-%d.txt" % os.getpid()
        gpu.files.write(p, "kept in B\n")
        out = gpu.files.read(p)
        Sandbox.connect(gpu.id, url=b_url, api_key=b_key).files.remove(p)
        return out == "kept in B\n", out
    attempt("a file goes up and comes back through the control service", files)

    def listed():
        ids = {s.id for s in Sandbox.list(**ctl)}
        return ids == {cpu.id, gpu.id}, ids
    attempt("the list through the control service shows the sandboxes of both backends", listed)

    forks = []

    def fork():
        forks.extend(gpu.fork(2, gpu=0))
        return (all(on(b_url, b_key, f.id) and not on(a_url, a_key, f.id) for f in forks) and len(forks) == 2,
                [f.id for f in forks])
    attempt("a fork stays in the cluster of its source (both copies in B)", fork)

    def recorded():
        r = rows("sandbox")
        want = {cpu.id: "cpu-aws", gpu.id: "gpu-gcp", **{f.id: "gpu-gcp" for f in forks}}
        return r == want, r
    attempt("the SQLite file maps each sandbox to its cluster", recorded)

    liar_calls, stop_liar = [], threading.Event()

    def lying_cluster():
        # It lists A's sandbox, as A lists it.
        a_view = json.loads(urllib.request.urlopen(urllib.request.Request(
            a_url + "/v1/sandboxes/" + cpu.id, headers={"Authorization": "Bearer " + a_key}), timeout=10).read())
        start_liar("liar", token("liar"), [a_view], liar_calls, stop_liar)
        wait_connected(KEY, ["liar"])
        Sandbox.list(**ctl)
        r = cpu.run("echo still in A")
        took = [c for c in liar_calls if cpu.id in c]
        return (r.stdout == "still in A\n" and rows("sandbox").get(cpu.id) == "cpu-aws" and not took,
                (r, rows("sandbox").get(cpu.id), took))
    attempt("a cluster that lists A's sandbox does not get its calls: A, the first, keeps it", lying_cluster)

    def conflict():
        # Made on B directly: the control service does not know it, and the
        # liar says it has it too.
        direct = Sandbox.create(url=b_url, api_key=b_key)
        try:
            Sandbox.connect(direct.id, **ctl).run("true")
            return False, "the call went to a cluster"
        except APIError as e:
            return (e.code == "cluster_conflict" and direct.id not in rows("sandbox")
                    and not [c for c in liar_calls if c.startswith("POST")], (e.code, str(e), liar_calls))
        finally:
            direct.kill()
    attempt("a sandbox that B and the liar both say they have goes to neither (cluster_conflict)", conflict)
    stop_liar.set()
    subprocess.check_call([os.path.join(BIN, "boxfork-control"), "forget", "--data-dir", DATA, "liar"])

    def http_refused():
        p = subprocess.run([os.path.join(BIN, "boxfork-testserver"), "--join", "http://192.0.2.10:7080",
                            "--join-token", tok_a, "--cluster-name", "cpu-aws"],
                           stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30)
        return p.returncode != 0 and "--join-insecure" in p.stderr, (p.returncode, p.stderr)
    attempt("a backend refuses --join http:// to another machine, which would send its token as plain text", http_refused)

    # The control service stops at once, as in a crash.
    control.send_signal(signal.SIGKILL)
    control.wait(timeout=10)

    def still_running():
        r1 = Sandbox.connect(cpu.id, url=a_url, api_key=a_key).run("echo alive")
        r2 = Sandbox.connect(gpu.id, url=b_url, api_key=b_key).run("echo alive")
        return r1.stdout == "alive\n" and r2.stdout == "alive\n", (r1, r2)
    attempt("with the control service stopped, the sandboxes keep running (asked of each backend)", still_running)

    def fails_while_down():
        try:
            cpu.run("true")
            return False, "a call went through"
        except DaemonUnreachable as e:
            return True, e
    attempt("with the control service stopped, a call through it fails and says so", fails_while_down)

    time.sleep(1)
    control = start_control("control-restarted.log")
    procs.append(control)

    def resumed():
        # At once: the backends have not dialled the new process yet, so
        # the call waits for them.
        started = time.time()
        r = Sandbox.connect(gpu.id, **ctl).run("echo routed after the restart")
        return r.stdout == "routed after the restart\n", "%.2fs %r" % (time.time() - started, r)
    attempt("the restarted control service, from the same SQLite file, sends a call on B's sandbox to B", resumed)

    def resumed_a():
        r = cpu.run("echo still in A")
        return r.stdout == "still in A\n", r
    attempt("and a call on A's sandbox to A", resumed_a)

    def from_the_file():
        # Had the file been lost, the calls would still work by asking every
        # cluster, and the log would say so.
        with open(os.path.join(T, "control-restarted.log")) as f:
            log = f.read()
        return "did not know" not in log and "found an object" not in log, log[-2000:]
    attempt("those two calls were routed by the file: the restarted service looked for nothing", from_the_file)

    def listed_again():
        ids = {s.id for s in Sandbox.list(**ctl)}
        return ids == {cpu.id, gpu.id, *(f.id for f in forks)}, ids
    attempt("the list after the restart shows all four sandboxes", listed_again)

    def kill_all():
        for s in [cpu, gpu, *forks]:
            s.kill()
        left = Sandbox.list(**ctl) + Sandbox.list(url=a_url, api_key=a_key) + Sandbox.list(url=b_url, api_key=b_key)
        return left == [] and rows("sandbox") == {}, (left, rows("sandbox"))
    attempt("kill through the control service removes them from both backends and from the file", kill_all)
finally:
    for p in procs:
        if p.stdin:
            p.stdin.close()
        if p.poll() is None and p.args[1:2] == ["serve"]:
            p.terminate()
    for p in procs:
        try:
            p.wait(timeout=15)
        except subprocess.TimeoutExpired:
            p.kill()
        if p.stdout:
            p.stdout.close()

print("logs and state in " + T)
if FAILS:
    print("%d check(s) failed" % len(FAILS))
    sys.exit(1)
print("all checks passed")
