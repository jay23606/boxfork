#!/usr/bin/env python3
"""The checks of a port bridge that need the Python SDK, for ports.sh.

    BOXFORK_URL=... BOXFORK_API_KEY=... python3 -I ports_sdk.py <check> <args...>

Each check prints lines of "key=value" that ports.sh reads, and exits 0.
A check that could not run at all prints the reason on the standard error
and exits 1. The checks:

    serve <sandbox> <port>          start the servers of this file in the sandbox
    forward <sandbox> <port>        an HTTP page through Sandbox.forward
    aforward <sandbox> <port>       the same through AsyncSandbox.forward
    websocket <sandbox> <port>      a WebSocket round trip through the bridge
    bytes <sandbox> <port> <bytes>  that many bytes each way, with a checksum
    abytes <sandbox> <port> <bytes> that many bytes up through the async forward
    reset <sandbox> <port>          a program that resets its connection
    listens <sandbox> <port>        a bridge to a port, and the line it answers
    many <sandbox> <port> <count>   that many connections at once
    closed <sandbox> <port>         a port with nothing on it
    refused <sandbox>               a port that no port can be
    gone <sandbox> <port>           a client that goes away
    killed <sandbox> <port>         a kill under open connections
    closes <sandbox> <port>         close() of a forward with a connection open
    acloses <sandbox> <port>        the same through AsyncSandbox.forward
    cutcli <sandbox> <port> <addr>  a kill under a connection of port-forward
    latency <sandbox> <port> <n>    the time of one small request, n times
"""
import base64
import hashlib
import os
import socket
import statistics
import struct
import sys
import time
import urllib.request

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python", "src"))

import asyncio
import boxfork
from boxfork import APIError, AsyncSandbox, BoxforkError, BridgeCut, Sandbox

#: The programs that the checks need in the sandbox. One serves HTTP, the
#: other echoes WebSocket text frames. Both use the standard library only,
#: and both listen on the loopback of the sandbox.
SERVERS = r'''
import base64, hashlib, http.server, socket, struct, sys, threading

PORT = int(sys.argv[1])
GUID = b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class Page(http.server.BaseHTTPRequestHandler):
    # HTTP/1.1, so a client that keeps its connection open sends more than
    # one request on it. The check of the time needs that.
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        body = b"hello from the sandbox"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        """It reads the body and answers its length and its checksum, so a
        test sees that every byte arrived and that every byte came back."""
        left = int(self.headers.get("Content-Length") or 0)
        digest = hashlib.sha256()
        while left:
            piece = self.rfile.read(min(1 << 16, left))
            if not piece:
                break
            left -= len(piece)
            digest.update(piece)
        body = (digest.hexdigest() + "\n").encode() + bytes(
            (i * 7 + 13) % 256 for i in range(int(self.headers.get("X-Answer-Bytes") or 0)))
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def websocket(conn):
    head = b""
    while b"\r\n\r\n" not in head:
        piece = conn.recv(4096)
        if not piece:
            return
        head += piece
    key = b""
    for line in head.split(b"\r\n"):
        if line.lower().startswith(b"sec-websocket-key:"):
            key = line.split(b":", 1)[1].strip()
    accept = base64.b64encode(hashlib.sha1(key + GUID).digest())
    conn.sendall(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n"
                 b"Connection: Upgrade\r\nSec-WebSocket-Accept: " + accept + b"\r\n\r\n")
    while True:
        frame = recv_frame(conn)
        if frame is None:
            return
        opcode, payload = frame
        if opcode == 8:
            conn.sendall(send_frame(8, b""))
            return
        conn.sendall(send_frame(opcode, payload))


def read_exactly(conn, n):
    got = b""
    while len(got) < n:
        piece = conn.recv(n - len(got))
        if not piece:
            return None
        got += piece
    return got


def recv_frame(conn):
    head = read_exactly(conn, 2)
    if head is None:
        return None
    opcode = head[0] & 0x0F
    masked, length = head[1] & 0x80, head[1] & 0x7F
    if length == 126:
        length = struct.unpack("!H", read_exactly(conn, 2))[0]
    elif length == 127:
        length = struct.unpack("!Q", read_exactly(conn, 8))[0]
    mask = read_exactly(conn, 4) if masked else b""
    payload = read_exactly(conn, length) if length else b""
    if payload is None:
        return None
    if masked:
        payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    return opcode, payload


def send_frame(opcode, payload):
    head = bytes([0x80 | opcode])
    if len(payload) < 126:
        head += bytes([len(payload)])
    else:
        head += bytes([126]) + struct.pack("!H", len(payload))
    return head + payload


def serve_websockets(port):
    ln = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    ln.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ln.bind(("127.0.0.1", port))
    ln.listen(64)
    while True:
        conn, _ = ln.accept()
        threading.Thread(target=lambda c=conn: (websocket(c), c.close()), daemon=True).start()


def resets(conn):
    """A program that sends a part of an answer and then resets its
    connection, as a program that crashes with its input unread does.

    The reset waits for one byte from the client: a reset drops what the
    other side did not read yet, so the part must arrive first.
    """
    conn.sendall(b"part of an answer")
    conn.recv(16)
    conn.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    conn.close()


def serve_resets(port):
    ln = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    ln.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ln.bind(("127.0.0.1", port))
    ln.listen(64)
    while True:
        conn, _ = ln.accept()
        threading.Thread(target=lambda c=conn: resets(c), daemon=True).start()


threading.Thread(target=serve_websockets, args=(PORT + 1,), daemon=True).start()
threading.Thread(target=serve_resets, args=(PORT + 2,), daemon=True).start()
http.server.ThreadingHTTPServer.daemon_threads = True
http.server.ThreadingHTTPServer(("127.0.0.1", PORT), Page).serve_forever()
'''

#: The path of the servers inside a sandbox.
SERVERS_PATH = "/tmp/boxfork-ports-servers.py"

#: The bytes that the page of the sandbox answers with.
PAGE = b"hello from the sandbox"


def say(**fields):
    for name, value in fields.items():
        print(f"{name}={value}")


def connect(sandbox_id):
    return Sandbox.connect(sandbox_id)


def shape(size):
    """The bytes that a check sends, and that the page answers with."""
    return bytes((i * 7 + 13) % 256 for i in range(size))


def wait_for_port(sbx, port, seconds=60.0):
    """Wait until the port answers in the sandbox, as a user waits for a
    program to start. It uses the bridge itself, which is the one way in.

    The last failure is kept, so a port that never answers says why.
    """
    until = time.monotonic() + seconds
    why = "it answered no bytes"
    while True:
        try:
            with sbx.open_port(port) as stream:
                stream.sendall(b"GET / HTTP/1.0\r\n\r\n")
                stream.end_input()
                if stream.recv():
                    return
        except (APIError, OSError) as e:
            why = f"{type(e).__name__}: {e}"
        if time.monotonic() > until:
            raise SystemExit(f"nothing answers on port {port} of {sbx.id} after {seconds}s ({why}); "
                             f"the log of the servers is in /tmp/boxfork-ports.log of that sandbox")
        time.sleep(0.2)


# ---- the checks ----

def check_serve(sandbox_id, port):
    """Put the servers in the sandbox and start them."""
    port = int(port)
    sbx = connect(sandbox_id)
    sbx.files.write(SERVERS_PATH, SERVERS)
    sbx.run(f"nohup python3 {SERVERS_PATH} {port} >/tmp/boxfork-ports.log 2>&1 &")
    wait_for_port(sbx, port)
    say(serving="yes", http=port, websocket=port + 1, resets=port + 2)


def check_forward(sandbox_id, port):
    """A page of the sandbox through a local port, as a browser reads one."""
    sbx = connect(sandbox_id)
    with sbx.forward(int(port)) as ports:
        host, local = ports.address
        with urllib.request.urlopen(ports.url + "/page", timeout=60) as answer:
            body = answer.read()
            say(url=ports.url, host=host, status=answer.status, body=body.decode())
        # A second request opens a bridge of its own.
        with urllib.request.urlopen(ports.url + "/again", timeout=60) as answer:
            say(second=answer.read().decode())
        say(local_port=local, last_error=ports.last_error)
    # The listener is gone with the block.
    try:
        socket.create_connection((host, local), timeout=5).close()
        say(after="open")
    except OSError:
        say(after="closed")


def check_aforward(sandbox_id, port):
    """The same through the async client."""
    async def run():
        sbx = await AsyncSandbox.connect(sandbox_id)
        async with sbx.forward(int(port)) as ports:
            reader, writer = (await sbx.open_port(int(port))).raw
            writer.write(b"GET /async HTTP/1.0\r\n\r\n")
            await writer.drain()
            answer = b""
            while True:
                piece = await reader.read(1 << 16)
                if not piece:
                    break
                answer += piece
            writer.close()
            say(url=ports.url, body=b"hello from the sandbox" in answer,
                status=answer.split(b"\r\n", 1)[0].decode())
    asyncio.run(run())


def check_websocket(sandbox_id, port):
    """A WebSocket round trip through the bridge, which is what OpenEnv uses."""
    sbx = connect(sandbox_id)
    key = base64.b64encode(os.urandom(16))
    with sbx.open_port(int(port)) as stream:
        stream.sendall(b"GET /ws HTTP/1.1\r\nHost: sandbox\r\nUpgrade: websocket\r\n"
                       b"Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\n"
                       b"Sec-WebSocket-Key: " + key + b"\r\n\r\n")
        head = b""
        while b"\r\n\r\n" not in head:
            piece = stream.recv()
            if not piece:
                raise SystemExit("the WebSocket server closed before it answered")
            head += piece
        want = base64.b64encode(hashlib.sha1(key + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest())
        say(upgraded=head.split(b"\r\n", 1)[0].decode(), accept=(want in head))
        rest = head.split(b"\r\n\r\n", 1)[1]
        mask = os.urandom(4)
        text = b"ping over a websocket"
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(text))
        stream.sendall(bytes([0x81, 0x80 | len(text)]) + mask + masked)
        while len(rest) < 2 + len(text):
            piece = stream.recv()
            if not piece:
                raise SystemExit("the WebSocket server closed before it echoed")
            rest += piece
        say(opcode=rest[0] & 0x0F, echo=rest[2:2 + len(text)].decode())


def check_bytes(sandbox_id, port, size):
    """So many bytes each way, with a checksum of each direction."""
    size = int(size)
    sbx = connect(sandbox_id)
    sent = shape(size)
    with sbx.open_port(int(port)) as stream:
        stream.sendall(b"POST /bytes HTTP/1.1\r\nHost: sandbox\r\nConnection: close\r\n"
                       b"X-Answer-Bytes: " + str(size).encode() + b"\r\n"
                       b"Content-Length: " + str(size).encode() + b"\r\n\r\n")
        stream.sendall(sent)
        stream.end_input()
        answer = b""
        while True:
            piece = stream.recv()
            if not piece:
                break
            answer += piece
    body = answer.split(b"\r\n\r\n", 1)[1]
    digest, _, down = body.partition(b"\n")
    say(up=digest.decode(), up_want=hashlib.sha256(sent).hexdigest(),
        down=hashlib.sha256(down).hexdigest(), down_want=hashlib.sha256(sent).hexdigest(),
        down_bytes=len(down))


def check_abytes(sandbox_id, port, size):
    """So many bytes up through a local port of the async forward.

    The checksum of what the program read is the proof: a bridge that
    dropped one byte of a large input answers another checksum. The local
    client runs in a thread of its own, because a blocking read on the
    thread of the event loop stops the forward itself.
    """
    size = int(size)
    sent = shape(size)

    def upload(address):
        sock = socket.create_connection(address, timeout=120)
        try:
            sock.settimeout(120)
            sock.sendall(b"POST /bytes HTTP/1.1\r\nHost: sandbox\r\nConnection: close\r\n"
                         b"Content-Length: " + str(size).encode() + b"\r\n\r\n")
            sock.sendall(sent)
            answer = b""
            while True:
                piece = sock.recv(1 << 16)
                if not piece:
                    break
                answer += piece
            return answer
        finally:
            sock.close()

    async def run():
        sbx = await AsyncSandbox.connect(sandbox_id)
        async with sbx.forward(int(port)) as ports:
            answer = await asyncio.to_thread(upload, ports.address)
            body = answer.split(b"\r\n\r\n", 1)[-1]
            say(up=body.partition(b"\n")[0].decode() or "nothing",
                up_want=hashlib.sha256(sent).hexdigest(), up_bytes=size,
                last_error=ports.last_error)
    asyncio.run(run())


def check_reset(sandbox_id, port):
    """A program in the sandbox that resets its connection.

    The program did not close its side, so the answer is not whole: both
    clients must read the cut and not the end of the stream. Over a
    connection of its own a client of such a program reads a reset.
    """
    part = b"part of an answer"
    sbx = connect(sandbox_id)
    with sbx.open_port(int(port)) as stream:
        got = b""
        while len(got) < len(part):
            piece = stream.recv()
            if not piece:
                break
            got += piece
        say(part="yes" if got == part else "no")
        stream.sendall(b"g")
        try:
            while stream.recv():
                pass
            say(end="the end of the stream")
        except BridgeCut:
            say(end="a cut")
        except OSError as e:
            say(end="%s: %s" % (type(e).__name__, e))

    async def run():
        asbx = await AsyncSandbox.connect(sandbox_id)
        async with await asbx.open_port(int(port)) as astream:
            got = b""
            while len(got) < len(part):
                piece = await astream.recv()
                if not piece:
                    break
                got += piece
            say(apart="yes" if got == part else "no")
            await astream.sendall(b"g")
            try:
                while await astream.recv():
                    pass
                say(aend="the end of the stream")
            except BridgeCut:
                say(aend="a cut")
            except OSError as e:
                say(aend="%s: %s" % (type(e).__name__, e))
    asyncio.run(run())


def check_listens(sandbox_id, port):
    """A bridge to a port, and the first line of what the program answers.

    It is what a user does right after a wait for a port: the proof of the
    wait is that the first connection after it gets an answer.
    """
    sbx = connect(sandbox_id)
    with sbx.open_port(int(port)) as stream:
        stream.sendall(b"GET / HTTP/1.0\r\n\r\n")
        stream.end_input()
        answer = b""
        while b"\r\n" not in answer:
            piece = stream.recv()
            if not piece:
                break
            answer += piece
    say(line=answer.split(b"\r\n", 1)[0].decode() or "nothing")


def check_many(sandbox_id, port, count):
    """So many connections to one sandbox at the same time."""
    count = int(count)
    sbx = connect(sandbox_id)
    streams, failed = [], []
    for _ in range(count):
        try:
            streams.append(sbx.open_port(int(port)))
        except (APIError, BoxforkError, OSError) as e:
            failed.append(str(e))
    try:
        for stream in streams:
            stream.sendall(b"GET /many HTTP/1.1\r\nHost: sandbox\r\nConnection: close\r\n\r\n")
        answered = 0
        for stream in streams:
            answer = b""
            while PAGE not in answer:
                piece = stream.recv()
                if not piece:
                    break
                answer += piece
            answered += PAGE in answer
    finally:
        for stream in streams:
            stream.close()
    say(opened=len(streams), answered=answered, failed=len(failed), why=(failed or [""])[0])


def check_closed(sandbox_id, port):
    """A port that nothing listens on: the error says so and says what to do."""
    sbx = connect(sandbox_id)
    try:
        sbx.open_port(int(port)).close()
        say(code="none", message="the bridge opened")
    except APIError as e:
        say(code=e.code, message=str(e).replace("\n", " "))


def check_refused(sandbox_id):
    """A value that no port can be: the SDK refuses it before any request."""
    sbx = connect(sandbox_id)
    for port in (0, -1, 65536):
        try:
            sbx.open_port(port).close()
            say(**{f"port{port}": "opened"})
        except BoxforkError as e:
            say(**{f"port{port}": "refused"}, **{f"why{port}": str(e).replace("\n", " ")})


def check_gone(sandbox_id, port):
    """A client that goes away. The program in the sandbox reads the end of
    its input, ends its side, and the helper of the bridge leaves."""
    sbx = connect(sandbox_id)
    stream = sbx.open_port(int(port))
    stream.sendall(b"GET /gone HTTP/1.1\r\nHost: sandbox\r\nConnection: close\r\n\r\n")
    stream.close()
    say(closed="yes")


def check_killed(sandbox_id, port):
    """A kill under open connections ends each of them."""
    sbx = connect(sandbox_id)
    streams = [sbx.open_port(int(port)) for _ in range(3)]
    for stream in streams:
        stream.sendall(b"GET /alive HTTP/1.1\r\nHost: sandbox\r\nConnection: keep-alive\r\n\r\n")
    alive = 0
    for stream in streams:
        answer = b""
        while PAGE not in answer:
            piece = stream.recv()
            if not piece:
                break
            answer += piece
        alive += PAGE in answer
    say(alive=alive)
    sbx.kill()
    # A kill is not the end of the stream of the program: the daemon
    # resets the connection, and the SDK raises BridgeCut for it. A client
    # that read a part of an answer must not read it as the whole of one.
    cut, clean, other = 0, 0, ""
    for stream in streams:
        try:
            stream.raw.settimeout(30)
            clean += stream.recv() == b""
        except BridgeCut:
            cut += 1
        except OSError as e:
            # A reset that the SDK did not name as one. The check says so.
            other = "%s: %s" % (type(e).__name__, e)
        stream.close()
    say(cut=cut, clean=clean, of=len(streams), other=other)


def ask_page(sock):
    """Ask a local connection of a forward for the page and read it. The
    connection stays open: the client says that it keeps it alive."""
    sock.sendall(b"GET /alive HTTP/1.1\r\nHost: sandbox\r\nConnection: keep-alive\r\n\r\n")
    answer = b""
    while PAGE not in answer:
        piece = sock.recv(1 << 16)
        if not piece:
            break
        answer += piece
    return answer


def check_closes(sandbox_id, port):
    """close() of a forward ends the connections that are open.

    On Linux a close of a socket does not wake a read of it in another
    thread, so this is where a forward left its connections open."""
    sbx = connect(sandbox_id)
    ports = sbx.forward(int(port))
    sock = socket.create_connection(ports.address, timeout=30)
    sock.settimeout(30)
    say(answered="yes" if PAGE in ask_page(sock) else "no")
    started = time.monotonic()
    ports.close()
    say(closed_in="%.1f" % (time.monotonic() - started))
    say(end=end_of(sock))
    sock.close()


def check_acloses(sandbox_id, port):
    """The same through the async client, where the end of the block must
    come back with a connection of a local client still open.

    The reads of the local client run in a thread of their own: a read on
    the thread of the event loop stops the forward itself."""
    async def run():
        sbx = await AsyncSandbox.connect(sandbox_id)
        ports = await sbx.forward(int(port))
        sock = socket.create_connection(ports.address, timeout=30)
        sock.settimeout(30)
        answer = await asyncio.to_thread(ask_page, sock)
        say(answered="yes" if PAGE in answer else "no")
        started = time.monotonic()
        await asyncio.wait_for(ports.close(), 30)
        say(closed_in="%.1f" % (time.monotonic() - started))
        say(end=await asyncio.to_thread(end_of, sock))
        sock.close()
    asyncio.run(run())


def check_cutcli(sandbox_id, port, address):
    """A kill under an open connection of "boxfork port-forward" reaches
    the local client as a reset, and not as the end of its stream."""
    host, _, local = address.rpartition(":")
    sock = socket.create_connection((host, int(local)), timeout=30)
    sock.settimeout(30)
    say(answered="yes" if PAGE in ask_page(sock) else "no")
    connect(sandbox_id).kill()
    say(end=end_of(sock))
    sock.close()


def end_of(sock):
    """How a local connection ended: a reset, the end of the stream, or
    nothing at all."""
    try:
        while True:
            if not sock.recv(1 << 16):
                return "the end of the stream"
    except ConnectionResetError:
        return "a reset"
    except socket.timeout:
        return "open"
    except OSError as e:
        return type(e).__name__


#: The same two loops, run inside the sandbox against its own loopback.
#: Its numbers are the baseline: what is left when the bridge is taken
#: away. Without them, the time of the bridge measures the program in the
#: sandbox as much as the bridge.
INSIDE = r'''
import socket, statistics, sys, time

PORT, COUNT = int(sys.argv[1]), int(sys.argv[2])
ASK = b"GET /small HTTP/1.1\r\nHost: sandbox\r\nConnection: keep-alive\r\n\r\n"
PAGE = b"hello from the sandbox"


def read_page(sock):
    answer = b""
    while PAGE not in answer:
        piece = sock.recv(1 << 16)
        if not piece:
            raise SystemExit("the page ended before its body")
        answer += piece


kept = []
with socket.create_connection(("127.0.0.1", PORT)) as sock:
    for _ in range(COUNT):
        start = time.monotonic()
        sock.sendall(ASK)
        read_page(sock)
        kept.append((time.monotonic() - start) * 1000)
fresh = []
for _ in range(COUNT):
    start = time.monotonic()
    with socket.create_connection(("127.0.0.1", PORT)) as sock:
        sock.sendall(b"GET /small HTTP/1.1\r\nHost: sandbox\r\nConnection: close\r\n\r\n")
        read_page(sock)
    fresh.append((time.monotonic() - start) * 1000)
print("inside_kept_median_ms=%.2f" % statistics.median(kept))
print("inside_new_median_ms=%.2f" % statistics.median(fresh))
'''

#: The path of that program inside a sandbox.
INSIDE_PATH = "/tmp/boxfork-ports-inside.py"


def check_latency(sandbox_id, port, count):
    """The time of one small request and its answer through the bridge, two
    ways: a new bridge for each request, and one bridge for all of them.

    It also runs the same two loops inside the sandbox, so that the cost of
    the bridge is the difference and not the whole number. A program that
    answers slowly on its own loopback would otherwise look like a slow
    bridge.
    """
    count = int(count)
    sbx = connect(sandbox_id)
    ask = b"GET /small HTTP/1.1\r\nHost: sandbox\r\nConnection: keep-alive\r\n\r\n"

    def read_page(stream):
        answer = b""
        while PAGE not in answer:
            piece = stream.recv()
            if not piece:
                raise SystemExit("the page ended before its body")
            answer += piece

    fresh = []
    for _ in range(count):
        start = time.monotonic()
        with sbx.open_port(int(port)) as stream:
            stream.sendall(ask)
            read_page(stream)
        fresh.append((time.monotonic() - start) * 1000)
    kept = []
    with sbx.open_port(int(port)) as stream:
        for _ in range(count):
            start = time.monotonic()
            stream.sendall(ask)
            read_page(stream)
            kept.append((time.monotonic() - start) * 1000)
    say(count=count,
        new_median_ms=round(statistics.median(fresh), 2),
        new_p90_ms=round(sorted(fresh)[int(count * 0.9) - 1], 2),
        kept_median_ms=round(statistics.median(kept), 2),
        kept_p90_ms=round(sorted(kept)[int(count * 0.9) - 1], 2))
    # And the baseline, in the sandbox itself.
    sbx.files.write(INSIDE_PATH, INSIDE)
    inside = sbx.run(f"python3 {INSIDE_PATH} {port} {count}")
    if inside.exit_code != 0:
        raise SystemExit(f"the baseline in the sandbox failed: {inside.stderr.strip()}")
    print(inside.stdout.strip())


CHECKS = {
    "serve": check_serve, "forward": check_forward, "aforward": check_aforward,
    "websocket": check_websocket, "bytes": check_bytes, "abytes": check_abytes,
    "many": check_many, "closed": check_closed, "refused": check_refused,
    "gone": check_gone, "killed": check_killed, "closes": check_closes,
    "acloses": check_acloses, "cutcli": check_cutcli, "reset": check_reset,
    "listens": check_listens, "latency": check_latency,
}


def main(argv):
    if not argv or argv[0] not in CHECKS:
        print(__doc__, file=sys.stderr)
        return 2
    say(sdk=boxfork.__version__)
    CHECKS[argv[0]](*argv[1:])
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
