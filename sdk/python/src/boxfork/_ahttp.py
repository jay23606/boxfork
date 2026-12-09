"""The connection to a daemon, for the async client. asyncio and the standard library only.

An HTTP/1.1 client of what the daemon's API needs: a request with a JSON or
a raw body, an answer framed by its length, in chunks or by the end of the
connection, TLS, and an HTTP proxy for a daemon elsewhere. It keeps the
rules of the sync client in :mod:`._http`: no redirect is followed, and a
daemon on this machine is never reached through a proxy.

Connections to one address are shared by every call made on one event loop.
At most ``BOXFORK_MAX_CONNECTIONS`` (100 unless set) are open at once; a call
beyond that waits for one to come free. A call made in a callback of a
streamed run takes its connection from a limit of its own, one level deeper:
the streamed run holds a connection until its callback returns, and streamed
runs that hold every connection of their level must not wait for their own
callbacks. A connection is used again by the next call, and closed once no
call is under way, so that there is nothing to close by hand.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import contextvars
import http.client
import json
import os
import socket
import urllib.parse
import urllib.request
import weakref
from typing import Any, Dict, Iterable, Iterator, List, Mapping, NamedTuple, Optional, Tuple, Union

from ._api import (REDIRECTS, Request, api_error, content_length, cut_answer, head_read, not_the_daemon, parse_head,
                   port_opened, port_path, ports_need_no_proxy, redirect_refused, unreachable_message, upgrade_head)
from ._http import is_local, settings, tls_context
from .errors import BoxforkError, DaemonUnreachable

#: How many connections to one address one event loop keeps open at most.
DEFAULT_MAX_CONNECTIONS = 100

_PIECE = 1 << 16


class Cut(Exception):
    """The answer ended before its body did."""


#: How many callbacks of streamed runs the running task is inside of.
_level: "contextvars.ContextVar[int]" = contextvars.ContextVar("boxfork_level", default=0)


@contextlib.contextmanager
def callback() -> Iterator[None]:
    """Around a callback of a streamed run: the calls it makes take their
    connections from the next level, never from the one the run holds."""
    token = _level.set(_level.get() + 1)
    try:
        yield
    finally:
        _level.reset(token)


def _max_connections() -> int:
    raw = os.environ.get("BOXFORK_MAX_CONNECTIONS", "")
    if not raw:
        return DEFAULT_MAX_CONNECTIONS
    try:
        n = int(raw)
    except ValueError:
        n = 0
    if n < 1:
        raise BoxforkError(f"BOXFORK_MAX_CONNECTIONS is {raw!r}; it must be a whole number of 1 or more")
    return n


class _Origin(NamedTuple):
    scheme: str
    host: str
    port: int
    #: The proxy to go through, as "host:port", or "".
    proxy: str
    #: The Proxy-Authorization header for it, or "".
    proxy_auth: str


def _origin(url: str) -> _Origin:
    parts = urllib.parse.urlsplit(url)
    port = parts.port or (443 if parts.scheme == "https" else 80)
    proxy, auth = "", ""
    # As urllib does it for the sync client, from the environment; never for
    # a daemon on this machine.
    if not is_local(url) and not urllib.request.proxy_bypass(parts.netloc):
        given = urllib.request.getproxies().get(parts.scheme, "")
        if given:
            p = urllib.parse.urlsplit(given if "://" in given else "http://" + given)
            proxy = f"{p.hostname}:{p.port or 80}"
            if p.username:
                user = urllib.parse.unquote(p.username) + ":" + urllib.parse.unquote(p.password or "")
                auth = "Basic " + base64.b64encode(user.encode()).decode("ascii")
    return _Origin(parts.scheme, parts.hostname or "", port, proxy, auth)


class _Link:
    """One open connection."""

    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
        self.reader, self.writer = reader, writer

    def usable(self) -> bool:
        return not self.reader.at_eof() and not self.writer.is_closing()

    def abort(self) -> None:
        self.writer.transport.abort()


class _Pool:
    """The connections of one event loop to one address, while calls to it are under way.

    It is dropped once none is: it holds the loop, and a pool kept for a
    loop that ended would keep that loop, and its connections, for ever.
    """

    def __init__(self, loop: asyncio.AbstractEventLoop, origin: _Origin, limit: int):
        self._loop, self.origin, self._limit = loop, origin, limit
        # The connections each level may hold; see callback().
        self._slots: Dict[int, asyncio.Semaphore] = {}
        self._idle: List[_Link] = []
        # Calls that hold a connection or wait for one.
        self._users = 0
        self._tls = tls_context() if origin.scheme == "https" else None

    async def get(self, level: int) -> _Link:
        self._users += 1
        try:
            await self._slots.setdefault(level, asyncio.Semaphore(self._limit)).acquire()
        except BaseException:
            self._users -= 1
            self._loop.call_soon(self._close_idle)
            raise
        try:
            while self._idle:
                link = self._idle.pop()
                if link.usable():
                    return link
                link.abort()
            return await self._connect()
        except BaseException:
            self.put(None, level)
            raise

    def put(self, link: Optional[_Link], level: int) -> None:
        """Give back a connection's slot, and the connection itself if it can be used again."""
        self._users -= 1
        if link is not None:
            self._idle.append(link)
        self._slots[level].release()
        # Not at once: the call that gave it back often makes its next
        # request straight away, and that one uses the same connection.
        self._loop.call_soon(self._close_idle)

    def _close_idle(self) -> None:
        if self._users == 0:
            # Nothing under way: nothing to keep a connection open for.
            for link in self._idle:
                link.abort()
            self._idle.clear()
            by_origin = _pools.get(self._loop, {})
            if by_origin.get(self.origin) is self:
                del by_origin[self.origin]
                if not by_origin:
                    del _pools[self._loop]

    async def _connect(self) -> _Link:
        o = self.origin
        if not o.proxy:
            return _Link(*await asyncio.open_connection(o.host, o.port, ssl=self._tls))
        host, port = o.proxy.rsplit(":", 1)
        if o.scheme == "http":
            return _Link(*await asyncio.open_connection(host, int(port)))
        sock = await self._tunnel(host, int(port))
        try:
            return _Link(*await asyncio.open_connection(sock=sock, ssl=self._tls, server_hostname=o.host))
        except BaseException:
            sock.close()
            raise

    async def _tunnel(self, host: str, port: int) -> socket.socket:
        """A connection through the proxy to the daemon, for TLS from end to end."""
        loop = asyncio.get_running_loop()
        o = self.origin
        failure: Optional[OSError] = None
        for family, kind, proto, _name, address in await loop.getaddrinfo(host, port, type=socket.SOCK_STREAM):
            sock = socket.socket(family, kind, proto)
            sock.setblocking(False)
            try:
                await loop.sock_connect(sock, address)
                ask = f"CONNECT {o.host}:{o.port} HTTP/1.1\r\nHost: {o.host}:{o.port}\r\n"
                if o.proxy_auth:
                    ask += f"Proxy-Authorization: {o.proxy_auth}\r\n"
                await loop.sock_sendall(sock, (ask + "\r\n").encode("latin-1"))
                head = b""
                while b"\r\n\r\n" not in head:
                    piece = await loop.sock_recv(sock, 4096)
                    if not piece or len(head) > _PIECE:
                        raise OSError(f"the proxy {host}:{port} ended the connection")
                    head += piece
                status = head.split(b"\r\n", 1)[0]
                if status.split(None, 2)[1:2] != [b"200"]:
                    raise OSError(f"the proxy {host}:{port} refused the tunnel: {status.decode('latin-1')}")
                return sock
            except OSError as e:
                sock.close()
                failure = e
            except BaseException:
                sock.close()
                raise
        raise failure or OSError(f"no address for the proxy {host}:{port}")


_pools: "weakref.WeakKeyDictionary[asyncio.AbstractEventLoop, Dict[_Origin, _Pool]]" = weakref.WeakKeyDictionary()


def _pool(origin: _Origin) -> _Pool:
    loop = asyncio.get_running_loop()
    by_origin = _pools.setdefault(loop, {})
    pool = by_origin.get(origin)
    if pool is None:
        pool = by_origin[origin] = _Pool(loop, origin, _max_connections())
    return pool


class Response:
    """An answer whose status and headers arrived; its body is read with :meth:`read` or :meth:`readline`."""

    def __init__(self, reader: asyncio.StreamReader, status: int, reason: str, version: str,
                 headers: http.client.HTTPMessage, method: str, length: Optional[int]):
        self._r = reader
        self.status, self.reason, self.headers = status, reason, headers
        self._buf = bytearray()
        self._left = 0
        self._done = False
        connection = (headers.get("Connection") or "").lower()
        self.keep = version == "HTTP/1.1" and "close" not in connection
        if method == "HEAD" or status in (204, 304) or 100 <= status < 200:
            self._mode, self._done = "none", True
        elif "chunked" in (headers.get("Transfer-Encoding") or "").lower():
            self._mode = "chunked"
        elif length is not None:
            self._mode, self._left = "length", length
            self._done = self._left == 0
        else:
            self._mode, self.keep = "close", False

    @property
    def done(self) -> bool:
        return self._done and not self._buf

    async def _piece(self) -> bytes:
        """The next bytes of the body, b"" at its end."""
        try:
            return await self._next()
        except (OSError, asyncio.IncompleteReadError, asyncio.LimitOverrunError, ValueError) as e:
            raise Cut(str(e) or type(e).__name__) from None

    async def _next(self) -> bytes:
        if self._done:
            return b""
        if self._mode == "close":
            data = await self._r.read(_PIECE)
            self._done = not data
            return data
        if self._mode == "chunked" and self._left == 0:
            line = await self._r.readuntil(b"\n")
            self._left = int(line.split(b";", 1)[0].strip(), 16)
            if self._left == 0:
                line = await self._r.readuntil(b"\n")
                while line not in (b"\r\n", b"\n"):  # trailers, which the daemon does not send
                    line = await self._r.readuntil(b"\n")
                self._done = True
                return b""
        data = await self._r.read(min(_PIECE, self._left))
        if not data:
            raise Cut("the connection ended")
        self._left -= len(data)
        if self._left == 0:
            if self._mode == "chunked":
                await self._r.readexactly(2)
            else:
                self._done = True
        return data

    async def read(self, n: int = -1) -> bytes:
        """Up to ``n`` bytes of the body, or all of the rest with -1; b"" at its end."""
        while (n < 0 or len(self._buf) < n) and not self._done:
            piece = await self._piece()
            if not piece:
                break
            self._buf += piece
        if n < 0 or n >= len(self._buf):
            data, self._buf = bytes(self._buf), bytearray()
        else:
            data, self._buf = bytes(self._buf[:n]), self._buf[n:]
        return data

    async def readline(self) -> bytes:
        """The next line of the body with its b"\\n", or what is left at its end."""
        while True:
            i = self._buf.find(b"\n")
            if i >= 0:
                line, self._buf = bytes(self._buf[:i + 1]), self._buf[i + 1:]
                return line
            piece = await self._piece()
            if not piece:
                line, self._buf = bytes(self._buf), bytearray()
                return line
            self._buf += piece


class _Exchange:
    """One request and its answer, as an ``async with`` block. Its
    connection is used again only if the answer was read to its end."""

    def __init__(self, conn: "AsyncConnection", method: str, target: str, body: Union[None, bytes, Iterable[bytes]],
                 headers: Dict[str, str], length: Optional[int]):
        self._conn, self._method, self._target = conn, method, target
        self._body, self._headers, self._length = body, headers, length
        self._level = 0
        self._pool: Optional[_Pool] = None
        self._link: Optional[_Link] = None
        self._res: Optional[Response] = None

    async def __aenter__(self) -> Response:
        self._pool = _pool(self._conn.origin)
        self._level = _level.get()
        try:
            self._link = await self._pool.get(self._level)
        except (OSError, asyncio.TimeoutError) as e:  # not an OSError before Python 3.11
            raise DaemonUnreachable(unreachable_message(self._conn.url, e)) from None
        try:
            res = await self._send()
        except BaseException:
            self._release(False)
            raise
        if 200 <= res.status < 300:
            self._res = res
            return res
        try:
            if res.status in REDIRECTS:
                raise redirect_refused(res.status, self._conn.url, res.headers.get("Location", ""))
            try:
                raw = await res.read(1 << 20)
            except Cut:
                raw = b""
            raise api_error(res.status, res.reason, raw)
        finally:
            self._release(res.done and res.keep)

    async def __aexit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        res = self._res
        self._release(exc_type is None and res is not None and res.done and res.keep)

    def _release(self, reuse: bool) -> None:
        link, self._link = self._link, None
        if link is None:
            return
        if not reuse:
            link.abort()
        assert self._pool is not None
        self._pool.put(link if reuse else None, self._level)

    async def _send(self) -> Response:
        assert self._link is not None
        r, w = self._link.reader, self._link.writer
        o = self._conn.origin
        lines = [f"{self._method} {self._target} HTTP/1.1", f"Host: {self._conn.host_header}"]
        if o.proxy and o.scheme == "http" and o.proxy_auth:
            lines.append(f"Proxy-Authorization: {o.proxy_auth}")
        lines += [f"{k}: {v}" for k, v in self._headers.items()]
        body = self._body
        if isinstance(body, (bytes, bytearray, memoryview)):
            lines.append(f"Content-Length: {len(body)}")
        elif body is not None:
            lines.append(f"Content-Length: {self._length}")
        try:
            w.write(("\r\n".join(lines) + "\r\n\r\n").encode("latin-1"))
            if isinstance(body, (bytes, bytearray, memoryview)):
                w.write(body)
            elif body is not None:
                # Pieces of a local file, read here one at a time.
                for piece in body:
                    w.write(piece)
                    await w.drain()
            await w.drain()
            while True:  # past any 1xx answer
                status_line = await r.readuntil(b"\n")
                parts = status_line.decode("latin-1").rstrip("\r\n").split(None, 2)
                if len(parts) < 2 or not parts[0].startswith("HTTP/") or not parts[1].isdigit():
                    raise not_the_daemon(self._conn.url, repr(status_line[:80]))
                headers = http.client.HTTPMessage()
                line = await r.readuntil(b"\n")
                while line not in (b"\r\n", b"\n"):
                    name, _, value = line.decode("latin-1").partition(":")
                    headers[name.strip()] = value.strip()
                    line = await r.readuntil(b"\n")
                status = int(parts[1])
                if not 100 <= status < 200:
                    return Response(r, status, parts[2] if len(parts) > 2 else "", parts[0], headers, self._method,
                                    content_length(self._conn.url, headers.get("Content-Length")))
        except (OSError, asyncio.IncompleteReadError, asyncio.LimitOverrunError) as e:
            raise DaemonUnreachable(unreachable_message(self._conn.url, e)) from None


class AsyncConnection:
    """Where a daemon is and the key to it, as :class:`._http.Connection`, for asyncio."""

    def __init__(self, url: Optional[str] = None, api_key: Optional[str] = None):
        self.url, self.api_key = settings(url, api_key)
        self.origin = _origin(self.url)
        parts = urllib.parse.urlsplit(self.url)
        self._prefix = parts.path
        default = 443 if parts.scheme == "https" else 80
        host = f"[{self.origin.host}]" if ":" in self.origin.host else self.origin.host
        self.host_header = host if self.origin.port == default else f"{host}:{self.origin.port}"

    def open(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
             body: Union[None, bytes, Iterable[bytes]] = None, json_body: Any = None,
             length: Optional[int] = None) -> _Exchange:
        """Send a request; ``async with`` it for the answer. A status other than 2xx raises.
        A body of pieces needs its ``length``."""
        target = self._prefix + path
        if query:
            target += "?" + urllib.parse.urlencode(query)
        if self.origin.proxy and self.origin.scheme == "http":
            target = self.url[:len(self.url) - len(self._prefix)] + target
        headers = {"Authorization": "Bearer " + self.api_key, "User-Agent": "boxfork-python",
                   "Accept-Encoding": "identity"}
        if json_body is not None:
            body = json.dumps(json_body).encode()
            headers["Content-Type"] = "application/json"
        elif body is not None:
            headers["Content-Type"] = "application/octet-stream"
        return _Exchange(self, method, target, body, headers, length)

    async def call(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
                   json_body: Any = None) -> Any:
        """Send a request and return its JSON answer, or None if it has none."""
        async with self.open(method, path, query=query, json_body=json_body) as res:
            try:
                raw = await res.read()
            except Cut as e:
                raise cut_answer(self.url, e) from None
        return json.loads(raw) if raw.strip() else None

    async def send(self, req: Request) -> Any:
        """Send a request of :mod:`._api` and return its JSON answer."""
        return await self.call(req.method, req.path, query=req.query, json_body=req.json_body)


    async def open_port(self, sandbox_id: str, port: int) -> "PortChannel":
        """A connected stream to a port of a sandbox, through the daemon.

        The answer of the daemon is read here, so a port that nothing
        listens on raises before any stream comes back. The bridge takes no
        connection of the shared set: it lasts as long as its client needs
        the port, and a connection of the set that it held would be a
        connection no other call of this client can have.
        """
        ports_need_no_proxy(self.url)
        o = self.origin
        try:
            reader, writer, transport = await _port_connection(
                o.host, o.port, tls_context() if o.scheme == "https" else None)
        except (OSError, asyncio.TimeoutError) as e:  # not an OSError before Python 3.11
            raise DaemonUnreachable(unreachable_message(self.url, e)) from None
        try:
            writer.write(upgrade_head(self._prefix + port_path(sandbox_id, port), self.host_header, self.api_key))
            await writer.drain()
            # The head is read one byte at a time, so that nothing of the
            # stream that follows it is read: the bytes after it are the
            # bytes of the port.
            raw = b""
            while not head_read(raw):
                raw += await reader.readexactly(1)
            status, reason, headers, length = parse_head(self.url, raw)
            body = b""
            if status != 101:
                body = await reader.read(min(length, 1 << 20) if length is not None else 1 << 20)
        except (OSError, asyncio.IncompleteReadError) as e:
            writer.close()
            raise DaemonUnreachable(unreachable_message(self.url, e)) from None
        except BaseException:
            writer.close()
            raise
        try:
            port_opened(self.url, status, reason, headers, body)
        except BaseException:
            writer.close()
            raise
        return PortChannel(reader, writer, transport)


class PortChannel(NamedTuple):
    """An open port bridge: what to read, what to write, and what ends the
    write side of it."""
    reader: asyncio.StreamReader
    writer: asyncio.StreamWriter
    transport: "PortTransport"


class PortTransport:
    """The transport of a port bridge: a transport of asyncio with an end of
    the write side, which the TLS transport of asyncio has not.

    A bridge says that the input of the program in the sandbox ended by
    ending the write side of its connection, and over HTTPS that end goes
    under TLS, as the Go client's does. asyncio gives no way to do it:

    - Its TLS transport cannot write an end of stream at all
      (``write_eof`` raises ``NotImplementedError`` there).
    - The socket under that transport must not be shut down by hand,
      because the TLS transport reports none of what the transport under it
      still has to send: the shutdown would cut those bytes off, and the
      write of them would then fail.
    - The transport that holds the socket does know, and its ``write_eof``
      ends the write side once what is buffered has left. But asyncio then
      writes the goodbye of TLS through that write side when the daemon
      ends its own, takes the failed write for a fatal error of the
      protocol, and gives that error to the reader of the stream in place
      of the end of the stream.

    So this stands between the two. :meth:`end_input` ends the write side
    of the transport that holds the socket, and the writes that follow are
    dropped, because there is no write side left to put them on. Everything
    else is the transport under it.
    """

    #: What ``loop.start_tls`` asks of a transport before it wraps it.
    _start_tls_compatible = True

    def __init__(self, under: asyncio.Transport):
        self._under = under
        self._ended = False

    @property
    def ended(self) -> bool:
        """Whether the write side of the bridge has ended."""
        return self._ended

    def end_input(self) -> None:
        """End the write side, once what is buffered has left."""
        if not self._ended:
            self._under.write_eof()
            self._ended = True

    def write(self, data: bytes) -> None:
        if not self._ended:
            self._under.write(data)

    def writelines(self, pieces: Any) -> None:
        if not self._ended:
            self._under.writelines(pieces)

    def __getattr__(self, name: str) -> Any:
        return getattr(self._under, name)


async def _port_connection(host: str, port: int, ssl_context: Any) -> Tuple[
        asyncio.StreamReader, asyncio.StreamWriter, PortTransport]:
    """A stream to the daemon, and the transport of the bridge.

    ``asyncio.open_connection`` with TLS keeps the transport that holds the
    socket to itself, so the connection is made in two steps: that
    transport first, then TLS on top of it. See :class:`PortTransport`.
    """
    loop = asyncio.get_running_loop()
    reader = asyncio.StreamReader(limit=_PIECE, loop=loop)
    protocol = asyncio.StreamReaderProtocol(reader, loop=loop)
    socket_transport, _ = await loop.create_connection(lambda: protocol, host, port)
    transport = PortTransport(socket_transport)
    if ssl_context is None:
        return reader, asyncio.StreamWriter(transport, protocol, reader, loop), transport
    try:
        upper = await loop.start_tls(transport, protocol, ssl_context, server_hostname=host)
    except BaseException:
        socket_transport.close()
        raise
    return reader, asyncio.StreamWriter(upper, protocol, reader, loop), transport
