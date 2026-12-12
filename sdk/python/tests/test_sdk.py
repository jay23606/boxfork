"""Tests of the SDK against the daemon's real API on an in-memory engine.

Run from the repository root with `make test-python`, which builds the test
server first. Its sandboxes are ordinary processes of this machine, so every
path used here is under the server's own temporary directory.

The classes listed in CONTRACT run two times: against the sync client, and
against the async client as the bridge in clients.py drives it.
"""

import gc
import http.server
import inspect
import json
import logging
import os
import select
import signal
import socket
import struct
import subprocess
import sys
import threading
import time
import types
import unittest
import urllib.request
from unittest import mock
import warnings

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))

import boxfork  # noqa: E402
from boxfork import (BoxforkError, APIError, CommandError, DaemonUnreachable, GPUCheckFailed, GPUUnavailable, NotFound,  # noqa: E402
                      BridgeCut, Mount, Pool, Sandbox, Snapshot, Toolkit, Unauthorized, Volume)
import clients
from relay import Relay, certificate

SERVER = None
DIR = ""

#: A second test server, which serves the same API over HTTPS. The TLS of
#: the daemon is Go's, and a client's half-close goes under it, so the tests
#: of that path run against this server and not against a stand-in.
TLS_SERVER = None
TLS_URL = ""
TLS_CERT = ""


def setUpModule():
    global SERVER, DIR, TLS_SERVER, TLS_URL, TLS_CERT
    binary = os.environ.get("BOXFORK_TESTSERVER") or os.path.join(
        os.path.dirname(__file__), "..", "..", "..", "bin", "boxfork-testserver")
    SERVER = subprocess.Popen([binary, "--gpus", "1"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    hello = json.loads(SERVER.stdout.readline())
    os.environ["BOXFORK_URL"], os.environ["BOXFORK_API_KEY"] = hello["url"], hello["key"]
    DIR = hello["dir"]
    TLS_CERT, tls_key = certificate(DIR)
    TLS_SERVER = subprocess.Popen([binary, "--gpus", "1", "--tls-cert", TLS_CERT, "--tls-key", tls_key],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    TLS_URL = json.loads(TLS_SERVER.stdout.readline())["url"]


def tearDownModule():
    clients.close()
    for server in (SERVER, TLS_SERVER):
        server.stdin.close()
        server.wait(timeout=10)
        server.stdout.close()


#: Where the files of the client under test go: the async run has a folder of its own.
FILES = ""


def path(*parts):
    return os.path.join(FILES, *parts)


class Base(unittest.TestCase):
    #: The client under test; see CONTRACT at the end.
    client = "sync"

    def setUp(self):
        global FILES
        FILES = DIR if self.client == "sync" else os.path.join(DIR, self.client)
        os.makedirs(FILES, exist_ok=True)
        self.c = clients.CLIENTS[self.client]
        self.Sandbox, self.Pool, self.Snapshot, self.Volume = self.c.Sandbox, self.c.Pool, self.c.Snapshot, self.c.Volume
        self.gpus, self.host_info = self.c.gpus, self.c.host_info
        self.addCleanup(self.remove_everything)

    def remove_everything(self):
        for pool in Pool.list():
            pool.delete()
        for info in Sandbox.list():
            Sandbox.connect(info.id).kill()
        for snap in Snapshot.list():
            snap.delete()
        for volume in Volume.list():
            volume.delete()

    def sandbox(self, *args, **kwargs):
        return self.Sandbox.create(*args, **kwargs)

    def over_https(self):
        """The address of the test server that serves the same API over
        HTTPS, with its certificate trusted for the rest of the test."""
        saved = os.environ.get("SSL_CERT_FILE")
        os.environ["SSL_CERT_FILE"] = TLS_CERT

        def restore():
            if saved is None:
                os.environ.pop("SSL_CERT_FILE", None)
            else:
                os.environ["SSL_CERT_FILE"] = saved
        self.addCleanup(restore)
        return TLS_URL


class TestCommands(Base):
    def test_create_and_describe(self):
        before = time.time()
        sbx = self.sandbox("python:3.12", timeout=600, cpus=2, memory_mb=512, metadata={"job": "7"}, network=False)
        info = sbx.info
        self.assertTrue(sbx.id.startswith("sbx_"))
        self.assertEqual((info.image, info.state, info.cpus, info.memory_mb, info.network, info.metadata),
                         ("python:3.12", "running", 2, 512, False, {"job": "7"}))
        self.assertAlmostEqual(info.expires_at.timestamp(), before + 600, delta=10)
        self.assertAlmostEqual(info.created_at.timestamp(), before, delta=10)
        self.assertEqual([s.id for s in self.Sandbox.list()], [sbx.id])
        self.assertEqual(self.Sandbox.connect(sbx.id).info.metadata, {"job": "7"})
        # 0 means it never expires; left out, the host's default applies.
        self.assertIsNone(self.sandbox(timeout=0).info.expires_at)
        self.assertIsNotNone(self.sandbox().info.expires_at)
        # Suspended when idle only if asked, and never sooner than the host
        # allows.
        self.assertEqual(info.suspend_after, 0)
        self.assertEqual(self.sandbox(suspend_after=90).info.suspend_after, 90)
        self.assertEqual(self.sandbox(suspend_after=0).info.suspend_after, 0)
        with self.assertRaises(boxfork.APIError) as bad:
            self.sandbox(suspend_after=2)
        self.assertEqual((bad.exception.code, len(self.Sandbox.list())), ("invalid_request", 5))

    def test_run(self):
        sbx = self.sandbox()
        r = sbx.run("echo out; echo err >&2; exit 3")
        self.assertEqual((r.stdout, r.stderr, r.exit_code, r.ok), ("out\n", "err\n", 3, False))
        self.assertTrue(sbx.commands.run("true").ok)
        # A list is run exactly as given: nothing re-splits or expands it.
        r = sbx.run(["printf", "%s|", "a b", "$HOME", "c;d"])
        self.assertEqual(r.stdout, "a b|$HOME|c;d|")
        r = sbx.run('cat; echo " $WHO $(basename "$PWD")"', stdin="piped in", env={"WHO": "me"}, cwd=DIR)
        self.assertEqual(r.stdout, "piped in me " + os.path.basename(DIR) + "\n")
        self.assertEqual(sbx.run("cat", stdin=b"bytes").stdout, "bytes")
        self.assertEqual(sbx.run("printf 'h\\xc3\\xa9llo'").stdout, "héllo")

    def test_timeout_and_check(self):
        sbx = self.sandbox()
        began = time.time()
        r = sbx.run("echo before; sleep 30", timeout=0.4)
        self.assertLess(time.time() - began, 10)
        self.assertTrue(r.timed_out)
        self.assertFalse(r.ok)
        self.assertEqual(r.stdout, "before\n")
        with self.assertRaises(CommandError) as raised:
            sbx.run("echo the reason >&2; exit 2", check=True)
        self.assertIn("exited with code 2", str(raised.exception))
        self.assertIn("the reason", str(raised.exception))
        self.assertEqual(raised.exception.result.exit_code, 2)
        with self.assertRaises(CommandError) as raised:
            sbx.run("sleep 30", timeout=0.3, check=True)
        self.assertIn("timed out", str(raised.exception))
        with self.assertRaises(BoxforkError) as raised:
            sbx.run("true", cwd=path("no-such-directory"))
        self.assertIn("could not be started", str(raised.exception))

    def test_streaming(self):
        sbx = self.sandbox()
        seen = []
        began = time.time()
        r = sbx.run("echo one; echo two >&2; sleep 1; echo thr€e; exit 5",
                    on_stdout=lambda text: seen.append(("out", text, time.time() - began)),
                    on_stderr=lambda text: seen.append(("err", text, time.time() - began)))
        self.assertEqual((r.stdout, r.stderr, r.exit_code), ("one\nthr€e\n", "two\n", 5))
        self.assertEqual("".join(t for kind, t, _ in seen if kind == "out"), "one\nthr€e\n")
        self.assertEqual("".join(t for kind, t, _ in seen if kind == "err"), "two\n")
        # Output arrives while the command runs, not all at the end.
        self.assertLess(seen[0][2], 0.7)
        self.assertGreater(seen[-1][2], 0.9)
        # Only one of the two callbacks is enough to stream.
        got = []
        self.assertEqual(sbx.run("echo x; echo y >&2", on_stderr=got.append).stdout, "x\n")
        self.assertEqual(got, ["y\n"])
        self.assertTrue(sbx.run("sleep 30", timeout=0.3, on_stdout=got.append).timed_out)
        with self.assertRaises(CommandError):
            sbx.run("exit 1", on_stdout=got.append, check=True)

    def test_a_character_split_across_two_pieces_of_output(self):
        sbx = self.sandbox()
        got = []
        # The two bytes of "é" are written half a second apart.
        r = sbx.run("printf 'caf\\303'; sleep 0.5; printf '\\251!'", on_stdout=got.append)
        self.assertEqual(r.stdout, "café!")
        self.assertEqual("".join(got), "café!")
        self.assertNotIn("�", "".join(got))


class TestFiles(Base):
    def test_files(self):
        sbx = self.sandbox()
        f = path("files", "deep", "note.txt")
        self.assertEqual(sbx.files.write(f, "héllo\n"), 7)
        self.assertEqual(sbx.files.read(f), "héllo\n")
        self.assertEqual(sbx.files.read_bytes(f), "héllo\n".encode())
        blob = bytes(range(256)) * 4000  # 1 MB that is not text
        sbx.files.write(path("files", "blob"), blob)
        self.assertEqual(sbx.files.read_bytes(path("files", "blob")), blob)
        sbx.files.write(path("files", "empty"), "")
        self.assertEqual(sbx.files.read(path("files", "empty")), "")

        sbx.files.write(path("files", "tool"), "#!/bin/sh\necho ran\n", executable=True)
        self.assertEqual(sbx.run(path("files", "tool")).stdout, "ran\n")
        sbx.files.write(path("files", "private"), "x", mode=0o600)
        self.assertEqual(sbx.files.stat(path("files", "private")).mode, "0600")

        entries = {e.name: e for e in sbx.files.list(path("files"))}
        self.assertEqual(sorted(entries), ["blob", "deep", "empty", "private", "tool"])
        self.assertEqual((entries["deep"].type, entries["blob"].type, entries["blob"].size), ("dir", "file", len(blob)))
        self.assertEqual(entries["tool"].mode, "0755")
        self.assertAlmostEqual(entries["blob"].modified_at.timestamp(), time.time(), delta=30)

        self.assertTrue(sbx.files.exists(f))
        self.assertFalse(sbx.files.exists(path("files", "nope")))
        sbx.files.make_dir(path("files", "made", "inside"))
        self.assertEqual(sbx.files.stat(path("files", "made", "inside")).type, "dir")
        sbx.files.rename(f, path("files", "moved.txt"))
        self.assertFalse(sbx.files.exists(f))
        self.assertEqual(sbx.files.read(path("files", "moved.txt")), "héllo\n")
        sbx.files.remove(path("files", "deep"))
        self.assertFalse(sbx.files.exists(path("files", "deep")))
        with self.assertRaises(NotFound):
            sbx.files.read(path("files", "nope"))
        # Only "no such file" means a file does not exist. Anything else
        # that was not found is an error, not an answer.
        real_stat = sbx.files.stat
        for code in ("sandbox_not_found", "volume_not_found", "snapshot_not_found", ""):
            def gone(_path, code=code):
                raise NotFound(404, code, "something else is missing")
            sbx.files.stat = gone
            with self.assertRaises(NotFound, msg=code):
                sbx.files.exists(f)
        sbx.files.stat = real_stat
        with self.assertRaises(APIError):
            sbx.files.read("relative/path")

    def test_upload_and_download(self):
        sbx = self.sandbox()
        local = path("local-script.sh")
        with open(local, "w") as f:
            f.write("#!/bin/sh\necho uploaded\n" + "# padding\n" * 200000)  # 2 MB
        os.chmod(local, 0o750)
        size = os.path.getsize(local)
        self.assertEqual(sbx.files.upload(local, path("up", "script.sh")), size)
        self.assertEqual(sbx.files.stat(path("up", "script.sh")).mode, "0750")
        self.assertEqual(sbx.run(path("up", "script.sh")).stdout, "uploaded\n")
        back = path("back.sh")
        self.assertEqual(sbx.files.download(path("up", "script.sh"), back), size)
        with open(local, "rb") as a, open(back, "rb") as b:
            self.assertEqual(a.read(), b.read())
        # A download that fails leaves nothing behind.
        target = path("downloads")
        os.mkdir(target)
        with self.assertRaises(NotFound):
            sbx.files.download(path("up", "nope"), os.path.join(target, "nope"))
        self.assertEqual(os.listdir(target), [])

    def test_a_file_that_changes_size_during_an_upload(self):
        """The size is read before the bytes are: a file that grows or shrinks in between fails the upload."""
        sbx = self.sandbox()
        local = path("changes.txt")
        with open(local, "wb") as f:
            f.write(b"A" * 100)
        real = boxfork._api.upload
        for change, word in ((-20, "more"), (+20, "fewer")):
            # As if the file had 80 or 120 bytes when the upload asked its size.
            def stale(*args, change=change):
                req, size = real(*args)
                return req, size + change
            with mock.patch.object(boxfork._api, "upload", stale), self.assertRaises(BoxforkError) as raised:
                sbx.files.upload(local, path("changed.txt"))
            self.assertEqual(type(raised.exception), BoxforkError)
            self.assertIn("changed size during the upload", str(raised.exception))
            self.assertIn(word, str(raised.exception))
            # No part of the file is kept, and the next call works.
            self.assertFalse(sbx.files.exists(path("changed.txt")))
            self.assertEqual(sbx.run("echo next").stdout, "next\n")

    def test_a_download_cut_short(self):
        """A daemon that promises 100 bytes and hangs up after 10."""
        listener = socket.create_server(("127.0.0.1", 0))
        self.addCleanup(listener.close)

        def serve():
            for _ in range(2):
                conn, _addr = listener.accept()
                with conn:
                    conn.recv(65536)
                    conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\n"
                                 b"Content-Length: 100\r\n\r\n" + b"x" * 10)
        threading.Thread(target=serve, daemon=True).start()

        real = self.sandbox()
        broken = self.Sandbox(real._info, self.c.Connection("http://127.0.0.1:%d" % listener.getsockname()[1],
                                                            "abx_some_key_0000000000000"))
        with self.assertRaises(BoxforkError) as raised:
            broken.files.read_bytes("/any")
        self.assertIn("cut short", str(raised.exception))
        target = path("cut-short")
        os.mkdir(target)
        with self.assertRaises(BoxforkError) as raised:
            broken.files.download("/any", os.path.join(target, "file"))
        self.assertIn("cut short", str(raised.exception))
        # Neither the file nor a partial copy of it is left.
        self.assertEqual(os.listdir(target), [])

    def test_error_answers_are_closed(self):
        """Every response is closed, the ones that carry an error too."""
        sbx = self.sandbox()
        with warnings.catch_warnings(record=True) as seen:
            warnings.simplefilter("always")
            for _ in range(3):
                with self.assertRaises(NotFound):
                    sbx.files.read(path("no-such-file"))
                with self.assertRaises(APIError):
                    self.Sandbox.create(gpu=99)
            gc.collect()
        leaks = [str(w.message) for w in seen if issubclass(w.category, ResourceWarning)]
        self.assertEqual(leaks, [])

    def test_exists_does_not_hide_a_missing_sandbox(self):
        sbx = self.sandbox()
        sbx.kill()
        with self.assertRaises(NotFound):
            sbx.files.exists(path("anything"))


class TestLifecycle(Base):
    def test_snapshot_and_fork(self):
        sbx = self.sandbox(metadata={"team": "a"})
        snap = sbx.snapshot(metadata={"why": "before the risky step"})
        self.assertTrue(snap.id.startswith("snap_"))
        self.assertEqual((snap.sandbox_id, snap.metadata), (sbx.id, {"why": "before the risky step"}))
        # The list carries the metadata too, which is how `run_steps` finds a
        # snapshot of its own task whose id it never heard.
        self.assertEqual([(s.id, s.metadata) for s in self.Snapshot.list()],
                         [(snap.id, {"why": "before the risky step"})])

        for start in (snap, snap.id):  # the object or its id
            child = self.Sandbox.create(snapshot=start)
            self.assertEqual(child.info.snapshot, snap.id)
        # A snapshot in use cannot be deleted.
        with self.assertRaises(APIError) as raised:
            snap.delete()
        self.assertEqual(raised.exception.code, "in_use")

        copies = sbx.fork(3, timeout=120)
        self.assertEqual(len({c.id for c in copies} | {sbx.id}), 4)
        for c in copies:
            self.assertEqual(c.info.metadata, {"team": "a"})
            self.assertLess(c.info.expires_at.timestamp(), time.time() + 121)
            self.assertEqual(c.run("echo in the copy").stdout, "in the copy\n")
        self.assertEqual(len(sbx.fork()), 1)
        with self.assertRaises(APIError):
            sbx.fork(10000)
        with self.assertRaises(NotFound):
            self.Sandbox.create(snapshot="snap_nope")

    def test_an_image_that_keeps_files_in_a_volume(self):
        # What is written there is in no snapshot, and the sandbox and the
        # snapshot both say so.
        sbx = self.sandbox(image="postgres:17")
        self.assertEqual(sbx.info.unsaved_paths, ("/var/lib/postgresql/data",))
        self.assertEqual(sbx.snapshot().excluded_paths, ("/var/lib/postgresql/data",))
        with self.assertRaises(APIError) as raised:
            self.sandbox(image="postgres:17", suspend_after=60)
        self.assertIn("cannot be suspended", str(raised.exception))
        plain = self.sandbox()
        self.assertEqual((plain.info.unsaved_paths, plain.snapshot().excluded_paths), ((), ()))
        # Where a command starts, as the engine says: the image's working
        # directory, which is / for an image that names none.
        self.assertEqual(plain.info.workdir, "/")

    def test_pools(self):
        self.assertEqual(self.Pool.list(), [])
        pool = self.Pool.create(size=3)
        self.assertTrue(pool.id.startswith("pool_"))
        self.assertEqual((pool.image, pool.snapshot, pool.size, pool.cpus, pool.memory_mb, pool.network, pool.last_error),
                         ("ubuntu:24.04", "", 3, 2, 1024, True, ""))
        self.assertLess(abs(pool.created_at.timestamp() - time.time()), 60)
        pool = pool.wait(10)
        self.assertEqual((pool.ready, pool.size), (3, 3))
        # What waits is nobody's sandbox yet.
        self.assertEqual(self.Sandbox.list(), [])

        # A create with no arguments is a create of the pool's kind: it is
        # one of the three, and the pool is filled again behind it.
        sbx = self.sandbox(metadata={"job": "7"}, timeout=600)
        self.assertEqual([s.id for s in self.Sandbox.list()], [sbx.id])
        self.assertEqual((sbx.info.image, sbx.info.metadata), ("ubuntu:24.04", {"job": "7"}))
        self.assertAlmostEqual(sbx.info.expires_at.timestamp(), time.time() + 600, delta=10)
        self.assertEqual(sbx.run("echo hi").stdout, "hi\n")
        self.assertEqual(pool.wait(10).ready, 3)
        # One of another kind is not, and leaves the pool as it is.
        self.sandbox("python:3.12")
        self.sandbox(env={"A": "1"})
        self.assertEqual(pool.refresh().ready, 3)

        # Asked for again, it is the same pool with another size.
        same = self.Pool.create("ubuntu:24.04", size=1, cpus=2, memory_mb=1024)
        self.assertEqual((same.id, same.size), (pool.id, 1))
        self.assertEqual([p.id for p in self.Pool.list()], [pool.id])
        grown = same.resize(2).wait(10)
        self.assertEqual((grown.id, grown.size, grown.ready), (pool.id, 2, 2))

        # A pool of a snapshot serves creates from that snapshot.
        sbx.files.write(path("pooled.txt"), "kept")
        snap = sbx.snapshot()
        of_snap = self.Pool.create(snapshot=snap, size=1, network=False).wait(10)
        self.assertEqual((of_snap.snapshot, of_snap.image, of_snap.network), (snap.id, "", False))
        self.assertNotEqual(of_snap.id, pool.id)
        copy = self.sandbox(snapshot=snap, network=False)
        self.assertEqual((copy.info.snapshot, copy.info.network), (snap.id, False))
        with self.assertRaises(APIError) as raised:
            snap.delete()
        self.assertEqual((raised.exception.status, raised.exception.code), (409, "in_use"))
        self.assertIn(of_snap.id, str(raised.exception))

        for bad in (dict(size=0), dict(size=1, cpus=-1), dict(image="not an image", size=1)):
            with self.assertRaises(APIError) as raised:
                self.Pool.create(**bad)
            self.assertEqual(raised.exception.code, "invalid_request", bad)
        with self.assertRaises(NotFound):
            self.Pool.create(snapshot="snap_nope", size=1)

        # A pool that cannot be filled says why, and wait() does not sit it out.
        broken = self.Pool.create("registry.invalid/none:1", size=1)
        with self.assertRaises(BoxforkError) as raised:
            broken.wait(10)
        self.assertIn("cannot be started", str(raised.exception))
        self.assertNotEqual(broken.refresh().last_error, "")

        # The host keeps so many ready in all its pools, and no more.
        with self.assertRaises(APIError) as raised:
            self.Pool.create("python:3.12", size=64)
        self.assertEqual((raised.exception.status, raised.exception.code), (429, "limit_reached"))
        with self.assertRaises(APIError) as raised:
            grown.resize(64)
        self.assertEqual(raised.exception.code, "limit_reached")
        self.assertEqual(grown.refresh().size, 2)

        # wait() gives up when told to, and says how far the pool got.
        behind = self.Pool._from({"id": grown.id, "size": 9}, grown._conn)
        started = time.monotonic()
        with mock.patch.object(clients.unwrap(self.Pool), "refresh", self.c.returns(behind)), \
                self.assertRaises(TimeoutError) as raised:
            behind.wait(0.2)
        self.assertIn("0 of 9", str(raised.exception))
        self.assertLess(time.monotonic() - started, 5)

        of_snap.delete()
        with self.assertRaises(NotFound):
            of_snap.refresh()
        # Resizing a pool that is gone does not make it again.
        with self.assertRaises(NotFound):
            of_snap.resize(1)
        self.assertNotIn(of_snap.id, [p.id for p in self.Pool.list()])
        self.assertEqual(len(self.Pool.list()), 2)
        with self.assertRaises(NotFound):
            of_snap.delete()
        # The sandboxes handed out stay.
        self.assertEqual(self.Sandbox.connect(copy.id).id, copy.id)
        self.assertEqual(self.Sandbox.connect(sbx.id).id, sbx.id)

    def test_volumes(self):
        self.assertEqual(self.Volume.list(), [])
        data = self.Volume.create("data")
        self.assertEqual((data.name, data.sandboxes, data.default_path), ("data", (), ""))
        self.assertLess(abs(data.created_at.timestamp() - time.time()), 10 * 366 * 86400)
        with self.assertRaises(APIError) as raised:
            self.Volume.create("data")
        self.assertEqual((raised.exception.status, raised.exception.code), (409, "already_exists"))
        with self.assertRaises(APIError) as raised:
            self.Volume.create("Not A Name")
        self.assertEqual(raised.exception.code, "invalid_request")

        # Mounted three ways: from the volume, as a Mount, and as written
        # on a command line.
        models = self.Volume.create("models")
        sbx = self.sandbox(volumes=[data.at("/data"), Mount("data", "/again", read_only=True), "models:/models:ro"])
        want = (Mount("data", "/again", True), Mount("data", "/data", False), Mount("models", "/models", True))
        self.assertEqual(sbx.info.volumes, want)
        self.assertEqual(self.Sandbox.connect(sbx.id).info.volumes, want)
        self.assertEqual([(v.name, v.sandboxes) for v in self.Volume.list()], [("data", (sbx.id,)), ("models", (sbx.id,))])
        # A snapshot leaves out what is on the volumes, and says so; a copy
        # mounts the same volumes.
        self.assertEqual(sbx.snapshot().excluded_paths, ("/again", "/data", "/models"))
        copy = sbx.fork()[0]
        self.assertEqual(copy.info.volumes, want)
        self.assertEqual(self.sandbox().info.volumes, ())
        # One string alone is one mount, not its letters.
        self.assertEqual(self.sandbox(volumes="data:/d").info.volumes, (Mount("data", "/d"),))

        with self.assertRaises(APIError) as raised:
            data.delete()
        self.assertEqual((raised.exception.status, raised.exception.code), (409, "in_use"))
        self.assertIn(sbx.id, str(raised.exception))
        with self.assertRaises(NotFound) as raised:
            self.sandbox(volumes=["nosuch:/x"])
        self.assertEqual(raised.exception.code, "volume_not_found")
        with self.assertRaises(APIError) as raised:
            self.sandbox(volumes=[data.at("relative")])
        self.assertEqual(raised.exception.code, "invalid_request")
        for bad in ("data", "data:", ":/data", "data:/data:readonly", "a:/b:ro:x"):
            with self.assertRaises(ValueError, msg=bad):
                self.sandbox(volumes=[bad])
        with self.assertRaises(TypeError):
            self.sandbox(volumes=[{"name": "data", "path": "/data"}])
        self.assertEqual(Mount.parse("a:/b:rw"), Mount("a", "/b", False))

        for box in self.Sandbox.list():
            self.Sandbox.connect(box.id).kill()
        data.delete()
        with self.assertRaises(NotFound):
            data.delete()
        self.assertEqual([v.name for v in self.Volume.list()], ["models"])

    def test_gpus(self):
        self.assertEqual([(g.name, g.sandbox_id, g.missing, g.suspect) for g in self.gpus()], [("NVIDIA A100", "", False, False)])
        sbx = self.sandbox(gpu=1)
        self.assertEqual([g.name for g in sbx.gpus], ["NVIDIA A100"])
        # The sandbox was asked which GPU it sees, and it is this one.
        self.assertTrue(sbx.info.gpu_verified)
        self.assertFalse(self.sandbox().info.gpu_verified)
        self.assertEqual([g.sandbox_id for g in self.gpus()], [sbx.id])
        with self.assertRaises(GPUUnavailable):
            self.sandbox(gpu=1)
        # Each copy of a GPU sandbox wants a GPU of its own...
        with self.assertRaises(GPUUnavailable):
            sbx.fork(1)
        # ...unless the copies are asked for without one.
        self.assertEqual(sbx.fork(2, gpu=0)[0].gpus, [])
        sbx.kill()
        self.assertEqual([g.sandbox_id for g in self.gpus()], [""])
        self.assertEqual(self.sandbox().gpus, [])
        self.assertEqual(self.host_info()["gpus"], 1)

    def test_placement(self):
        """A control service picks a cluster by the placement; one host takes it and ignores it."""
        sent = []
        real = self.c.Connection.call

        def note(method, path, kwargs):
            if method == "POST":
                sent.append((path, (kwargs.get("json_body") or {}).get("placement")))
        if inspect.iscoroutinefunction(real):
            async def call(conn, method, path, **kwargs):
                note(method, path, kwargs)
                return await real(conn, method, path, **kwargs)
        else:
            def call(conn, method, path, **kwargs):
                note(method, path, kwargs)
                return real(conn, method, path, **kwargs)
        with mock.patch.object(self.c.Connection, "call", call):
            sbx = self.sandbox(placement={"region": "eu-west-1", "cloud": "aws"})
            self.Volume.create("placed", placement={"region": "eu-west-1"})
            self.Pool.create(size=1, placement={"cloud": "aws"})
            self.sandbox()
        self.assertEqual(sbx.run("echo placed").stdout, "placed\n")
        self.assertEqual(sent, [("/v1/sandboxes", {"region": "eu-west-1", "cloud": "aws"}),
                                ("/v1/volumes", {"region": "eu-west-1"}),
                                ("/v1/pools", {"cloud": "aws"}),
                                ("/v1/sandboxes", None)])
        for bad in ("eu-west-1", {"region": 1}, [("region", "eu")]):
            with self.assertRaises(TypeError):
                self.sandbox(placement=bad)
        self.assertEqual(len(self.Sandbox.list()), 2)

    def test_pause_timeout_and_kill(self):
        sbx = self.sandbox(timeout=600)
        sbx.pause()
        self.assertEqual(sbx.info.state, "paused")
        self.assertIsNone(sbx.info.expires_at)
        with self.assertRaises(APIError) as raised:
            sbx.run("true")
        self.assertEqual(raised.exception.code, "sandbox_paused")
        sbx.resume()
        self.assertTrue(sbx.run("true").ok)
        sbx.set_timeout(3600)
        self.assertAlmostEqual(sbx.info.expires_at.timestamp(), time.time() + 3600, delta=10)
        sbx.set_timeout(0)
        self.assertIsNone(sbx.info.expires_at)

        self.assertTrue(sbx.kill())
        self.assertFalse(sbx.kill())  # already gone: said, not raised
        with self.assertRaises(NotFound):
            sbx.run("true")
        with self.assertRaises(NotFound):
            self.Sandbox.connect(sbx.id)

    def test_with_block_removes_the_sandbox(self):
        with self.sandbox() as sbx:
            sid = sbx.id
            self.assertTrue(sbx.run("true").ok)
        self.assertEqual(self.Sandbox.list(), [])
        with self.assertRaises(ZeroDivisionError):
            with self.sandbox() as sbx:
                1 / 0
        self.assertEqual(self.Sandbox.list(), [])
        self.assertTrue(sid)

    def test_connection_errors(self):
        with self.assertRaises(Unauthorized):
            self.Sandbox.list(api_key="abx_not_the_key_0000000000")
        with self.assertRaises(DaemonUnreachable) as raised:
            self.Sandbox.list(url="http://127.0.0.1:1")
        self.assertIn("boxfork serve", str(raised.exception))
        with self.assertRaises(BoxforkError):
            self.Sandbox.list(url="ftp://example.com")

    def test_where_the_key_comes_from(self):
        saved = {k: os.environ.pop(k) for k in ("BOXFORK_URL", "BOXFORK_API_KEY")}
        home = path("keyhome")
        os.makedirs(home, exist_ok=True)
        os.environ["BOXFORK_DATA_DIR"] = home
        try:
            from boxfork._http import DEFAULT_URL
            Connection = self.c.Connection
            with self.assertRaises(BoxforkError) as raised:
                Connection()
            self.assertIn("BOXFORK_API_KEY", str(raised.exception))
            with open(os.path.join(home, "api-key"), "w") as f:
                f.write("abx_from_the_file_00000000\n")
            conn = Connection()
            self.assertEqual((conn.url, conn.api_key), (DEFAULT_URL, "abx_from_the_file_00000000"))
            # The local daemon's key is never sent to another machine.
            with self.assertRaises(BoxforkError):
                Connection("https://sandboxes.example.com")
            os.environ["BOXFORK_API_KEY"] = "abx_from_the_environment_0"
            conn = Connection("sandboxes.example.com:7070/")
            self.assertEqual((conn.url, conn.api_key), ("http://sandboxes.example.com:7070", "abx_from_the_environment_0"))
            self.assertEqual(Connection(api_key="abx_passed_in_000000000000").api_key, "abx_passed_in_000000000000")
        finally:
            os.environ.pop("BOXFORK_DATA_DIR", None)
            os.environ.update(saved)


class TestReset(Base):
    def test_reset_keeps_the_id(self):
        sbx = self.sandbox(timeout=600, metadata={"run": "1"})
        expires = sbx.info.expires_at
        snap = sbx.snapshot()
        for to in (snap, snap.id):  # the object or its id
            sbx.reset(to, env={"EPISODE": "2"})
            info = sbx.info
            self.assertEqual((info.id, info.snapshot, info.metadata, info.state, info.expires_at),
                             (sbx.id, snap.id, {"run": "1"}, "running", expires))
            self.assertEqual(sbx.run("echo after").stdout, "after\n")
        with self.assertRaises(NotFound) as raised:
            sbx.reset("snap_nope")
        self.assertEqual(raised.exception.code, "snapshot_not_found")
        # A snapshot that a sandbox came from cannot be deleted.
        with self.assertRaises(APIError) as raised:
            snap.delete()
        self.assertEqual(raised.exception.code, "in_use")

    def test_a_command_under_way_is_told(self):
        sbx = self.sandbox()
        snap = sbx.snapshot()
        got = {}

        def run(name, **options):
            mark = path("started-" + name)
            try:
                sbx.run("touch " + mark + "; sleep 30", **options)
            except boxfork.BoxforkError as e:
                got[name] = e

        threads = [threading.Thread(target=run, args=("plain",)),
                   threading.Thread(target=run, args=("streamed",), kwargs={"on_stdout": lambda _: None})]
        for t in threads:
            t.start()
        for name in ("plain", "streamed"):
            for _ in range(500):
                if os.path.exists(path("started-" + name)):
                    break
                time.sleep(0.01)
        sbx.reset(snap)
        for t in threads:
            t.join(10)
        for name in ("plain", "streamed"):
            self.assertIsInstance(got.get(name), boxfork.SandboxReset, name)
            self.assertEqual(got[name].code, "sandbox_reset")
            self.assertIn("reset", str(got[name]))


#: A key that the stand-in daemons below do not check, but the SDK must send.
SOME_KEY = "abx_some_key_0000000000000"


def a_sandbox(sandbox_id, snapshot=""):
    return {"id": sandbox_id, "image": "python:3.12", "state": "running", "isolation": "container",
            "cpus": 1, "memory_mb": 512, "network": True, "snapshot": snapshot}


def an_error(code, message):
    return {"error": {"code": code, "message": message}}


#: The answer of a command that ended well.
NO_OUTPUT = {"stdout": "", "stderr": "", "exit_code": 0}

#: What a script of `RunStepsBase.scripted` gives for a call that the daemon
#: is to answer itself.
AS_USUAL = object()


class FakeDaemon:
    """A stand-in daemon that answers as the test says, and records each request.

    The test server cannot give two answers that a real daemon gives: the
    answers of a sandbox whose container stopped on its own, and no answer at
    all. Its engine is in memory, and no container of it stops on its own.

    ``answer(method, path, body)`` gives ``(status, body)``, or ``None`` to
    close the connection with no answer.
    """

    def __init__(self, test, answer):
        #: ``(method, path, body)`` of each request, in the sequence of arrival.
        self.heard = []
        self._answer = answer
        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), self._handler())
        self.url = "http://127.0.0.1:%d" % self._server.server_address[1]
        threading.Thread(target=self._server.serve_forever, name="fake-daemon", daemon=True).start()
        test.addCleanup(self.close)

    def close(self):
        self._server.shutdown()
        self._server.server_close()

    def asked(self, method, ending):
        """The body of each request of that method whose path has that ending."""
        return [body for was, where, body in self.heard if was == method and where.endswith(ending)]

    def _handler(self):
        daemon = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass  # the tests read self.heard, not the standard error

            def answer(self):
                raw = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                body = json.loads(raw) if raw else None
                daemon.heard.append((self.command, self.path, body))
                out = daemon._answer(self.command, self.path, body)
                if out is None:
                    self.close_connection = True
                    self.connection.close()
                    return
                status, payload = out
                body = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            do_GET = do_POST = do_DELETE = answer

        return Handler


class FromStep:
    """A pipe that a step announces itself on.

    The test holds a read end and a write end of it open for the whole test.
    So a step never waits for a reader, however many times the step runs, and
    a test that waits for the next run does not read the end of the pipe.
    """

    def __init__(self, path):
        #: The path to give to a step.
        self.path = path
        self._read = os.open(path, os.O_RDONLY | os.O_NONBLOCK)
        self._write = os.open(path, os.O_WRONLY)  # so a read waits for the next step
        os.set_blocking(self._read, True)

    def next(self, limit=30):
        """Wait until a step announces itself on the pipe.

        It raises after ``limit`` seconds without one, so a test cannot wait
        for ever for a step that does not run.
        """
        if not select.select([self._read], [], [], limit)[0]:
            raise AssertionError("no step announced itself on %s within %d s" % (self.path, limit))
        return os.read(self._read, 4096).decode()

    def close(self):
        os.close(self._read)
        os.close(self._write)


class ToStep:
    """A pipe that a step waits on, until the test releases it.

    ``release`` waits until a step has the pipe open, and that is the second
    half of the handshake: the test holds no end of this pipe open, so a step
    that has not reached its wait cannot miss the release.
    """

    def __init__(self, path):
        #: The path to give to a step.
        self.path = path

    def release(self):
        """Let the step that waits on the pipe continue. It waits until a step
        is there to take it."""
        with open(self.path, "w") as f:
            f.write("go\n")

    def release_a_waiting_step(self):
        """Release a step that waits on the pipe now, and do nothing when none
        waits. `watch` calls it at its end, so one run of a step that the test
        did not plan for does not wait for ever."""
        try:
            fd = os.open(self.path, os.O_WRONLY | os.O_NONBLOCK)
        except OSError:
            return  # no step has the pipe open
        try:
            os.write(fd, b"go\n")
        finally:
            os.close(fd)


class RunStepsBase(Base):
    """What the tests of `run_steps` share: steps that record that they ran,
    and pipes for a handshake with a step. No test waits for a time.

    No step and no test can wait for ever: `FromStep` and `ToStep` say why.
    """

    def setUp(self):
        super().setUp()
        self.run_steps = self.c.run_steps
        self.ran = path(self._testMethodName + "-ran")
        self._gates = []

    def fifo(self, name):
        p = path("%s-%s" % (self._testMethodName, name))
        os.mkfifo(p)
        return p

    def from_a_step(self, name):
        """A pipe that a step announces itself on."""
        pipe = FromStep(self.fifo(name))
        self.addCleanup(pipe.close)
        return pipe

    def to_a_step(self, name):
        """A pipe that a step waits on, until the test releases it."""
        pipe = ToStep(self.fifo(name))
        self._gates.append(pipe)
        return pipe

    def step(self, n, *then):
        """Step ``n``: it records that it ran, says so on its output, and then
        does what ``then`` gives."""
        return "; ".join(["echo %d >> %s" % (n, self.ran), "echo step %d" % n] + list(then))

    def steps_that_ran(self):
        """The number of each run of a step, in the sequence of the runs. A
        step that ran two times is there two times."""
        with open(self.ran) as f:
            return f.read().split()

    def watch(self, work):
        """Run ``work`` in a thread beside the task, and keep its error.

        At the end it releases each step that waits on a pipe, also when
        ``work`` raised. So a task whose watcher stopped goes on to its end,
        and the test fails with the error of ``work``.
        """
        trouble = []

        def watcher():
            try:
                work()
            except BaseException as e:
                trouble.append(e)  # the test raises it, so nothing is lost
            for gate in self._gates:
                gate.release_a_waiting_step()
        thread = threading.Thread(target=watcher, name="watcher", daemon=True)
        thread.start()

        def done():
            thread.join(60)
            self.assertFalse(thread.is_alive(), "the watcher did not finish")
            if trouble:
                raise trouble[0]
        self.addCleanup(done)
        return thread

    def scripted(self, step, snapshot=None, others=(), delete=None, unreachable=()):
        """A stand-in daemon for a task whose commands answer as ``step`` says.

        ``step(which, n)`` gets the id of the sandbox and the number of the
        command on this daemon, counted from 1, and gives what `FakeDaemon`
        takes: ``(status, body)``, or None for no answer. A probe is a command
        too, so it has a number of its own. ``snapshot(which, n)`` is the same
        for the call that saves the files of a sandbox, and ``delete(where,
        n)`` for a delete. Each one can give `AS_USUAL` for the answer of the
        daemon itself.

        As the daemon does, it writes a snapshot down before it answers, and
        it keeps that snapshot for an answer that never arrives.

        ``others`` are snapshots of somebody else that the daemon has.
        ``unreachable`` are clusters that did not answer a list, which a
        control service in front of several clusters names in that answer.

        The daemon answers the other calls itself: a create gives the next
        sandbox, a list gives the snapshots it has, and a delete 200. It keeps
        the ids it gave in ``made``, each snapshot it has in ``snaps``, the
        sandbox of each command in ``commands``, and the sandbox of each save
        in ``saves``.
        """
        made, snaps, commands, saves, dels, gone = [], [], [], [], [], set()

        def answer(method, where, body):
            if (method, where) == ("POST", "/v1/sandboxes"):
                made.append("sbx_%d" % (len(made) + 1))
                return 201, a_sandbox(made[-1])
            if (method, where) == ("GET", "/v1/snapshots"):
                body = {"snapshots": [s for s in list(others) + snaps if s["id"] not in gone]}
                if unreachable:
                    body["unreachable"] = list(unreachable)
                return 200, body
            if method == "POST" and where.endswith("/exec"):
                commands.append(where.split("/")[3])
                out = step(commands[-1], len(commands))
                return (200, NO_OUTPUT) if out is AS_USUAL else out
            if method == "POST" and where.endswith("/snapshot"):
                saves.append(where.split("/")[3])
                out = snapshot(saves[-1], len(saves)) if snapshot else AS_USUAL
                if out is AS_USUAL or out is None:
                    snaps.append({"id": "snap_%d" % (len(snaps) + 1), "sandbox_id": saves[-1],
                                  "metadata": (body or {}).get("metadata") or {}})
                return (201, snaps[-1]) if out is AS_USUAL else out
            if method == "DELETE":
                dels.append(where)
                out = delete(where, len(dels)) if delete else AS_USUAL
                if out is not AS_USUAL:
                    return out
                if where.startswith("/v1/snapshots/"):
                    gone.add(where.rsplit("/", 1)[1])
                return 200, {}
            return 500, an_error("internal", "the test did not expect %s %s" % (method, where))

        daemon = FakeDaemon(self, answer)
        daemon.made, daemon.snaps, daemon.commands, daemon.saves = made, snaps, commands, saves
        return daemon

    def calls(self, daemon):
        """The method and the path of each call to that daemon, in sequence."""
        return [(was, where) for was, where, _body in daemon.heard]

    def deleted(self, daemon):
        """The paths that a task asked that daemon to delete, in order."""
        return sorted(where for was, where, _body in daemon.heard if was == "DELETE")

    def live(self):
        """The sandboxes of the host now, as ``(id, the snapshot it came from)``."""
        return [(info.id, info.snapshot) for info in self.Sandbox.list()]

    def snapshots(self):
        return [snap.id for snap in self.Snapshot.list()]

    def assert_nothing_is_left(self):
        self.assertEqual((self.live(), self.snapshots()), ([], []))


class TestRunSteps(RunStepsBase):
    """`run_steps`: a long task in steps, with a snapshot after each step."""

    def test_a_task_of_three_steps_completes(self):
        out = self.run_steps([self.step(1), self.step(2), self.step(3)], timeout=600)
        self.assertEqual([r.stdout for r in out.results], ["step 1\n", "step 2\n", "step 3\n"])
        self.assertEqual(out.restarts, 0)
        self.assertEqual(self.steps_that_ran(), ["1", "2", "3"])
        self.assert_nothing_is_left()

    def test_the_helper_keeps_one_snapshot_while_it_runs(self):
        """A snapshot goes as soon as nothing needs it: while the last step
        runs, only the snapshot of the step before it is on the host."""
        started, block = self.from_a_step("started"), self.to_a_step("block")
        seen = {}

        def watcher():
            started.next()  # the fourth step runs now
            seen["snapshots"], seen["live"] = self.snapshots(), self.live()
            block.release()

        self.watch(watcher)
        out = self.run_steps([self.step(1), self.step(2), self.step(3),
                              self.step(4, "echo go > " + started.path,
                                        "cat " + block.path + " > /dev/null")], timeout=600)
        self.assertEqual(out.restarts, 0)
        self.assertEqual(len(out.results), 4)
        self.assertEqual(len(seen["snapshots"]), 1)
        self.assertEqual([snap for _id, snap in seen["live"]], [""])  # it came from the image
        self.assert_nothing_is_left()

    def test_a_sandbox_killed_in_the_middle_of_a_step(self):
        """The task completes in a new sandbox, which starts from the snapshot
        of the step before. The killed step runs a second time."""
        started, block = self.from_a_step("started"), self.to_a_step("block")
        seen = {}

        def watcher():
            started.next()  # step 2 runs in the first sandbox
            seen["before"] = (self.snapshots(), self.live())
            for info in self.Sandbox.list():
                self.Sandbox.connect(info.id).kill()
            started.next()  # step 2 runs again, in a new sandbox
            seen["after"] = (self.snapshots(), self.live())
            block.release()

        self.watch(watcher)
        out = self.run_steps([self.step(1),
                              self.step(2, "echo go > " + started.path,
                                        "cat " + block.path + " > /dev/null"),
                              self.step(3)], timeout=600)
        self.assertEqual(out.restarts, 1)
        self.assertEqual([r.stdout for r in out.results], ["step 1\n", "step 2\n", "step 3\n"])
        # Step 2 ran two times, one time in each sandbox. The file keeps both
        # runs because the sandboxes of the test server share the files of
        # this machine: a snapshot of this engine puts no file back. The proof
        # on gVisor shows the file as the snapshot of step 1 had it.
        self.assertEqual(self.steps_that_ran(), ["1", "2", "2", "3"])
        snapshots_before, live_before = seen["before"]
        snapshots_after, live_after = seen["after"]
        self.assertEqual(len(snapshots_before), 1)  # the snapshot of step 1
        self.assertEqual([snap for _id, snap in live_before], [""])  # from the image
        # The new sandbox has the files of the step that completed.
        self.assertEqual([snap for _id, snap in live_after], snapshots_before)
        self.assertNotEqual(live_after[0][0], live_before[0][0])  # it is another sandbox
        self.assertEqual(snapshots_after, snapshots_before)  # and no second snapshot yet
        self.assert_nothing_is_left()

    def test_a_sandbox_killed_in_the_first_step_starts_from_the_image(self):
        """Before the first snapshot there is nothing to continue from. So the
        new sandbox starts from the image, and step 1 runs again."""
        started, block = self.from_a_step("started"), self.to_a_step("block")
        seen = {}

        def watcher():
            started.next()  # step 1 runs in the first sandbox
            seen["before"] = (self.snapshots(), self.live())
            for info in self.Sandbox.list():
                self.Sandbox.connect(info.id).kill()
            started.next()  # step 1 runs again, in a new sandbox
            seen["after"] = (self.snapshots(), self.live())
            block.release()

        self.watch(watcher)
        out = self.run_steps([self.step(1, "echo go > " + started.path,
                                        "cat " + block.path + " > /dev/null"),
                              self.step(2)], timeout=600)
        self.assertEqual(out.restarts, 1)
        self.assertEqual([r.stdout for r in out.results], ["step 1\n", "step 2\n"])
        self.assertEqual(self.steps_that_ran(), ["1", "1", "2"])
        self.assertEqual(seen["before"][0], [])  # no snapshot of step 1 yet
        self.assertEqual(seen["after"][0], [])
        self.assertEqual([snap for _id, snap in seen["after"][1]], [""])  # from the image
        self.assertNotEqual(seen["after"][1][0][0], seen["before"][1][0][0])  # another sandbox
        self.assert_nothing_is_left()

    def test_a_step_that_fails_for_itself_does_not_run_again(self):
        """A command that ends with an exit code that is not 0 raises, with
        the step and its result. The steps after it do not run."""
        with self.assertRaises(boxfork.StepFailed) as raised:
            self.run_steps([self.step(1), self.step(2, "exit 3"), self.step(3)], timeout=600)
        failed = raised.exception
        self.assertEqual((failed.step, failed.result.exit_code), (2, 3))
        self.assertIn("step 2", str(failed))
        self.assertEqual(failed.command, self.step(2, "exit 3"))
        self.assertIsInstance(failed, CommandError)
        # The helper deletes its snapshots, so these results are what is left
        # of the steps that completed.
        self.assertEqual([r.stdout for r in failed.completed], ["step 1\n"])
        self.assertEqual(self.steps_that_ran(), ["1", "2"])
        self.assert_nothing_is_left()

    def test_it_stops_after_max_restarts(self):
        """Each run of the step loses its sandbox. The error names the step and
        the answer of the daemon for the last end.

        The step runs one time in the first sandbox and one time in each new
        one, and no more. A helper that starts one sandbox too many announces
        a fourth run, which nothing kills, so the task completes and this test
        fails because `TooManyRestarts` does not come.
        """
        started = self.from_a_step("started")

        def watcher():
            for _ in range(3):  # the first sandbox and the two new ones
                started.next()
                for info in self.Sandbox.list():
                    self.Sandbox.connect(info.id).kill()

        self.watch(watcher)
        steps = [self.step(1), self.step(2, "echo go > " + started.path, "sleep 30"), self.step(3)]
        with self.assertRaises(boxfork.TooManyRestarts) as raised:
            self.run_steps(steps, max_restarts=2, timeout=600)
        stopped = raised.exception
        self.assertEqual((stopped.step, stopped.restarts), (2, 2))
        self.assertEqual(stopped.command, steps[1])
        self.assertIn("step 2", str(stopped))
        self.assertIsInstance(stopped.reason, NotFound)
        self.assertIn(stopped.reason.message, str(stopped))
        self.assertEqual([r.stdout for r in stopped.completed], ["step 1\n"])
        self.assertEqual(self.steps_that_ran(), ["1", "2", "2", "2"])
        self.assert_nothing_is_left()

    def test_a_container_that_stopped_on_its_own_is_an_end(self):
        """The answers of gVisor for a container that stopped on its own: 500
        `internal` for the command that ran, and 500 `internal` for each later
        call on that sandbox. The helper starts a new sandbox from the last
        snapshot."""
        made, stopped, execs = [], set(), []

        def answer(method, where, _body):
            if (method, where) == ("POST", "/v1/sandboxes"):
                made.append("sbx_%d" % (len(made) + 1))
                return 201, a_sandbox(made[-1])
            if (method, where) == ("GET", "/v1/snapshots"):
                return 200, {"snapshots": []}  # the helper deleted its own before it asks
            if method == "POST" and where.endswith("/exec"):
                which = where.split("/")[3]
                if which in stopped:
                    return 500, an_error("internal", "container engine: container of %s is not running" % which)
                execs.append(which)
                if len(execs) == 2:  # the second step, in the first sandbox
                    stopped.add(which)
                    return 500, an_error("internal", "the command's connection to the sandbox was lost")
                return 200, NO_OUTPUT
            if method == "POST" and where.endswith("/snapshot"):
                return 201, {"id": "snap_1", "sandbox_id": made[-1]}
            if method == "DELETE":
                return 200, {}
            return 500, an_error("internal", "the test did not expect %s %s" % (method, where))

        daemon = FakeDaemon(self, answer)
        out = self.run_steps(["echo one", "echo two"], image="python:3.12", timeout=1234,
                             metadata={"task": "t"}, url=daemon.url, api_key=SOME_KEY)
        self.assertEqual((out.restarts, len(out.results)), (1, 2))
        self.assertEqual(made, ["sbx_1", "sbx_2"])
        # Each sandbox gets the options of the caller. The new one starts from
        # the snapshot of the step that completed, in place of the image.
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"image": "python:3.12", "timeout_seconds": 1234, "metadata": {"task": "t"}},
                          {"snapshot": "snap_1", "timeout_seconds": 1234, "metadata": {"task": "t"}}])
        # Nothing of the helper is left: the sandboxes and the snapshot go.
        self.assertEqual(sorted(where for was, where, _b in daemon.heard if was == "DELETE"),
                         ["/v1/sandboxes/sbx_1", "/v1/sandboxes/sbx_2", "/v1/snapshots/snap_1"])

    def test_a_daemon_that_cannot_be_reached_is_not_an_end(self):
        """No answer from the daemon says nothing about the sandbox. The helper
        raises and starts no new sandbox."""
        def answer(method, where, _body):
            if (method, where) == ("POST", "/v1/sandboxes"):
                return 201, a_sandbox("sbx_1")
            if (method, where) == ("GET", "/v1/snapshots"):
                return 200, {"snapshots": []}  # the task made none
            if where.endswith("/exec"):
                return None  # no answer at all
            return 200, {}

        daemon = FakeDaemon(self, answer)
        with self.assertRaises(DaemonUnreachable):
            self.run_steps(["echo one", "echo two"], url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(len(daemon.asked("POST", "/exec")), 1)  # one step, and no second try
        self.assertEqual(len(daemon.asked("POST", "/v1/sandboxes")), 1)

    def test_a_step_that_errors_while_its_sandbox_runs_is_not_run_again(self):
        """The command of the step gets an error that could be an end, and the
        sandbox answers the probe. So the error is about the command: it
        reaches the caller, and the helper starts no new sandbox."""
        def step(_which, n):
            if n == 1:  # the command of step 1
                return 500, an_error("internal", "the command could not start")
            return 200, NO_OUTPUT  # the probe: the sandbox is there

        daemon = self.scripted(step)
        with self.assertRaises(APIError) as raised:
            self.run_steps(["echo one", "echo two"], url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(raised.exception.code, "internal")
        self.assertEqual(daemon.commands, ["sbx_1", "sbx_1"])  # the step and the probe
        self.assertEqual(daemon.made, ["sbx_1"])  # and no new sandbox
        self.assertEqual(self.deleted(daemon), ["/v1/sandboxes/sbx_1"])

    def test_a_daemon_that_cannot_be_reached_in_the_probe_is_not_an_end(self):
        """The probe gets no answer. No answer says nothing about the sandbox,
        so the error of the step reaches the caller as it is."""
        def step(_which, n):
            if n == 1:
                return 500, an_error("internal", "the command's connection to the sandbox was lost")
            return None  # the probe gets no answer at all

        daemon = self.scripted(step)
        with self.assertRaises(APIError) as raised:
            self.run_steps(["echo one"], url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(raised.exception.code, "internal")  # and not DaemonUnreachable
        self.assertEqual(daemon.made, ["sbx_1"])

    def test_an_end_while_the_files_of_the_first_step_are_saved(self):
        """The sandbox ends while the helper saves the files of a step. Those
        files are gone, so the step is not done. The helper starts a new
        sandbox and runs that step again, and the new start counts.

        Before the first snapshot there is nothing to continue from, so the
        new sandbox starts from the image again.
        """
        def snapshot(which, n):
            if n == 1:
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return AS_USUAL

        daemon = self.scripted(lambda _w, _n: AS_USUAL, snapshot=snapshot)
        out = self.run_steps(["echo one", "echo two"], image="python:3.12",
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual((out.restarts, len(out.results)), (1, 2))
        self.assertEqual(daemon.commands, ["sbx_1", "sbx_2", "sbx_2"])  # step 1 two times
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"image": "python:3.12"}, {"image": "python:3.12"}])
        self.assertEqual(self.deleted(daemon),
                         ["/v1/sandboxes/sbx_1", "/v1/sandboxes/sbx_2", "/v1/snapshots/snap_1"])

    def test_an_end_while_the_files_of_a_later_step_are_saved(self):
        """Step 2 ran and its files were not saved. The new sandbox comes from
        the snapshot of step 1, which is the last one that the daemon has, and
        step 2 runs again."""
        def snapshot(which, n):
            if n == 2:  # the files of step 2
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return AS_USUAL

        daemon = self.scripted(lambda _w, _n: AS_USUAL, snapshot=snapshot)
        out = self.run_steps(["echo one", "echo two", "echo three"], image="python:3.12",
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual((out.restarts, len(out.results)), (1, 3))
        self.assertEqual(daemon.commands, ["sbx_1", "sbx_1", "sbx_2", "sbx_2"])
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"image": "python:3.12"}, {"snapshot": "snap_1"}])

    def test_a_cleanup_that_fails_after_a_task_that_completed_keeps_the_results(self):
        """Every step ran, and each delete of the cleanup fails. The caller
        gets a LeftBehind that holds what the task did and the ids of what
        stays, so neither the work of the task nor the leak is lost."""
        daemon = self.scripted(lambda _w, _n: AS_USUAL,
                               delete=lambda _where, _n: (500, an_error("internal", "the engine said no")))
        with self.assertRaises(boxfork.LeftBehind) as raised:
            self.run_steps(["echo one", "echo two"], image="python:3.12",
                           url=daemon.url, api_key=SOME_KEY)
        left = raised.exception
        self.assertEqual((left.result.restarts, len(left.result.results)), (0, 2))
        self.assertEqual((left.sandboxes, left.snapshots), (("sbx_1",), ("snap_1",)))
        self.assertEqual(left.mark, daemon.asked("POST", "/snapshot")[0]["metadata"])
        self.assertEqual(left.reason.code, "internal")
        self.assertIn("sbx_1", str(left))
        self.assertIn("snap_1", str(left))

    def test_a_cleanup_that_cannot_read_the_snapshots_says_so(self):
        """The cleanup removes what it has, and then it cannot read the list of
        the snapshots. A snapshot of a save whose answer was lost can stay, and
        the helper cannot name it. So the error is not silent: the caller gets
        a LeftBehind with the mark that finds such a snapshot."""
        def answer(method, where, _body):
            if (method, where) == ("POST", "/v1/sandboxes"):
                return 201, a_sandbox("sbx_1")
            if (method, where) == ("GET", "/v1/snapshots"):
                return 503, an_error("unavailable", "the host is not available")
            if where.endswith("/snapshot"):
                return 201, {"id": "snap_1", "sandbox_id": "sbx_1"}
            if where.endswith("/exec"):
                return 200, NO_OUTPUT
            return 200, {}

        daemon = FakeDaemon(self, answer)
        with self.assertRaises(boxfork.LeftBehind) as raised:
            self.run_steps(["echo one", "echo two"], url=daemon.url, api_key=SOME_KEY)
        left = raised.exception
        self.assertEqual((left.sandboxes, left.snapshots), ((), ()))  # both went
        self.assertEqual(left.reason.status, 503)
        self.assertEqual(list(left.mark), ["boxfork.run_steps"])
        self.assertEqual(len(left.result.results), 2)
        self.assertIn("cannot say what stays", str(left))

    def test_two_tasks_do_not_share_a_mark(self):
        """Each task has a mark of its own, so the cleanup of one task deletes
        no snapshot of another. With one mark for every task, the cleanup of a
        task that ends deletes the newest snapshot of a task that still runs,
        and that task cannot continue after its next end."""
        daemon = self.scripted(lambda _w, _n: AS_USUAL)
        for _ in range(2):
            self.run_steps(["echo one", "echo two"], image="python:3.12",
                           url=daemon.url, api_key=SOME_KEY)
        marks = [body["metadata"]["boxfork.run_steps"] for body in daemon.asked("POST", "/snapshot")]
        self.assertEqual(len(marks), 2)  # one save in each task
        self.assertNotEqual(marks[0], marks[1])

    def test_a_list_that_left_a_cluster_out_is_not_a_complete_list(self):
        """A control service asks each cluster for its snapshots and names in
        `unreachable` each cluster that did not answer. A snapshot of the task
        can be on such a cluster, so the cleanup must not read that list as a
        complete one. The caller gets a LeftBehind with the mark, which is how
        it finds that snapshot when the cluster is back."""
        daemon = self.scripted(lambda _w, _n: AS_USUAL, unreachable=["eu-west-1"])
        with self.assertRaises(boxfork.LeftBehind) as raised:
            self.run_steps(["echo one", "echo two"], image="python:3.12",
                           url=daemon.url, api_key=SOME_KEY)
        left = raised.exception
        # It removed everything that it could see, and the task completed.
        self.assertEqual((left.sandboxes, left.snapshots), ((), ()))
        self.assertEqual(self.deleted(daemon), ["/v1/sandboxes/sbx_1", "/v1/snapshots/snap_1"])
        self.assertEqual(len(left.result.results), 2)
        self.assertEqual(list(left.mark), ["boxfork.run_steps"])
        self.assertIn("eu-west-1", str(left))

    def test_a_cleanup_that_fails_after_a_failure_says_what_stays(self):
        """The daemon goes away in the middle of a step, and each delete of
        the cleanup gets no answer either. The error of the task reaches the
        caller, and a LeftBehind rides with it as its context and names what
        stays. The guide says that a restart of the daemon does nothing to a
        sandbox, so this is the case that will happen."""
        daemon = self.scripted(lambda _w, n: AS_USUAL if n == 1 else None,
                               delete=lambda _where, _n: None)
        with self.assertRaises(DaemonUnreachable) as raised:
            self.run_steps(["echo one", "echo two"], image="python:3.12",
                           url=daemon.url, api_key=SOME_KEY)
        left = raised.exception.__context__
        self.assertIsInstance(left, boxfork.LeftBehind)
        self.assertEqual((left.sandboxes, left.snapshots), (("sbx_1",), ("snap_1",)))
        self.assertIsNone(left.result)  # the task did not complete
        self.assertIn("snap_1", str(left))
        # The daemon raises DaemonUnreachable with no context of its own, so
        # the traceback must be told to show this one.
        self.assertFalse(raised.exception.__suppress_context__)

    def test_a_snapshot_that_the_helper_never_heard_of_goes_with_its_mark(self):
        """The daemon writes a snapshot down before it saves the files, and it
        finishes the save although its caller hung up. So an answer that is
        lost leaves a snapshot whose id the helper never learns.

        Each snapshot of a task carries a mark with the id of that task. The
        cleanup deletes each snapshot that carries the mark of this task, by
        id or not, and it leaves the snapshot of another task.
        """
        other = {"id": "snap_of_another_task", "sandbox_id": "sbx_elsewhere",
                 "metadata": {"boxfork.run_steps": "another task"}}
        daemon = self.scripted(lambda _w, _n: AS_USUAL, others=[other],
                               snapshot=lambda _which, n: None if n == 1 else AS_USUAL)
        with self.assertRaises(DaemonUnreachable):
            self.run_steps(["echo one", "echo two"], image="python:3.12",
                           url=daemon.url, api_key=SOME_KEY)
        mark = daemon.asked("POST", "/snapshot")[0]["metadata"]
        self.assertEqual(list(mark), ["boxfork.run_steps"])
        self.assertEqual(daemon.snaps[0]["metadata"], mark)  # the daemon kept it
        self.assertEqual(self.deleted(daemon), ["/v1/sandboxes/sbx_1", "/v1/snapshots/snap_1"])

    def test_a_task_that_may_start_no_new_sandbox_says_so(self):
        """With `max_restarts=0` the first end stops the task. The message
        says that, and not that the sandbox 'ended again after 0 new ones'."""
        daemon = self.scripted(lambda which, _n: (404, an_error("sandbox_not_found", "no sandbox " + which)))
        with self.assertRaises(boxfork.TooManyRestarts) as raised:
            self.run_steps(["echo one"], max_restarts=0, url=daemon.url, api_key=SOME_KEY)
        stopped = raised.exception
        self.assertEqual((stopped.step, stopped.restarts, stopped.completed), (1, 0, ()))
        self.assertIn("max_restarts is 0", str(stopped))
        self.assertNotIn("after 0 new ones", str(stopped))
        self.assertEqual(daemon.made, ["sbx_1"])

    def test_an_option_that_can_be_read_one_time_reaches_each_sandbox(self):
        """`volumes` takes any iterable, and a generator can be read one time.
        So the helper reads the options one time at the start, and each new
        sandbox gets the volumes of the caller too."""
        def step(which, n):
            if n == 1:  # the first step loses its sandbox
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return AS_USUAL

        daemon = self.scripted(step)
        out = self.run_steps(["echo one"], image="python:3.12",
                             volumes=(Mount(name="data", path="/data") for _ in range(1)),
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(out.restarts, 1)
        mounted = [{"name": "data", "path": "/data", "read_only": False}]
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"image": "python:3.12", "volumes": mounted},
                          {"image": "python:3.12", "volumes": mounted}])

    def test_an_error_that_is_not_about_the_sandbox_reaches_the_caller(self):
        """A command error that does not mean the sandbox ended reaches the
        caller; the helper starts no replacement sandbox. A new one would get
        the same answer.

        401 is about the key. A control service answers 502 or 503
        `cluster_unavailable` when it cannot reach the cluster of the sandbox,
        and asks for the call again when the cluster is back. That says as
        little about the sandbox as no answer at all. `gpu_check_failed` is a
        known exception: it leaves the sandbox as it was, so no probe is needed.
        """
        for status, code, kind in ((401, "unauthorized", Unauthorized),
                                   (503, "cluster_unavailable", APIError),
                                   (502, "cluster_unavailable", APIError),
                                   (502, "gpu_check_failed", GPUCheckFailed)):
            with self.subTest(status=status, code=code):
                def step(_which, n, status=status, code=code):
                    if n == 1:
                        return AS_USUAL
                    return status, an_error(code, "the answer of this test")

                daemon = self.scripted(step)
                with self.assertRaises(kind) as raised:
                    self.run_steps(["echo one", "echo two"], url=daemon.url, api_key=SOME_KEY)
                self.assertEqual((raised.exception.status, raised.exception.code), (status, code))
                self.assertEqual(daemon.made, ["sbx_1"])
                self.assertEqual(self.deleted(daemon),
                                 ["/v1/sandboxes/sbx_1", "/v1/snapshots/snap_1"])

    def test_a_sandbox_that_somebody_paused_is_not_an_end(self):
        """A paused sandbox answers 409 `sandbox_paused` for the command of the
        step and for the probe. The sandbox is there and it holds the files of
        the task, so that answer is not an end. The helper starts no new
        sandbox and the error reaches the caller."""
        def step(_which, n):
            if n == 1:
                return 200, NO_OUTPUT
            return 409, an_error("sandbox_paused", "the sandbox is paused; resume it first")

        daemon = self.scripted(step)
        with self.assertRaises(APIError) as raised:
            self.run_steps(["echo one", "echo two"], url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(raised.exception.code, "sandbox_paused")
        self.assertEqual(daemon.made, ["sbx_1"])

    def test_the_snapshot_of_the_caller_is_not_deleted(self):
        """A task that starts from a snapshot of the caller continues from it
        while it has no snapshot of its own, and never deletes it."""
        def step(which, n):
            if n == 1:  # the first step loses its sandbox
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return 200, NO_OUTPUT

        daemon = self.scripted(step)
        out = self.run_steps(["echo one", "echo two"], snapshot="snap_caller",
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(out.restarts, 1)
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"snapshot": "snap_caller"}, {"snapshot": "snap_caller"}])
        self.assertEqual(self.deleted(daemon),
                         ["/v1/sandboxes/sbx_1", "/v1/sandboxes/sbx_2", "/v1/snapshots/snap_1"])

    def test_a_second_end_starts_from_the_newest_snapshot(self):
        """Two ends, with a step that completed between them. The second new
        sandbox comes from the snapshot of that step."""
        def step(which, n):
            if n in (2, 4):  # step 2 in the first sandbox, step 3 in the second
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return 200, NO_OUTPUT

        daemon = self.scripted(step)
        out = self.run_steps(["echo one", "echo two", "echo three"], image="python:3.12",
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual((out.restarts, len(out.results)), (2, 3))
        self.assertEqual(daemon.asked("POST", "/v1/sandboxes"),
                         [{"image": "python:3.12"}, {"snapshot": "snap_1"}, {"snapshot": "snap_2"}])
        self.assertEqual(self.deleted(daemon),
                         ["/v1/sandboxes/sbx_1", "/v1/sandboxes/sbx_2", "/v1/sandboxes/sbx_3",
                          "/v1/snapshots/snap_1", "/v1/snapshots/snap_2"])

    def test_the_sandbox_that_ended_goes_before_the_next_one_starts(self):
        """The daemon refuses to delete a snapshot while a sandbox that came
        from it exists. So the helper kills the sandbox that ended first, and
        the new sandbox starts after that."""
        def step(which, n):
            if n == 2:  # step 2 loses its sandbox
                return 404, an_error("sandbox_not_found", "no sandbox " + which)
            return 200, NO_OUTPUT

        daemon = self.scripted(step)
        out = self.run_steps(["echo one", "echo two"], image="python:3.12",
                             url=daemon.url, api_key=SOME_KEY)
        self.assertEqual(out.restarts, 1)
        self.assertEqual(self.calls(daemon), [
            ("POST", "/v1/sandboxes"),
            ("POST", "/v1/sandboxes/sbx_1/exec"),      # step 1
            ("POST", "/v1/sandboxes/sbx_1/snapshot"),
            ("POST", "/v1/sandboxes/sbx_1/exec"),      # step 2, and the sandbox is gone
            ("DELETE", "/v1/sandboxes/sbx_1"),         # the sandbox that ended goes first
            ("POST", "/v1/sandboxes"),                 # and then the new one starts
            ("POST", "/v1/sandboxes/sbx_2/exec"),      # step 2 again
            ("DELETE", "/v1/sandboxes/sbx_2"),
            ("DELETE", "/v1/snapshots/snap_1"),
            ("GET", "/v1/snapshots"),                  # and a look for one whose answer was lost
        ])

    def test_the_steps_must_be_a_list_of_commands(self):
        for steps, why in [("echo one", "one string"), ([], "no step")]:
            with self.assertRaises(ValueError, msg=why):
                self.run_steps(steps)
        with self.assertRaises(ValueError):
            self.run_steps(["echo one"], max_restarts=-1)
        self.assert_nothing_is_left()


class TestRunStepsInterrupted(RunStepsBase):
    """An interrupt of the program that waits for a step. The async client has
    the same test with a cancel, in test_async.py."""

    def setUp(self):
        super().setUp()
        # The test sends a real SIGINT, so it needs the handler of Python,
        # which raises KeyboardInterrupt. `unittest -c` puts a handler of its
        # own there, and that one only asks the run to stop after the test.
        old = signal.signal(signal.SIGINT, signal.default_int_handler)
        self.addCleanup(signal.signal, signal.SIGINT, old)

    def test_an_interrupt_leaves_no_sandbox_and_no_snapshot(self):
        started = self.from_a_step("started")

        def watcher():
            started.next()  # step 2 runs now
            os.kill(os.getpid(), signal.SIGINT)  # what Ctrl-C does

        self.watch(watcher)
        with self.assertRaises(KeyboardInterrupt):
            self.run_steps([self.step(1), self.step(2, "echo go > " + started.path, "sleep 30"), self.step(3)],
                           timeout=600)
        self.assertEqual(self.steps_that_ran(), ["1", "2"])
        self.assert_nothing_is_left()


class TestToolkit(Base):
    def kit(self, **options):
        kit = Toolkit(**options)
        self.addCleanup(kit.close)
        return kit

    def test_definitions_in_each_shape(self):
        kit = self.kit()
        raw = kit.tools("raw")
        names = [t["name"] for t in raw]
        self.assertEqual(names, ["sandbox_create", "sandbox_exec", "sandbox_read_file", "sandbox_write_file",
                                 "sandbox_snapshot", "sandbox_fork", "sandbox_reset", "sandbox_list", "sandbox_kill",
                                 "gpu_list"])
        schema = raw[1]["input_schema"]
        self.assertEqual((schema["type"], schema["required"]), ("object", ["command"]))

        openai = kit.tools()
        self.assertEqual(openai, kit.tools("openai"))
        self.assertEqual([t["function"]["name"] for t in openai], names)
        self.assertEqual(set(openai[1]), {"type", "function"})
        self.assertEqual(set(openai[1]["function"]), {"name", "description", "parameters"})
        self.assertEqual((openai[1]["type"], openai[1]["function"]["parameters"]), ("function", schema))

        responses = kit.tools("openai-responses")
        self.assertEqual(set(responses[1]), {"type", "name", "description", "parameters"})
        self.assertEqual(responses[1]["parameters"], schema)

        anthropic = kit.tools("anthropic")
        self.assertEqual(set(anthropic[1]), {"name", "description", "input_schema"})
        self.assertEqual(anthropic[1]["input_schema"], schema)

        gemini = kit.tools("gemini")
        self.assertEqual(set(gemini[1]), {"name", "description", "parameters"})
        self.assertNotIn("additionalProperties", json.dumps(gemini))
        self.assertEqual(gemini[1]["parameters"]["properties"], schema["properties"])
        # The daemon's own copy is not changed by handing out a variant.
        self.assertIn("additionalProperties", kit.tools("raw")[1]["input_schema"])

        for shape in ("openai", "openai-responses", "anthropic", "gemini", "raw"):
            json.dumps(kit.tools(shape))  # every shape is plain JSON
        with self.assertRaises(BoxforkError):
            kit.tools("cobol")
        # Asking for definitions starts nothing.
        self.assertEqual(Sandbox.list(), [])

    def test_a_sandbox_of_its_own(self):
        kit = self.kit(image="python:3.12", gpu=1, idle_timeout=900)
        f = path("kit", "note.txt")
        first = kit.run_tool("sandbox_write_file", {"path": f, "content": "kept"})
        self.assertFalse(first.is_error, first.text)
        (info,) = Sandbox.list()
        self.assertIn(info.id, first.text)
        self.assertIn("started for this session", first.text)
        self.assertEqual((info.image, len(info.gpus)), ("python:3.12", 1))
        self.assertAlmostEqual(info.expires_at.timestamp(), time.time() + 900, delta=10)

        second = kit.run_tool("sandbox_exec", {"command": "cat " + f})
        self.assertIn("kept", second.text)
        self.assertNotIn("started for this session", second.text)
        self.assertEqual((second.data["exit_code"], second.data["stdout"], second.data["sandbox_id"]), (0, "kept", info.id))
        self.assertEqual(len(Sandbox.list()), 1)
        self.assertEqual(kit.sandboxes, [info.id])

    def test_calls_as_each_api_returns_them(self):
        kit = self.kit()
        # Chat Completions, as a dict: the arguments are JSON text.
        r = kit.run_tool_call({"id": "call_1", "type": "function",
                               "function": {"name": "sandbox_exec", "arguments": '{"command": "echo chat"}'}})
        self.assertIn("chat", r.text)
        self.assertEqual(r.as_openai_message(), {"role": "tool", "tool_call_id": "call_1", "content": r.text})
        # The same as the objects an SDK returns.
        call = types.SimpleNamespace(id="call_2", type="function", function=types.SimpleNamespace(
            name="sandbox_exec", arguments='{"command": "echo object"}'))
        r = kit.run_tool_call(call)
        self.assertEqual((r.call_id, "object" in r.text), ("call_2", True))
        # Responses.
        r = kit.run_tool_call({"type": "function_call", "call_id": "fc_1", "id": "item_9", "name": "sandbox_exec",
                               "arguments": '{"command": "echo responses"}'})
        self.assertEqual((r.call_id, "responses" in r.text), ("fc_1", True))
        # Messages: the arguments are already an object.
        r = kit.run_tool_call({"type": "tool_use", "id": "toolu_1", "name": "sandbox_exec", "input": {"command": "exit 3"}})
        self.assertEqual(r.as_anthropic_block(),
                         {"type": "tool_result", "tool_use_id": "toolu_1", "content": r.text, "is_error": False})
        self.assertIn("exit code: 3", r.text)
        r = kit.run_tool_call(types.SimpleNamespace(type="tool_use", id="toolu_2", name="sandbox_exec",
                                                    input={"command": "echo block"}))
        self.assertEqual((r.call_id, "block" in r.text), ("toolu_2", True))
        # Gemini.
        r = kit.run_tool_call({"name": "sandbox_exec", "args": {"command": "echo gemini"}})
        self.assertEqual((r.call_id, "gemini" in r.text), ("", True))
        # A tool with no arguments at all.
        for empty in ({"name": "sandbox_list"}, {"function": {"name": "sandbox_list", "arguments": ""}},
                      {"function": {"name": "sandbox_list", "arguments": "{}"}}, {"name": "sandbox_list", "input": {}}):
            self.assertFalse(kit.run_tool_call(empty).is_error)
        self.assertEqual(len(Sandbox.list()), 1)

    def test_a_models_mistakes_come_back_as_text_for_it(self):
        kit = self.kit()
        cases = [
            (lambda: kit.run_tool("sandbox_exec", '{"command": "ls"'), "invalid_request", "not valid JSON"),
            (lambda: kit.run_tool("sandbox_exec", "[1, 2]"), "invalid_request", "JSON object"),
            (lambda: kit.run_tool("sandbox_exec", {"comand": "ls"}), "invalid_request", "comand"),
            (lambda: kit.run_tool("sandbox_teleport", {}), "unknown_tool", "sandbox_exec"),
            (lambda: kit.run_tool_call({"id": "x"}), "invalid_request", "names no tool"),
            (lambda: kit.run_tool("sandbox_exec", {"sandbox_id": "sbx_nope", "command": "ls"}), "sandbox_not_found", "sandbox_list"),
            (lambda: kit.run_tool("sandbox_create", {"gpu": 7}), "gpu_unavailable", "GPU"),
        ]
        for call, code, say in cases:
            r = call()
            self.assertTrue(r.is_error, r.text)
            self.assertEqual(r.code, code, r.text)
            self.assertIn(say, r.text)
        # A sandbox the model named that is gone is not replaced by guesswork.
        self.assertEqual(len(Sandbox.list()), 1)

    def test_bad_session_settings(self):
        # Refused at the start, as boxfork mcp refuses them.
        for options, say in (({"gpu": -1}, "gpu cannot be negative"),
                             ({"idle_timeout": 0}, "idle_timeout must be more than zero")):
            with self.assertRaises(BoxforkError) as caught:
                Toolkit(url="http://127.0.0.1:1", api_key="abx_some_key_0000000000000", **options)
            self.assertIn(say, str(caught.exception))

    def test_no_daemon(self):
        kit = Toolkit(url="http://127.0.0.1:1", api_key="abx_some_key_0000000000000")
        r = kit.run_tool("sandbox_exec", {"command": "true"})
        self.assertTrue(r.is_error)
        self.assertEqual(r.code, "unreachable")
        self.assertIn("boxfork serve", r.text)
        kit.close()  # nothing to remove, nothing raised

    def test_the_cap(self):
        kit = self.kit(max_sandboxes=3)
        self.assertFalse(kit.run_tool("sandbox_exec", {"command": "true"}).is_error)   # its own: 1
        self.assertFalse(kit.run_tool("sandbox_create", {}).is_error)                  # 2
        r = kit.run_tool("sandbox_fork", {"count": 2})
        self.assertEqual((r.is_error, r.code), (True, "limit_reached"))
        self.assertIn("at most 3", r.text)
        self.assertFalse(kit.run_tool("sandbox_fork", {}).is_error)                    # 3
        self.assertTrue(kit.run_tool("sandbox_create", {}).is_error)
        self.assertEqual(len(Sandbox.list()), 3)
        kit.run_tool("sandbox_kill", {"sandbox_id": kit.sandboxes[0]})
        self.assertFalse(kit.run_tool("sandbox_create", {}).is_error)

    def test_sandboxes_live_while_used(self):
        kit = self.kit(idle_timeout=900)

        def left(sid):
            return Sandbox.connect(sid).info.expires_at.timestamp() - time.time()

        kit.run_tool("sandbox_exec", {"command": "true"})
        own = kit.sandboxes[0]
        Sandbox.connect(own).set_timeout(60)       # as if 14 minutes had passed
        kit.run_tool("sandbox_exec", {"command": "true"})
        self.assertAlmostEqual(left(own), 900, delta=10)

        made = kit.run_tool("sandbox_create", {}).data["id"]
        self.assertAlmostEqual(left(made), 900, delta=10)
        Sandbox.connect(made).set_timeout(60)
        kit.run_tool("sandbox_exec", {"sandbox_id": made, "command": "true"})
        self.assertAlmostEqual(left(made), 900, delta=10)

        # A timeout the model chose is its choice: it is not overruled.
        chosen = kit.run_tool("sandbox_create", {"timeout_seconds": 60}).data["id"]
        kit.run_tool("sandbox_exec", {"sandbox_id": chosen, "command": "true"})
        self.assertLess(left(chosen), 61)
        # Nor is a sandbox the toolkit did not start.
        outside = self.sandbox(timeout=60)
        kit.run_tool("sandbox_exec", {"sandbox_id": outside.id, "command": "true"})
        self.assertLess(left(outside.id), 61)

    def test_a_sandbox_that_expired_is_replaced_and_said_so(self):
        kit = self.kit()
        kit.run_tool("sandbox_exec", {"command": "true"})
        old = kit.sandboxes[0]
        Sandbox.connect(old).kill()
        r = kit.run_tool("sandbox_exec", {"command": "echo still works"})
        self.assertFalse(r.is_error, r.text)
        (new,) = kit.sandboxes
        self.assertNotEqual(new, old)
        for say in (old, new, "Files from before are gone", "still works"):
            self.assertIn(say, r.text)

    def test_a_cleanup_that_fails_is_said(self):
        from boxfork._http import Connection
        kit = Toolkit()
        kit.run_tool("sandbox_exec", {"command": "true"})
        kit.run_tool("sandbox_create", {})
        ids = sorted(kit.sandboxes)
        real, kit._conn = kit._conn, Connection("http://127.0.0.1:1", "abx_some_key_0000000000000")
        with self.assertRaises(BoxforkError) as raised:
            kit.close()
        for sid in ids:
            self.assertIn(sid, str(raised.exception))
        self.assertIn("left to expire", str(raised.exception))
        # They are still known, so closing again once the daemon is back removes them.
        self.assertEqual(sorted(kit.sandboxes), ids)
        # An error on its way out of a with block is not replaced by this one.
        with self.assertRaises(ZeroDivisionError):
            with kit:
                1 / 0
        kit._conn = real
        kit.close()
        self.assertEqual(kit.sandboxes, [])
        self.assertEqual(Sandbox.list(), [])

    def test_close(self):
        outside = self.sandbox()
        with Toolkit() as kit:
            kit.run_tool("sandbox_exec", {"command": "true"})
            kit.run_tool("sandbox_create", {"gpu": 1})
            kit.run_tool("sandbox_fork", {"count": 2})
            removed = kit.sandboxes[0]
            kit.run_tool("sandbox_kill", {"sandbox_id": removed})
            self.assertEqual(len(Sandbox.list()), 4)
        # What the toolkit started is gone, the GPU is free, the rest is not touched.
        self.assertEqual([s.id for s in Sandbox.list()], [outside.id])
        self.assertEqual(boxfork.gpus()[0].sandbox_id, "")
        self.assertEqual(kit.sandboxes, [])

        with Toolkit(keep=True) as kit:
            kit.run_tool("sandbox_exec", {"command": "true"})
            kept = kit.sandboxes[0]
        self.assertIn(kept, [s.id for s in Sandbox.list()])

    def test_two_first_calls_at_once_share_one_sandbox(self):
        kit = self.kit()
        results = []
        threads = [threading.Thread(target=lambda n=n: results.append(kit.run_tool("sandbox_exec", {"command": f"echo {n}"})))
                   for n in range(6)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual([r.is_error for r in results], [False] * 6)
        self.assertEqual(len(Sandbox.list()), 1)

    def test_code_blocks_for_models_without_tool_calling(self):
        kit = self.kit()
        work = path("blocks")
        reply = ("Here is the plan.\n\n```sh\necho from the shell\nexit 4\n```\n\nIt should print:\n\n"
                 "```\nfrom the shell\n```\n\nand a table:\n\n```json\n{\"not\": \"code\"}\n```\n\n"
                 "```bash title=\"second\"\necho again $((6*7))\n```\n")
        out = kit.run_code_blocks(reply, workdir=work)
        self.assertEqual(out.count("[block"), 2)
        self.assertIn("[block 1, sh]\nexit code: 4\nstdout:\nfrom the shell", out)
        self.assertIn("again 42", out)
        self.assertNotIn("not", out.replace("cannot", ""))
        # Nothing to run is None, and starts nothing.
        other = self.kit()
        self.assertIsNone(other.run_code_blocks("No code here.\n\n```\njust output\n```\n"))
        self.assertIsNone(other.run_code_blocks("```python\n\n```"))
        self.assertEqual(other.sandboxes, [])

    def test_a_whole_conversation_with_a_scripted_model(self):
        """The loop a developer writes, with a stand-in for the model."""
        kit = self.kit()
        f = path("loop", "answer.txt")
        script = [  # what the "model" asks for, turn by turn
            [{"id": "c1", "type": "function", "function": {"name": "sandbox_write_file", "arguments": json.dumps(
                {"path": f, "content": "6 * 7\n"})}}],
            [{"id": "c2", "type": "function", "function": {"name": "sandbox_exec", "arguments": json.dumps(
                {"command": f"echo $(( $(cat {f}) ))"})}},
             {"id": "c3", "type": "function", "function": {"name": "gpu_list", "arguments": "{}"}}],
            [],
        ]
        messages = [{"role": "user", "content": "What is six times seven? Use the sandbox."}]
        tools = kit.tools("openai")
        turns = 0
        for calls in script:
            turns += 1
            self.assertTrue(tools)
            messages.append({"role": "assistant", "tool_calls": calls})
            if not calls:
                break
            for call in calls:
                messages.append(kit.run_tool_call(call).as_openai_message())
        tool_messages = [m for m in messages if m["role"] == "tool"]
        self.assertEqual([m["tool_call_id"] for m in tool_messages], ["c1", "c2", "c3"])
        self.assertIn("42", tool_messages[1]["content"])
        self.assertIn("NVIDIA A100", tool_messages[2]["content"])
        self.assertEqual((turns, len(Sandbox.list())), (3, 1))
        json.dumps(messages)  # everything handed back is plain JSON


class Listener:
    """A server of this machine that records each request's first line and
    whether a key came with it, and answers every one the same way."""

    def __init__(self, test, status=200, headers=(), body=b'{"sandboxes": []}'):
        self.heard = []
        self._sock = socket.create_server(("127.0.0.1", 0))
        self.url = "http://127.0.0.1:%d" % self._sock.getsockname()[1]
        self._answer = (b"HTTP/1.1 %d X\r\nContent-Type: application/json\r\nConnection: close\r\n" % status
                        + b"".join(h.encode() + b"\r\n" for h in headers)
                        + b"Content-Length: %d\r\n\r\n" % len(body) + body)
        test.addCleanup(self._sock.close)
        threading.Thread(target=self._serve, daemon=True).start()

    def _serve(self):
        while True:
            try:
                conn, _addr = self._sock.accept()
            except OSError:
                return
            with conn:
                lines = conn.recv(65536).decode("latin1").split("\r\n")
                self.heard.append((lines[0], any(l.lower().startswith("authorization:") for l in lines)))
                conn.sendall(self._answer)


class TestTheKeyGoesNowhereElse(Base):
    def proxied(self, proxy):
        env = {name: proxy.url for name in ("http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY")}
        env.update(no_proxy="", NO_PROXY="")
        saved = {name: os.environ.get(name) for name in env}
        os.environ.update(env)

        def restore():
            for name, value in saved.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value
        self.addCleanup(restore)

    def test_a_local_daemon_is_not_reached_through_a_proxy(self):
        proxy = Listener(self)
        self.proxied(proxy)
        # Everything that talks to the daemon, with a proxy in the environment.
        sbx = self.sandbox()
        self.assertEqual(sbx.run("echo direct").stdout, "direct\n")
        self.assertEqual(sbx.run("echo streamed", on_stdout=lambda _t: None).stdout, "streamed\n")
        sbx.files.write(path("proxied.txt"), "x")
        self.assertEqual(sbx.files.read(path("proxied.txt")), "x")
        with Toolkit() as kit:
            self.assertFalse(kit.run_tool("sandbox_exec", {"command": "true"}).is_error)
        self.assertEqual(len(self.Sandbox.list()), 1)
        self.assertEqual(proxy.heard, [])
        # By each of its names.
        port = os.environ["BOXFORK_URL"].rsplit(":", 1)[1]
        self.assertEqual(len(self.Sandbox.list(url="http://localhost:" + port)), 1)
        self.assertEqual(proxy.heard, [])

    def test_a_daemon_elsewhere_is_reached_as_the_environment_says(self):
        """Only the local case is special: a proxy is still how the world outside is reached."""
        proxy = Listener(self)
        self.proxied(proxy)
        self.assertEqual(self.Sandbox.list(url="http://sandboxes.example.com:7070", api_key="abx_some_key_0000000000000"), [])
        self.assertEqual(proxy.heard, [("GET http://sandboxes.example.com:7070/v1/sandboxes HTTP/1.1", True)])

    def test_the_key_does_not_follow_a_redirect(self):
        elsewhere = Listener(self)
        for status in (301, 302, 303, 307, 308):
            not_the_daemon = Listener(self, status, ["Location: " + elsewhere.url + "/v1/sandboxes"], b"")
            conn = self.c.conn(not_the_daemon.url, "abx_some_key_0000000000000")
            calls = (lambda: conn.call("GET", "/v1/sandboxes"),
                     lambda: conn.call("POST", "/v1/tools/sandbox_list", json_body={}),
                     lambda: conn.open("PUT", "/v1/sandboxes/sbx_1/files", query={"path": "/f"}, body=b"x", length=1))
            for call in calls:
                with warnings.catch_warnings(record=True) as seen:
                    warnings.simplefilter("always")
                    with self.assertRaises(APIError) as raised:
                        call()
                    gc.collect()
                self.assertEqual((raised.exception.status, raised.exception.code), (status, "http_error"))
                for say in ("redirect", elsewhere.url, "not followed"):
                    self.assertIn(say, str(raised.exception))
                self.assertEqual([str(w.message) for w in seen if issubclass(w.category, ResourceWarning)], [])
            self.assertEqual(len(not_the_daemon.heard), len(calls))
        self.assertEqual(elsewhere.heard, [])
        # As a tool result, it is words for the model.
        kit = Toolkit(url=Listener(self, 302, ["Location: " + elsewhere.url + "/x"], b"").url, api_key="abx_some_key_0000000000000")
        r = kit.run_tool("sandbox_list")
        self.assertEqual((r.is_error, r.code), (True, "http_error"))
        self.assertEqual(elsewhere.heard, [])


class TestBytesAndModes(Base):
    def test_input_that_is_not_text(self):
        sbx = self.sandbox()
        raw = bytes(range(256)) * 4
        got = path("stdin.bin")
        self.assertTrue(sbx.run(["sh", "-c", 'cat > "$0"', got], stdin=raw).ok)
        with open(got, "rb") as f:
            self.assertEqual(f.read(), raw)
        for kind in (bytearray(raw), memoryview(raw)):
            self.assertTrue(sbx.run(["sh", "-c", 'cat > "$0"', got], stdin=kind, on_stdout=lambda _t: None).ok)
            with open(got, "rb") as f:
                self.assertEqual(f.read(), raw)
        # No bytes at all is still input: the command sees its end.
        r = sbx.run("cat; echo done", stdin=b"", timeout=20)
        self.assertEqual((r.stdout, r.timed_out), ("done\n", False))

    def test_a_download_keeps_the_files_mode(self):
        sbx = self.sandbox()
        old = os.umask(0o022)
        self.addCleanup(os.umask, old)
        folder = path("modes")
        os.makedirs(folder, exist_ok=True)
        for name, mode in (("run.sh", 0o755), ("private", 0o600), ("shared", 0o666)):
            inside = os.path.join(folder, "in-" + name)
            sbx.files.write(inside, "#!/bin/sh\necho ran\n", mode=mode)
            out = os.path.join(folder, "out-" + name)
            sbx.files.download(inside, out)
            self.assertEqual(oct(os.stat(out).st_mode & 0o777), oct(mode & ~0o022), name)
        self.assertEqual(subprocess.run([os.path.join(folder, "out-run.sh")], capture_output=True).stdout, b"ran\n")
        # Over a file that is there, the copy has the source's mode too.
        sbx.files.download(os.path.join(folder, "in-private"), os.path.join(folder, "out-run.sh"))
        self.assertEqual(oct(os.stat(os.path.join(folder, "out-run.sh")).st_mode & 0o777), "0o600")
        self.assertEqual([n for n in os.listdir(folder) if n.startswith(".boxfork-download-")], [])

    def test_a_streamed_command_that_never_stops_printing(self):
        sbx = self.sandbox()
        seen = {"out": 0, "err": 0}

        def count(kind):
            def add(text):
                seen[kind] += len(text)
            return add
        # 6 MiB on each stream: the callbacks get all of it, the result the
        # first 4 MiB and the news that there was more.
        # One byte goes first, on its own, so that the cut does not fall
        # where one piece of output ends and the next begins.
        cmd = "printf x; sleep 0.3; head -c 6291455 /dev/zero | tr '\\0' a; head -c 6291456 /dev/zero | tr '\\0' b >&2"
        r = sbx.run(cmd, on_stdout=count("out"), on_stderr=count("err"))
        self.assertEqual(seen, {"out": 6 << 20, "err": 6 << 20})
        self.assertEqual((len(r.stdout), len(r.stderr), r.truncated, r.exit_code), (4 << 20, 4 << 20, True, 0))
        self.assertEqual((r.stdout[0], set(r.stdout[1:]), set(r.stderr)), ("x", {"a"}, {"b"}))
        # Under the limit nothing is cut and nothing is said to be.
        r = sbx.run("head -c 1048576 /dev/zero | tr '\\0' a", on_stdout=lambda _t: None)
        self.assertEqual((len(r.stdout), r.truncated), (1 << 20, False))


class TestToolkitRules(Base):
    def kit(self, **options):
        kit = Toolkit(**options)
        self.addCleanup(kit.close)
        return kit

    def together(self, calls):
        results = [None] * len(calls)

        def run(i):
            results[i] = calls[i]()
        threads = [threading.Thread(target=run, args=(i,)) for i in range(len(calls))]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        return results

    def test_the_cap_holds_for_calls_made_at_once(self):
        kit = self.kit(max_sandboxes=2)
        results = self.together([lambda: kit.run_tool("sandbox_create", {})] * 8)
        self.assertEqual(sorted(r.code for r in results), [""] * 2 + ["limit_reached"] * 6)
        self.assertEqual((len(Sandbox.list()), len(kit.sandboxes)), (2, 2))

        # The same for the toolkit's own sandbox and forks of it.
        kit = self.kit(max_sandboxes=3)
        results = self.together([lambda: kit.run_tool("sandbox_fork", {"count": 2})] * 6)
        self.assertEqual(sum(1 for r in results if not r.is_error), 1)
        self.assertEqual(len(kit.sandboxes), 3)

    def test_a_call_that_fails_takes_no_room(self):
        kit = self.kit(max_sandboxes=1)
        for _ in range(3):
            for args in ({"image": "no/such:image"}, {"cpus": "many"}, {"gpu": 7}):
                r = kit.run_tool("sandbox_create", args)
                self.assertTrue(r.is_error)
                self.assertNotEqual(r.code, "limit_reached", r.text)
        self.assertFalse(kit.run_tool("sandbox_create", {}).is_error)
        self.assertEqual(kit.run_tool("sandbox_create", {}).code, "limit_reached")

    def test_the_cap_cannot_be_spelt_around(self):
        kit = self.kit(max_sandboxes=3)
        kit.run_tool("sandbox_exec", {"command": "true"})
        for args in ({"Count": 6}, {"COUNT": 6}, {"count": 2.5}, {"count": "6"}, '{"count": 2, "Count": 6}'):
            self.assertTrue(kit.run_tool("sandbox_fork", args).is_error, args)
        self.assertEqual(len(Sandbox.list()), 1)
        self.assertFalse(kit.run_tool("sandbox_fork", {"count": 2}).is_error)   # the refusals took no room

    def test_a_name_that_is_no_tools_is_sent_nowhere(self):
        proxy = Listener(self, 200, body=b'{"text": "ran", "tools": []}')
        real = self.kit()
        definitions = real.tools("raw")
        kit = Toolkit(url=proxy.url, api_key="abx_some_key_0000000000000")
        kit._raw = definitions
        for name in ("sandbox_list?x=1", "sandbox_list/../../sandboxes", "sandbox list", "sandbox_lïst", "", "../gpus", 7, None):
            r = kit.run_tool(name, {})          # never raises, whatever the name
            self.assertEqual((r.is_error, r.code), (True, "unknown_tool"), name)
            self.assertIn("sandbox_exec", r.text)
        self.assertEqual(proxy.heard, [])
        self.assertEqual(kit.run_tool("sandbox_list").text, "ran")
        self.assertEqual(proxy.heard, [("POST /v1/tools/sandbox_list HTTP/1.1", True)])

    def test_a_sandbox_id_that_is_not_one(self):
        kit = self.kit()
        for sid in (123, ["sbx_1"], True, 0, False, {}):
            r = kit.run_tool("sandbox_exec", {"sandbox_id": sid, "command": "echo ran"})
            self.assertTrue(r.is_error, sid)
            self.assertIn("sandbox_id", r.text)
        # Not replaced with the toolkit's own sandbox, and none was started.
        self.assertEqual(Sandbox.list(), [])
        for sid in (None, ""):
            self.assertIn("ran", kit.run_tool("sandbox_exec", {"sandbox_id": sid, "command": "echo ran"}).text)
        self.assertEqual(len(Sandbox.list()), 1)

    def test_a_sandbox_outlives_the_commands_running_in_it(self):
        kit = self.kit(idle_timeout=60)

        def left(sid):
            return Sandbox.connect(sid).info.expires_at.timestamp() - time.time()

        kit.run_tool("sandbox_exec", {"command": "true"})
        (own,) = kit.sandboxes
        self.assertLess(left(own), 61)
        long = threading.Thread(target=kit.run_tool, args=("sandbox_exec", {"command": "sleep 3"}))
        long.start()
        time.sleep(1)
        # The command may run for half an hour, so its sandbox is there that long.
        self.assertAlmostEqual(left(own), 60 + 1800, delta=10)
        # A short call beside it does not cut that down behind its back.
        kit.run_tool("sandbox_exec", {"command": "true"})
        kit.run_tool("sandbox_read_file", {"path": "/etc/hosts"})
        self.assertGreater(left(own), 1800)
        long.join()
        self.assertAlmostEqual(left(own), 60, delta=10)
        # A timeout the model chose is not overruled, during or after.
        chosen = kit.run_tool("sandbox_create", {"timeout_seconds": 45}).data["id"]
        long = threading.Thread(target=kit.run_tool, args=("sandbox_exec", {"sandbox_id": chosen, "command": "sleep 1"}))
        long.start()
        time.sleep(0.5)
        self.assertLess(left(chosen), 46)
        long.join()

    def test_a_closed_toolkit_starts_nothing(self):
        kit = Toolkit()
        kit.run_tool("sandbox_exec", {"command": "true"})
        kit.close()
        for call in (lambda: kit.run_tool("sandbox_exec", {"command": "true"}),
                     lambda: kit.run_tool("sandbox_create", {}),
                     lambda: kit.run_tool("sandbox_list"),
                     lambda: kit.run_tool_call({"name": "sandbox_create", "input": {}, "id": "c1"})):
            r = call()
            self.assertEqual((r.is_error, r.code), (True, "closed"))
            self.assertIn("closed", r.text)
        self.assertEqual(kit.run_tool_call({"name": "sandbox_create", "input": {}, "id": "c1"}).call_id, "c1")
        self.assertIn("could not be run", kit.run_code_blocks("```sh\necho hi\n```"))
        self.assertEqual((Sandbox.list(), kit.sandboxes), ([], []))
        kit.close()  # closing twice is closing

        # With keep, what there is stays, and still nothing more is started.
        kept = Toolkit(keep=True)
        kept.run_tool("sandbox_exec", {"command": "true"})
        kept.close()
        self.assertEqual(kept.run_tool("sandbox_create", {}).code, "closed")
        self.assertEqual(len(Sandbox.list()), 1)

    def test_closing_while_calls_are_under_way_leaves_nothing(self):
        for first in ("sandbox_exec", "sandbox_create", "sandbox_fork"):
            kit = Toolkit()
            if first == "sandbox_fork":
                kit.run_tool("sandbox_exec", {"command": "true"})
            args = {"command": "sleep 0.3"} if first == "sandbox_exec" else {}
            results = []
            calls = [threading.Thread(target=lambda: results.append(kit.run_tool(first, args))) for _ in range(6)]
            for t in calls:
                t.start()
            time.sleep(0.01)
            kit.close()
            for t in calls:
                t.join()
            self.assertEqual((first, Sandbox.list(), kit.sandboxes), (first, [], []))
            # Each call either did its work before the close or says it was closed.
            for r in results:
                self.assertIn(r.code, ("", "closed", "sandbox_not_found"), r.text)


class InTheSandbox:
    """A program on a port that a sandbox of the test server reaches. The
    engine of that server runs the helper in its own process, on this
    machine, so a port of this machine is a port of the sandbox."""

    def __init__(self, test, serve, port=0):
        self._sock = socket.create_server(("127.0.0.1", port))
        self.port = self._sock.getsockname()[1]
        self._serve = serve
        test.addCleanup(self._sock.close)
        threading.Thread(target=self._loop, daemon=True).start()

    def _loop(self):
        while True:
            try:
                conn, _addr = self._sock.accept()
            except OSError:
                return
            threading.Thread(target=self._one, args=(conn,), daemon=True).start()

    def _one(self, conn):
        try:
            self._serve(conn)
        finally:
            conn.close()


def _echo(conn):
    while True:
        piece = conn.recv(65536)
        if not piece:
            return
        conn.sendall(piece)


def _silent(conn):
    """A program that answers nothing and holds its connection open, as a
    WebSocket with no traffic does."""
    while conn.recv(65536):
        pass


#: A part of an answer, which _a_part_then_silence sends.
_PART = b"part of an answer"


def _a_part_then_silence(conn):
    """A program that sends a part of an answer and then says nothing, so
    that only the end of the sandbox ends the bridge."""
    conn.sendall(_PART)
    while conn.recv(65536):
        pass


def _a_part_then_a_reset(release):
    """A program that sends a part of an answer and then resets its
    connection, as a program that crashes with its input unread does.

    The reset waits for ``release``: a reset drops what the other side did
    not read yet, and the part must reach the client first.
    """
    def serve(conn):
        conn.sendall(_PART)
        release.wait(60)
        conn.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    return serve


def _page(conn):
    """An HTTP answer, as a program in a sandbox gives one."""
    head = b""
    while b"\r\n\r\n" not in head:
        piece = conn.recv(65536)
        if not piece:
            return
        head += piece
    body = b"hello from the sandbox"
    conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n" % len(body) + body)


def _read_all_then_answer(conn):
    """A program that answers only once its input has ended."""
    got = b""
    while True:
        piece = conn.recv(65536)
        if not piece:
            break
        got += piece
    conn.sendall(b"read %d bytes" % len(got))


def _reads_slowly_then_answers(pause):
    """A program that waits a little on each piece it reads and answers
    how many bytes it got once its input ends.

    The wait is the point: a client that sends faster than this program
    reads has bytes of its input on the way when it ends that input, and
    those are the bytes a bridge can drop. It is not a wait for
    something to happen; it is the slow program the test needs.
    """
    def serve(conn):
        got = 0
        while True:
            piece = conn.recv(65536)
            if not piece:
                break
            got += len(piece)
            time.sleep(pause)
        conn.sendall(b"read %d bytes" % got)
    return serve


def _notes_the_end_of_its_input(record):
    """A program that puts the moment its input ended in ``record``.

    It sends nothing and it closes nothing, so the only thing a test of
    it reads is whether the end of its input arrived.
    """
    def serve(conn):
        while conn.recv(65536):
            pass
        record.append(time.monotonic())
    return serve


def _counts_what_it_got(got, pause):
    """A program that counts its whole input and puts the count in ``got``.

    It waits a little on each piece it reads, so the bytes of a client
    that sends faster are still on their way when that client closes the
    connection. The count goes in a list and not down the connection: the
    client of a test of a close is gone before the answer could reach it.
    """
    def serve(conn):
        n = 0
        while True:
            piece = conn.recv(65536)
            if not piece:
                break
            n += len(piece)
            time.sleep(pause)
        got.append(n)
    return serve


def _holds_its_side_open(release):
    """A program that reads its input to the end and then keeps its side
    of the connection open, as a server of a WebSocket with no traffic
    does. Only ``release`` lets it close."""
    def serve(conn):
        while conn.recv(65536):
            pass
        release.wait(60)
    return serve


def _count_this_many_then_answer(count):
    """A program that answers how many bytes it read, once it has that
    many or its input ends.

    It counts instead of keeping the bytes, so a test can send megabytes
    through a bridge, and it answers at the count, so it needs no end of
    its input: a byte of a large input that the bridge dropped is the
    difference between the two numbers in the answer.
    """
    def serve(conn):
        got = 0
        while got < count:
            piece = conn.recv(65536)
            if not piece:
                break
            got += len(piece)
        conn.sendall(b"read %d bytes" % got)
    return serve


def free_port():
    """A port of this machine that nothing listens on now.

    Whatever runs beside the test can be listening there a moment later,
    so this is for a test that binds the port itself. A test that needs a
    port with nothing on it uses CLOSED_PORT.
    """
    with socket.create_server(("127.0.0.1", 0)) as sock:
        return sock.getsockname()[1]


#: A port that nothing listens on in practice: a port under 1024 needs the
#: privileges of root on Linux, nothing of this project asks for one, and no
#: usual service uses port 1. A machine where a program does listen there
#: makes these tests fail, not pass. A port
#: that the kernel hands out is free at the moment a test asks for it, and
#: a test of a port with nothing on it would then read the answer of
#: whatever took it.
CLOSED_PORT = 1


def answer_of(test, stream, timeout=20):
    """What a port sends up to the end of its stream, with a bound.

    The bound is the point: a bridge that never carries the end of an input
    leaves the program in the sandbox waiting, and this must fail the test
    by name instead of timing the whole suite out. Both clients read through
    the same calls, so this runs for both.
    """
    got, failure = [], []

    def read():
        try:
            while True:
                piece = stream.recv()
                if not piece:
                    return
                got.append(piece)
        except BaseException as e:
            failure.append(e)

    reader = threading.Thread(target=read, name="answer-of-the-port", daemon=True)
    reader.start()
    reader.join(timeout)
    if reader.is_alive():
        test.fail("the port of the sandbox sent no end of its answer in %g s" % timeout)
    if failure:
        raise failure[0]
    return b"".join(got)


def answer_on(test, sock, timeout=20):
    """What a local connection of a forward gets up to the end of its
    stream, with the same bound and for the same reason as :func:`answer_of`.
    """
    sock.settimeout(timeout)
    got = b""
    while True:
        try:
            piece = sock.recv(65536)
        except socket.timeout:
            test.fail("the forward sent no end of the answer in %g s; it sent %r" % (timeout, got))
        if not piece:
            return got
        got += piece


class TestPorts(Base):
    def test_a_forward_gives_a_local_port_to_a_port_of_the_sandbox(self):
        """Anything that speaks to the local address speaks to the port in the sandbox."""
        page = InTheSandbox(self, _page)
        with self.Sandbox.create() as sbx:
            with sbx.forward(page.port) as f:
                self.assertEqual(f.address[0], "127.0.0.1")
                self.assertNotEqual(f.address[1], 0)
                self.assertEqual(f.url, "http://127.0.0.1:%d" % f.address[1])
                self.assertEqual(f.port, page.port)
                with urllib.request.urlopen(f.url + "/reset", timeout=30) as res:
                    self.assertEqual(res.read(), b"hello from the sandbox")
                # A second request opens a bridge of its own.
                with urllib.request.urlopen(f.url + "/step", timeout=30) as res:
                    self.assertEqual(res.read(), b"hello from the sandbox")
                self.assertIsNone(f.last_error)
                address = f.address
            # The forward is closed, so the local port is gone with it.
            with self.assertRaises(OSError):
                socket.create_connection(address, timeout=5).close()

    def test_last_error_says_what_happened_to_the_last_connection(self):
        """A connection that gets its bridge clears it.

        A caller must be able to tell a failure that is now from one that
        is over: a forward that kept the first failure for its whole life
        says nothing about the connection the caller is asking about.
        """
        port = free_port()
        with self.Sandbox.create() as sbx:
            with sbx.forward(port) as f:
                # Nothing listens on the port yet, so this connection gets
                # no bridge.
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.settimeout(30)
                    self.assertEqual(sock.recv(16), b"")
                for _ in range(500):
                    if f.last_error is not None:
                        break
                    time.sleep(0.02)
                self.assertIsInstance(f.last_error, APIError)
                self.assertEqual(f.last_error.code, "port_closed")
                # The program starts, and the next connection gets a bridge.
                InTheSandbox(self, _page, port)
                with urllib.request.urlopen(f.url + "/page", timeout=60) as answer:
                    self.assertEqual(answer.read(), b"hello from the sandbox")
                self.assertIsNone(f.last_error, "last_error kept a failure that is over")

    def test_a_forward_closes_while_a_local_connection_is_open(self):
        """A keep-alive client and a WebSocket hold their connection open.

        The end of the block must end those connections and come back, and
        not wait for the program in the sandbox to close its side: a
        WebSocket never does.
        """
        echo = InTheSandbox(self, _echo)
        quiet = InTheSandbox(self, _silent)
        with self.Sandbox.create() as sbx:
            kept_alive = sbx.forward(echo.port)
            silent_one = sbx.forward(quiet.port)
            kept = socket.create_connection(kept_alive.address, timeout=30)
            self.addCleanup(kept.close)
            kept.settimeout(20)
            kept.sendall(b"ping")
            self.assertEqual(kept.recv(4), b"ping")
            # A connection that neither side says anything on, as a
            # WebSocket with no traffic is.
            silent = socket.create_connection(silent_one.address, timeout=30)
            self.addCleanup(silent.close)
            for forward, what in ((kept_alive, "a connection that answered"), (silent_one, "a silent connection")):
                closing = threading.Thread(target=forward.close, name="closing-a-forward", daemon=True)
                closing.start()
                closing.join(20)
                self.assertFalse(closing.is_alive(), "close() did not come back in 20 s with %s open" % what)

    def test_closing_a_forward_ends_the_connections_that_are_open(self):
        """The local client learns of it at once, on every platform.

        On Linux a close does not wake a read of the same socket in another
        thread and sends no end of the stream, because the call that waits
        holds the socket: the connection would stay open, and the bridge,
        the helper in the sandbox and the lease on the sandbox with it.
        """
        echo = InTheSandbox(self, _echo)
        with self.Sandbox.create() as sbx:
            f = sbx.forward(echo.port)
            sock = socket.create_connection(f.address, timeout=30)
            self.addCleanup(sock.close)
            sock.settimeout(20)
            # The answer says that the bridge carries this connection, so
            # that the close below is what has to end it.
            sock.sendall(b"ping")
            self.assertEqual(sock.recv(4), b"ping")
            started = time.monotonic()
            f.close()
            waited = time.monotonic() - started
            self.assertLess(waited, 5, "close() waited %.1f s for the connections it could not wake" % waited)
            try:
                left = sock.recv(65536)
            except ConnectionResetError:
                # A reset of the connection is an end of it as well.
                left = b""
            except socket.timeout:
                self.fail("the local connection of the forward is still open after close()")
            self.assertEqual(left, b"", "the local connection carried bytes after close()")

    def test_a_forward_takes_the_local_port_it_is_given(self):
        echo = InTheSandbox(self, _echo)
        want = free_port()
        with self.Sandbox.create() as sbx:
            with sbx.forward(echo.port, local_port=want) as f:
                self.assertEqual(f.address, ("127.0.0.1", want))
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.sendall(b"ping")
                    self.assertEqual(sock.recv(4), b"ping")

    def test_a_forward_reads_away_what_a_client_sends_after_the_answer(self):
        """A local client that keeps sending gets the whole answer.

        A close while input is unread is a reset on the other side, which
        drops the last of an answer the client has not read yet, and a
        forward that stopped reading would fill the connection up and leave
        the client waiting in its write.
        """
        answer = b"abcdefgh" * 2000

        def answer_then_end_its_side(conn):
            conn.sendall(answer)
            # Its side is closed and what the client still sends is read
            # away, as a program that answers and closes politely does.
            conn.shutdown(socket.SHUT_WR)
            while conn.recv(65536):
                pass

        port = InTheSandbox(self, answer_then_end_its_side).port
        with self.Sandbox.create() as sbx:
            with sbx.forward(port) as f:
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.settimeout(30)
                    # More than the connection holds, so a forward that
                    # stops reading leaves this waiting.
                    sending = []

                    def send():
                        try:
                            sock.sendall(bytes(8 << 20))
                            # Nothing more follows, so the forward and the
                            # daemon reach the end of what they read away.
                            sock.shutdown(socket.SHUT_WR)
                            sending.append(None)
                        except BaseException as e:
                            sending.append(e)

                    sender = threading.Thread(target=send, name="sending-past-the-answer", daemon=True)
                    sender.start()
                    self.assertEqual(answer_on(self, sock, 30), answer)
                    sender.join(20)
                    self.assertFalse(sender.is_alive(),
                                     "the client could not send after the port closed its side: "
                                     "the forward stopped reading")
                    self.assertIsNone(sending[0], "what the client sent after the answer: %r" % (sending[0],))

    def test_a_forward_of_a_port_with_nothing_on_it_says_why(self):
        """A listener cannot raise into the caller, so the local connection
        is closed and last_error says what the daemon answered."""
        closed = CLOSED_PORT
        with self.Sandbox.create() as sbx:
            with sbx.forward(closed) as f:
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.settimeout(30)
                    self.assertEqual(sock.recv(16), b"")
                for _ in range(500):
                    if f.last_error is not None:
                        break
                    time.sleep(0.02)
                self.assertIsInstance(f.last_error, APIError)
                self.assertEqual(f.last_error.code, "port_closed")

    def test_one_open_connection_to_a_port_of_the_sandbox(self):
        echo = InTheSandbox(self, _echo)
        with self.Sandbox.create() as sbx:
            with sbx.open_port(echo.port) as stream:
                stream.sendall(b"0123456789")
                got = b""
                while len(got) < 10:
                    piece = stream.recv()
                    self.assertNotEqual(piece, b"")
                    got += piece
                self.assertEqual(got, b"0123456789")
                self.assertIsNotNone(stream.raw)

    def test_the_end_of_the_input_leaves_the_answer_of_the_port(self):
        port = InTheSandbox(self, _read_all_then_answer).port
        with self.Sandbox.create() as sbx:
            with sbx.open_port(port) as stream:
                stream.sendall(b"0123456789")
                stream.end_input()
                self.assertEqual(answer_of(self, stream), b"read 10 bytes")

    def test_a_large_input_reaches_the_port_over_https(self):
        """Every byte of a large input arrives, and the answer says so.

        The bytes of a bridge over HTTPS go through TLS, which holds them
        in records of its own. A client that sends more than the
        connection takes at one time must lose none of it.
        """
        size = 2 << 20
        port = InTheSandbox(self, _count_this_many_then_answer(size)).port
        piece = b"x" * (32 << 10)
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.open_port(port) as stream:
                for _ in range(size // len(piece)):
                    stream.sendall(piece)
                self.assertEqual(answer_of(self, stream, 60), b"read %d bytes" % size)

    def test_closing_a_bridge_over_https_loses_no_byte_that_sendall_took(self):
        """``close()`` waits for what the caller already sent.

        ``sendall`` comes back once the client has handed its bytes over,
        and over HTTPS asyncio holds records of its own after that. A
        close that dropped them would cut the input of the program in the
        sandbox short, and that program would read a clean end of it.
        """
        size = 4 << 20
        got = []
        port = InTheSandbox(self, _counts_what_it_got(got, 0.002)).port
        with self.Sandbox.create(url=self.over_https()) as sbx:
            stream = sbx.open_port(port)
            stream.sendall(b"x" * size)
            stream.close()
            for _ in range(1500):
                if got:
                    break
                time.sleep(0.02)
        self.assertEqual(got, [size], "close() dropped bytes that sendall had taken")

    def test_a_forward_over_https_carries_every_byte_a_local_client_sends(self):
        """A local client that sends a large input and then ends it loses no byte.

        A client that ends its input while the TLS layer still holds
        records of it would cut its own input short, and the program would
        read a clean end of an input that is not whole. The program counts
        what it got, so a byte that the bridge dropped is the difference
        between the two numbers in the answer.
        """
        size = 8 << 20
        port = InTheSandbox(self, _count_this_many_then_answer(size)).port
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.forward(port) as f:
                with socket.create_connection(f.address, timeout=60) as sock:
                    sock.sendall(b"x" * size)
                    sock.shutdown(socket.SHUT_WR)
                    self.assertEqual(answer_on(self, sock, 60), b"read %d bytes" % size)
                    self.assertIsNone(f.last_error)

    def test_a_bridge_that_the_sandbox_ended_is_an_error_and_not_an_end(self):
        """A kill under an open bridge, and the answer read to its end.

        The end of a stream is what a program that closed its side gives,
        so a bridge that the sandbox ended must not look like one: a reader
        would take a part of an answer for the whole of it.
        """
        # A port that sends a part of an answer and holds its connection
        # open, so that the kill is the only end of the bridge.
        held = InTheSandbox(self, _a_part_then_silence)
        sbx = self.Sandbox.create()
        with sbx.open_port(held.port) as stream:
            got = b""
            while len(got) < len(_PART):
                got += stream.recv()
            sbx.kill()
            with self.assertRaises(BridgeCut) as raised:
                answer_of(self, stream)
            self.assertIn("not a whole answer", str(raised.exception))

    def test_a_forward_passes_on_a_bridge_that_the_sandbox_ended(self):
        """The local client of a forward gets a reset, and not the end of
        its stream, so it does not read a part of an answer as the whole."""
        held = InTheSandbox(self, _a_part_then_silence)
        sbx = self.Sandbox.create()
        with sbx.forward(held.port) as f:
            with socket.create_connection(f.address, timeout=30) as sock:
                sock.settimeout(20)
                got = b""
                while len(got) < len(_PART):
                    got += sock.recv(65536)
                sbx.kill()
                with self.assertRaises(ConnectionResetError):
                    while True:
                        if not sock.recv(65536):
                            self.fail("the local connection ended with the end of its stream, "
                                      "which is what a program that closed its side gives")
            for _ in range(500):
                if f.last_error is not None:
                    break
                time.sleep(0.02)
            self.assertIsInstance(f.last_error, BridgeCut)

    def test_the_end_of_a_bridge_reaches_the_client_at_once(self):
        """The daemon ends its write side before it reads the rest away.

        A trainer reads an answer to the end of a stream for each step it
        takes. A daemon that ended its write side only when it stopped
        reading what the client sends would hold each of those steps for
        the ten seconds of that read.
        """
        page = InTheSandbox(self, _page)
        with self.Sandbox.create() as sbx:
            with sbx.open_port(page.port) as stream:
                # No end of the input: the daemon goes on reading this
                # client while it ends its own side.
                stream.sendall(b"GET /page HTTP/1.0\r\n\r\n")
                started = time.monotonic()
                answer = answer_of(self, stream)
                spent = time.monotonic() - started
        self.assertIn(b"hello from the sandbox", answer)
        self.assertLess(spent, 5.0, "the end of the stream came %.1f s after the answer" % spent)

    def test_a_program_that_resets_its_connection_is_not_an_ordinary_end(self):
        """The program did not close its side, so the answer is not whole.

        Over a connection of its own a client of such a program reads a
        reset. Through a bridge it must read the same thing, and not the
        end of the stream, which says that every byte arrived.
        """
        release = threading.Event()
        self.addCleanup(release.set)
        crashes = InTheSandbox(self, _a_part_then_a_reset(release))
        with self.Sandbox.create() as sbx:
            with sbx.open_port(crashes.port) as stream:
                got = b""
                while len(got) < len(_PART):
                    got += stream.recv()
                release.set()
                with self.assertRaises(BridgeCut):
                    answer_of(self, stream)

    def test_a_bridge_that_the_sandbox_ended_over_https_is_an_error(self):
        """The daemon serves TLS, and the kind of end still arrives.

        The daemon resets the connection under TLS and writes no goodbye
        of TLS on it. So the TLS session ends with nothing to say that it
        ended on purpose, and that is what a client reads as the cut.
        """
        held = InTheSandbox(self, _a_part_then_silence)
        sbx = self.Sandbox.create(url=self.over_https())
        with sbx.open_port(held.port) as stream:
            got = b""
            while len(got) < len(_PART):
                got += stream.recv()
            sbx.kill()
            with self.assertRaises(BridgeCut) as raised:
                answer_of(self, stream)
            self.assertIn("not a whole answer", str(raised.exception))

    def test_a_forward_over_https_passes_on_a_bridge_that_the_sandbox_ended(self):
        """The local client of a forward over HTTPS gets a reset as well."""
        held = InTheSandbox(self, _a_part_then_silence)
        sbx = self.Sandbox.create(url=self.over_https())
        with sbx.forward(held.port) as f:
            with socket.create_connection(f.address, timeout=30) as sock:
                sock.settimeout(20)
                got = b""
                while len(got) < len(_PART):
                    got += sock.recv(65536)
                sbx.kill()
                with self.assertRaises(ConnectionResetError):
                    while True:
                        if not sock.recv(65536):
                            self.fail("the local connection ended with the end of its stream, "
                                      "which is what a program that closed its side gives")
            for _ in range(500):
                if f.last_error is not None:
                    break
                time.sleep(0.02)
            self.assertIsInstance(f.last_error, BridgeCut)

    def test_nothing_goes_to_the_port_after_the_input_ended(self):
        """Both clients say so, and neither drops the bytes without a word."""
        echo = InTheSandbox(self, _echo)
        with self.Sandbox.create() as sbx:
            with sbx.open_port(echo.port) as stream:
                stream.end_input()
                with self.assertRaises(BoxforkError) as raised:
                    stream.sendall(b"too late")
                self.assertIn("the input of this bridge ended", str(raised.exception))

    def test_a_port_with_nothing_on_it_is_an_error_with_a_code(self):
        closed = CLOSED_PORT
        with self.Sandbox.create() as sbx:
            with self.assertRaises(APIError) as raised:
                sbx.open_port(closed)
            self.assertEqual(raised.exception.code, "port_closed")
            self.assertIn("port %d" % closed, str(raised.exception))

    def test_a_port_that_is_not_a_port_is_refused_before_any_request(self):
        with self.Sandbox.create() as sbx:
            for port in (0, -1, 65536, "8000", 8000.0, True, None):
                with self.assertRaises(BoxforkError, msg=repr(port)):
                    sbx.open_port(port)
                with self.assertRaises(BoxforkError, msg=repr(port)):
                    sbx.forward(port)
            for local in (-1, 65536, "8080"):
                with self.assertRaises(BoxforkError, msg=repr(local)):
                    sbx.forward(8000, local_port=local)

    def test_a_bridge_to_a_sandbox_that_is_gone_says_so(self):
        sbx = self.Sandbox.create()
        sbx.kill()
        with self.assertRaises(NotFound):
            sbx.open_port(8000)

    def test_many_connections_to_one_port_work_at_once(self):
        """A trainer opens one for each environment it drives."""
        echo = InTheSandbox(self, _echo)
        many = 16
        with self.Sandbox.create() as sbx:
            streams = [sbx.open_port(echo.port) for _ in range(many)]
            try:
                for i, stream in enumerate(streams):
                    stream.sendall(b"stream-%02d" % i)
                for i, stream in enumerate(streams):
                    got = b""
                    while len(got) < 9:
                        piece = stream.recv()
                        self.assertNotEqual(piece, b"")
                        got += piece
                    self.assertEqual(got, b"stream-%02d" % i)
            finally:
                for stream in streams:
                    stream.close()


class TestPortsOfTheSyncClient(Base):
    """What the sync client alone does with a bridge.

    This class is not in CONTRACT. Two things of the sync client are not
    the async client's: it carries each connection in a thread of its own,
    where the async client uses a task of an event loop; and it ends the
    input of a bridge over HTTPS, which asyncio gives no way to do. See
    TestPortsOfTheAsyncClient.
    """

    def test_the_end_of_the_input_reaches_the_port_over_https(self):
        """The daemon serves TLS, and the end of the input goes under it.

        The write side of the socket itself is what ends, as the Go client
        ends it: the TLS session stays, so the rest of the answer arrives as
        the bytes of the port and not as records of TLS.
        """
        port = InTheSandbox(self, _read_all_then_answer).port
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.open_port(port) as stream:
                stream.sendall(b"0123456789")
                stream.end_input()
                self.assertEqual(answer_of(self, stream), b"read 10 bytes")

    def test_the_end_of_a_large_input_reaches_the_port_over_https(self):
        """The end of the input comes after every byte of it.

        A client that sends faster than the program reads has bytes on the
        way when it ends its input. The program answers the count it read,
        so a byte that the end of the input cut off is the difference
        between the two numbers.
        """
        size = 2 << 20
        port = InTheSandbox(self, _reads_slowly_then_answers(0.002)).port
        piece = b"x" * (32 << 10)
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.open_port(port) as stream:
                for _ in range(size // len(piece)):
                    stream.sendall(piece)
                stream.end_input()
                self.assertEqual(answer_of(self, stream, 60), b"read %d bytes" % size)

    def test_a_forward_over_https_carries_a_half_close_of_a_local_client(self):
        """A local client that ends its input gets the answer that follows."""
        port = InTheSandbox(self, _read_all_then_answer).port
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.forward(port) as f:
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.sendall(b"0123456789")
                    sock.shutdown(socket.SHUT_WR)
                    self.assertEqual(answer_on(self, sock), b"read 10 bytes")
                    self.assertIsNone(f.last_error)

    def test_a_connection_whose_worker_cannot_start_is_closed_and_said(self):
        """A machine at its limit of threads cannot carry a connection.

        The local client then learns from the closed connection,
        last_error says why, and close() comes back: it must be safe
        whatever state a worker is in, and a thread that never started
        cannot be joined.
        """
        echo = InTheSandbox(self, _echo)
        started = threading.Thread.start

        def refuse(worker):
            if worker.name == "boxfork-bridge":
                raise RuntimeError("can't start new thread")
            started(worker)

        with self.Sandbox.create() as sbx:
            f = sbx.forward(echo.port)
            with mock.patch.object(threading.Thread, "start", refuse):
                with socket.create_connection(f.address, timeout=30) as sock:
                    sock.settimeout(20)
                    self.assertEqual(sock.recv(16), b"",
                                     "a worker that could not start carried the connection")
                for _ in range(500):
                    if f.last_error is not None:
                        break
                    time.sleep(0.02)
            self.assertIsInstance(f.last_error, RuntimeError)
            # It must not raise on the worker that never started.
            f.close()
            with self.assertRaises(OSError):
                socket.create_connection(f.address, timeout=5).close()

    def test_a_connection_whose_second_thread_cannot_start_is_closed(self):
        """A connection needs both of its threads.

        The second one carries what the local client sends. Without it a
        client of HTTP or of a WebSocket waits for the answer to a request
        that never reached the program in the sandbox. So the connection
        ends, and with a reset: its bridge was open and did not end on its
        own, and an end of the stream would read as a whole, empty answer.
        A close with the request still unread is a reset on Linux and an
        end of the stream on macOS, so the forward makes it a reset on both.
        """
        echo = InTheSandbox(self, _echo)
        started = threading.Thread.start

        def refuse(worker):
            if worker.name == "boxfork-to-port":
                raise RuntimeError("can't start new thread")
            started(worker)

        with self.Sandbox.create() as sbx:
            with sbx.forward(echo.port) as f:
                with mock.patch.object(threading.Thread, "start", refuse):
                    with socket.create_connection(f.address, timeout=30) as sock:
                        sock.settimeout(20)
                        sock.sendall(b"ping")
                        # A connection that stayed open would time out here.
                        with self.assertRaises(ConnectionResetError):
                            sock.recv(16)
                    for _ in range(500):
                        if f.last_error is not None:
                            break
                        time.sleep(0.02)
                self.assertIsInstance(f.last_error, RuntimeError)

    def test_closing_a_forward_waits_once_and_not_for_each_worker(self):
        """close() comes back while connections are still opening.

        A worker that waits for the daemon is not woken: the daemon can be
        waking a suspended sandbox, and a bridge has no timeout. The wait
        for the workers is one wait for all of them, so a forward with
        many of them does not hold close() for the wait of each one.

        The wait of the forward is two seconds here, in place of the ten
        that a user gets, so that the three workers cost two seconds and
        not thirty. What the test reads is the shape: one wait, and not
        three of them.
        """
        linger, workers = 2.0, 3
        hold = threading.Event()
        self.addCleanup(hold.set)
        opening = threading.Semaphore(0)

        def hang(*_args, **_kwargs):
            opening.release()
            hold.wait(120)
            raise BoxforkError("the test let this bridge go")

        with self.Sandbox.create() as sbx:
            f = sbx.forward(free_port())
            with mock.patch.object(boxfork._api, "FORWARD_LINGER", linger):
                with mock.patch.object(sbx._conn, "open_port", hang):
                    socks = [socket.create_connection(f.address, timeout=30) for _ in range(workers)]
                    for sock in socks:
                        self.addCleanup(sock.close)
                    for _ in socks:
                        self.assertTrue(opening.acquire(timeout=30), "a worker did not reach the daemon")
                    started = time.monotonic()
                    f.close()
                    waited = time.monotonic() - started
        self.assertLess(waited, 2 * linger,
                        "close() waited %.1f s of the %.1f s of each worker, one after the other"
                        % (waited, workers * linger))


class TestPortsOfTheAsyncClient(Base):
    """What a bridge of the async client does over HTTPS.

    asyncio has no end of the write side under TLS: its TLS transport
    cannot write one, and the transport under it holds records that the
    TLS layer has not given it yet, so an end written there cuts them off.
    So the async client says that the call is not available over HTTPS,
    and it loses no byte. This class is not in CONTRACT: the sync client
    ends the input over HTTPS, and TestPortsOfTheSyncClient proves that.
    """

    client = "async"

    def test_the_end_of_an_input_over_https_says_it_is_not_available(self):
        """It says so, and the bridge goes on as it was.

        A call that did nothing, or that dropped the last bytes of the
        input without a word, would leave the program in the sandbox
        reading a clean end of an input that is not whole.
        """
        port = InTheSandbox(self, _count_this_many_then_answer(20)).port
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.open_port(port) as stream:
                stream.sendall(b"0123456789")
                with self.assertRaises(BoxforkError) as raised:
                    stream.end_input()
                said = str(raised.exception)
                self.assertIn("HTTPS", said)
                self.assertIn("end_input", said)
                # Nothing ended, so the rest of the input still arrives.
                stream.sendall(b"0123456789")
                self.assertEqual(answer_of(self, stream), b"read 20 bytes")

    def test_a_local_half_close_over_https_is_not_passed_on(self):
        """The limit that python-sdk.md states.

        A local client of a forward that ends its input over HTTPS does
        not end the input of the program. The bridge stays open, so no
        byte is lost; a program that answers only at the end of its input
        does not answer such a client.

        The same end over HTTP, which the forward does pass on, is the
        clock of this test. It reached the program in 1.1 ms at the
        slowest of 20 runs on this machine, so the second of silence over
        HTTPS is nearly a thousand times that. A machine too slow for the
        bound fails the half of this test that waits for the end, and not
        the half that waits for silence.
        """
        for url, passed_on in ((None, True), (self.over_https(), False)):
            ended = []
            port = InTheSandbox(self, _notes_the_end_of_its_input(ended)).port
            with self.Sandbox.create(url=url) as sbx:
                with sbx.forward(port) as f:
                    with socket.create_connection(f.address, timeout=30) as sock:
                        sock.sendall(b"0123456789")
                        sock.shutdown(socket.SHUT_WR)
                        for _ in range(50):
                            if ended:
                                break
                            time.sleep(0.02)
                    where = "over HTTPS" if url else "over HTTP"
                    self.assertEqual(bool(ended), passed_on,
                                     "the end of the local client's input %s %s the program"
                                     % (where, "did not reach" if passed_on else "reached"))
                    self.assertIsNone(f.last_error)

    def test_a_bridge_over_https_leaves_nothing_in_the_log_of_asyncio(self):
        """A trainer opens thousands of bridges, one for each step.

        A line in the log for each of them hides whatever else the log is
        for. asyncio writes one when a connection is built in a way it
        does not expect.
        """
        said = []
        handler = logging.Handler()
        handler.emit = said.append
        log = logging.getLogger("asyncio")
        log.addHandler(handler)
        self.addCleanup(log.removeHandler, handler)
        echo = InTheSandbox(self, _echo)
        with self.Sandbox.create(url=self.over_https()) as sbx:
            with sbx.open_port(echo.port) as stream:
                stream.sendall(b"hello")
                self.assertEqual(stream.recv(), b"hello")
        self.assertEqual([r.getMessage() for r in said], [])

    def test_closing_a_bridge_over_https_does_not_wait_for_the_program(self):
        """close() comes back, as the sync client's close does.

        The goodbye of TLS waits for the daemon's own, and the daemon
        sends that only when the program in the sandbox closes its side. A
        program that holds its side open, as a WebSocket does, would hold
        close() for the shutdown timeout of asyncio, which is 30 s.
        """
        release = threading.Event()
        self.addCleanup(release.set)
        quiet = InTheSandbox(self, _holds_its_side_open(release))
        with self.Sandbox.create(url=self.over_https()) as sbx:
            stream = sbx.open_port(quiet.port)
            stream.sendall(b"hello")
            start = time.monotonic()
            stream.close()
            spent = time.monotonic() - start
            self.assertLess(spent, 5.0, "close() waited %.1f s for the program in the sandbox" % spent)


class TestTransport(Base):
    """What goes over the wire, the same for both clients."""

    def test_tls(self):
        import ssl
        cert, key = certificate(FILES)
        tls = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
        tls.load_cert_chain(cert, key)
        trusted, other = Relay(self, tls), Relay(self, tls)
        saved = os.environ.get("SSL_CERT_FILE")
        os.environ["SSL_CERT_FILE"] = cert
        try:
            url = "https://localhost:%d" % trusted.port
            sbx = self.Sandbox.create(url=url)
            self.assertEqual(sbx.run("echo over tls").stdout, "over tls\n")
            self.assertEqual(sbx.run("echo streamed", on_stdout=lambda _t: None).stdout, "streamed\n")
            blob = os.urandom(1 << 20)
            sbx.files.write(path("tls.bin"), blob)
            self.assertEqual(sbx.files.read_bytes(path("tls.bin")), blob)
            self.assertTrue(sbx.kill())
            self.assertGreater(trusted.accepted, 0)
        finally:
            if saved is None:
                os.environ.pop("SSL_CERT_FILE")
            else:
                os.environ["SSL_CERT_FILE"] = saved
        # A certificate that nothing vouches for is refused, and the key is not sent.
        with self.assertRaises(DaemonUnreachable) as raised:
            self.Sandbox.list(url="https://localhost:%d" % other.port)
        self.assertIn("CERTIFICATE_VERIFY_FAILED", str(raised.exception))

    def test_error_answers(self):
        """Each error answer is the same exception from both clients."""
        def answer(code, message):
            return json.dumps({"error": {"code": code, "message": message}}).encode()
        cases = [
            (401, answer("unauthorized", "the key is wrong"), Unauthorized, "unauthorized", "the key is wrong"),
            (404, answer("sandbox_not_found", "no sandbox sbx_1"), NotFound, "sandbox_not_found", "no sandbox sbx_1"),
            (409, answer("gpu_unavailable", "no free GPU"), GPUUnavailable, "gpu_unavailable", "no free GPU"),
            (502, answer("gpu_check_failed", "GPU check failed: it sees no GPU"), GPUCheckFailed, "gpu_check_failed", "GPU check failed: it sees no GPU"),
            (409, answer("sandbox_reset", "it was reset"), boxfork.SandboxReset, "sandbox_reset", "it was reset"),
            (429, answer("limit_reached", "too many"), APIError, "limit_reached", "too many"),
            (500, b"oops", APIError, "http_error", "the daemon answered 500 X"),
            (300, b"", APIError, "http_error", "the daemon answered 300 X"),
        ]
        for status, body, kind, code, message in cases:
            daemon = Listener(self, status, body=body)
            with self.assertRaises(APIError) as raised:
                self.Sandbox.list(url=daemon.url, api_key="abx_some_key_0000000000000")
            e = raised.exception
            self.assertEqual((type(e), e.status, e.code, str(e)), (kind, status, code, message))

    def test_answers_that_break_the_rules_of_http(self):
        """An answer that the daemon would never give is an error of the SDK, the same from both clients."""
        head = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
        cases = [
            (head + b"Content-Length: abc\r\n\r\n{}", "did not answer as the boxfork daemon does"),
            (head + b"Content-Length: -5\r\n\r\n{}", "did not answer as the boxfork daemon does"),
            (head + b"Transfer-Encoding: chunked\r\n\r\n" + b"0" * 70000 + b"2\r\n{}\r\n0\r\n\r\n", "cut short"),
        ]
        for answer, message in cases:
            listener = socket.create_server(("127.0.0.1", 0))
            self.addCleanup(listener.close)

            def serve(listener=listener, answer=answer):
                conn, _addr = listener.accept()
                with conn:
                    conn.recv(65536)
                    conn.sendall(answer)
            threading.Thread(target=serve, daemon=True).start()
            with self.assertRaises(BoxforkError) as raised:
                self.Sandbox.list(url="http://127.0.0.1:%d" % listener.getsockname()[1],
                                  api_key="abx_some_key_0000000000000")
            self.assertEqual(type(raised.exception), BoxforkError, answer[:90])
            self.assertIn(message, str(raised.exception))

    def test_a_daemon_elsewhere_over_tls_is_reached_through_a_tunnel(self):
        """Through a proxy, TLS goes from end to end: the proxy sees where to, never the key."""
        proxy = Listener(self)
        TestTheKeyGoesNowhereElse.proxied(self, proxy)
        with self.assertRaises(DaemonUnreachable):  # the stand-in proxy does not speak TLS
            self.Sandbox.list(url="https://sandboxes.example.com:7443", api_key="abx_some_key_0000000000000")
        self.assertEqual(len(proxy.heard), 1)
        line, sent_key = proxy.heard[0]
        self.assertTrue(line.startswith("CONNECT sandboxes.example.com:7443 HTTP/1."), line)
        self.assertFalse(sent_key)


#: The classes that run against both clients.
CONTRACT = [TestCommands, TestFiles, TestLifecycle, TestReset, TestRunSteps, TestTheKeyGoesNowhereElse,
            TestBytesAndModes, TestPorts, TestTransport]
for _cls in CONTRACT:
    globals()[_cls.__name__ + "Async"] = type(_cls.__name__ + "Async", (_cls,), {"client": "async"})
del _cls  # else the loader finds the last class a second time under this name


if __name__ == "__main__":
    unittest.main()
