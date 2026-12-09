"""The connection to a daemon, for the sync client. Standard library only."""

from __future__ import annotations

import contextlib
import http.client
import json
import os
import socket
import ssl
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, Iterable, Mapping, Optional, Tuple, Union

from ._api import (MAX_HEAD, PORT_PIECE, REDIRECTS, Request, api_error, content_length, cut_answer, head_read,
                   is_local, parse_head, port_opened, port_path, ports_need_no_proxy, redirect_refused, sandbox_path,
                   unreachable_message, upgrade_head)
from .errors import BoxforkError, DaemonUnreachable

DEFAULT_URL = "http://127.0.0.1:7070"


def _data_dir() -> str:
    if os.environ.get("BOXFORK_DATA_DIR"):
        return os.environ["BOXFORK_DATA_DIR"]
    if hasattr(os, "geteuid") and os.geteuid() == 0:
        return "/var/lib/boxfork"
    return os.path.join(os.path.expanduser("~"), ".boxfork")


def settings(url: Optional[str], api_key: Optional[str]) -> Tuple[str, str]:
    """The daemon's address and key, from the arguments, the environment or the key file.

    An address left out falls back to $BOXFORK_URL and then to a daemon on
    this machine. A key left out falls back to $BOXFORK_API_KEY and then,
    for a daemon on this machine only, to the key file that daemon wrote.
    """
    url = url or os.environ.get("BOXFORK_URL") or DEFAULT_URL
    if "://" not in url:
        url = "http://" + url
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise BoxforkError(f"{url!r} is not a daemon address; it should look like {DEFAULT_URL}")
    url = url.rstrip("/")
    key = api_key or os.environ.get("BOXFORK_API_KEY")
    if not key and is_local(url):
        with contextlib.suppress(FileNotFoundError):
            with open(os.path.join(_data_dir(), "api-key"), encoding="utf-8") as f:
                key = f.read().strip()
    if not key:
        raise BoxforkError(
            "no API key: pass api_key, or set BOXFORK_API_KEY "
            "(the daemon keeps its key in the api-key file of its data directory)")
    return url, key


_tls_contexts: Dict[Tuple[str, str], ssl.SSLContext] = {}


def tls_context() -> ssl.SSLContext:
    """The context of the sync client's urllib, made once: it reads the
    system's certificates. Both clients use this one, so both trust the
    same authorities and both read SSL_CERT_FILE and SSL_CERT_DIR."""
    where = (os.environ.get("SSL_CERT_FILE", ""), os.environ.get("SSL_CERT_DIR", ""))
    if where not in _tls_contexts:
        _tls_contexts[where] = ssl.create_default_context()
    return _tls_contexts[where]


def end_write(sock: socket.socket) -> None:
    """End the write side of a connection and read it on.

    The shutdown of the socket itself, and never ``SSLSocket.shutdown``:
    that one drops the TLS object of the socket before it shuts the socket
    down, so every read after it would give the records of TLS in place of
    the bytes of the port. The end of the write side goes under TLS, as the
    Go client's does, and the daemon reads it as the end of an input either
    way.
    """
    socket.socket.shutdown(sock, socket.SHUT_WR)


def end_both(sock: socket.socket) -> None:
    """End both sides of a connection, so that a read of it in another
    thread wakes.

    A close alone does not wake that read on Linux: the call itself holds
    the socket, so the connection stays open until the call comes back.
    """
    with contextlib.suppress(OSError):
        socket.socket.shutdown(sock, socket.SHUT_RDWR)


def end_and_close(sock: socket.socket) -> None:
    """End both sides of a connection and then close it.

    In that order, and never the close alone. A close does not wake a read
    or a write of the same socket in another thread on Linux, because the
    call that waits holds the socket; the shutdown wakes it. A close also
    frees the number of the socket at once, and a write under TLS that is
    part way through its records would put the rest of them into whatever
    connection takes that number.
    """
    end_both(sock)
    with contextlib.suppress(OSError):
        sock.close()


def end_read(sock: socket.socket) -> None:
    """End the read side of a connection, so that a read of it in another
    thread wakes and nothing goes out on the wire.

    It is for a connection that is to be reset: an end of the write side
    would send the end of the stream first, which is the very thing a reset
    says is not so.
    """
    with contextlib.suppress(OSError):
        socket.socket.shutdown(sock, socket.SHUT_RD)


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """The daemon never redirects. Whatever does is not the daemon, and
    following it would hand the API key to wherever it points."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        fp.close()
        raise redirect_refused(code, req.full_url, newurl)


class Connection:
    """Where a daemon is and the key to it. See :func:`settings`."""

    def __init__(self, url: Optional[str] = None, api_key: Optional[str] = None,
                 request_timeout: Optional[float] = None):
        self.url, self.api_key = settings(url, api_key)
        # None waits as long as the daemon takes: it is the daemon that
        # enforces time limits on sandboxes and commands.
        self.request_timeout = request_timeout
        handlers: list = [_NoRedirect()]
        if is_local(self.url):
            # A proxy named in the environment is for the world outside. It
            # could not reach a daemon on this machine, and it has no business
            # with that daemon's key.
            handlers.append(urllib.request.ProxyHandler({}))
        self._opener = urllib.request.build_opener(*handlers)

    def open(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
             body: Union[None, bytes, Iterable[bytes]] = None, json_body: Any = None,
             length: Optional[int] = None):
        """Send a request and return the open response. The caller closes it.
        A body of pieces needs its ``length``."""
        url = self.url + path
        if query:
            url += "?" + urllib.parse.urlencode(query)
        headers = {"Authorization": "Bearer " + self.api_key}
        if json_body is not None:
            body = json.dumps(json_body).encode()
            headers["Content-Type"] = "application/json"
        elif body is not None:
            headers["Content-Type"] = "application/octet-stream"
            if length is not None:
                headers["Content-Length"] = str(length)
        req = urllib.request.Request(url, data=body, method=method, headers=headers)
        try:
            res = self._opener.open(req, timeout=self.request_timeout)
        except urllib.error.HTTPError as e:
            with e:  # an error answer is a response too, and is closed like one
                raw = e.read(1 << 20)
            if e.code in REDIRECTS:  # urllib before Python 3.11 does not give a 308 to _NoRedirect
                raise redirect_refused(e.code, req.full_url, e.headers.get("Location", "")) from None
            raise api_error(e.code, e.reason, raw) from None
        except (urllib.error.URLError, OSError) as e:
            raise DaemonUnreachable(unreachable_message(self.url, getattr(e, "reason", e))) from None
        try:
            content_length(self.url, res.headers.get("Content-Length"))
        except BoxforkError:
            res.close()
            raise
        return res

    def call(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
             json_body: Any = None) -> Any:
        """Send a request and return its JSON answer, or None if it has none."""
        with self.open(method, path, query=query, json_body=json_body) as res:
            try:
                raw = res.read()
            except (http.client.HTTPException, OSError) as e:
                raise cut_answer(self.url, e) from None
        return json.loads(raw) if raw.strip() else None

    def send(self, req: Request) -> Any:
        """Send a request of :mod:`._api` and return its JSON answer."""
        return self.call(req.method, req.path, query=req.query, json_body=req.json_body)


    def open_port(self, sandbox_id: str, port: int) -> socket.socket:
        """A connected socket to a port of a sandbox, through the daemon.

        The answer of the daemon is read here, so a port that nothing
        listens on raises before any socket comes back.
        """
        ports_need_no_proxy(self.url)
        parts = urllib.parse.urlsplit(self.url)
        host = parts.hostname or "127.0.0.1"
        where = parts.port or (443 if parts.scheme == "https" else 80)
        default = 443 if parts.scheme == "https" else 80
        shown = f"[{host}]" if ":" in host else host
        head = upgrade_head(parts.path + port_path(sandbox_id, port),
                            shown if where == default else f"{shown}:{where}", self.api_key)
        try:
            sock: socket.socket = socket.create_connection((host, where), timeout=self.request_timeout)
        except OSError as e:
            raise DaemonUnreachable(unreachable_message(self.url, e)) from None
        try:
            if parts.scheme == "https":
                # suppress_ragged_eofs=False: an end of the TLS stream with
                # no goodbye of TLS in it then raises in place of reading as
                # the end of the stream of the port. The daemon writes that
                # goodbye for an ordinary end of a bridge and never for the
                # reset of one, so the two ends of a bridge stay apart over
                # HTTPS as they do over HTTP. See _api.BRIDGE_CUT_ERRORS.
                sock = tls_context().wrap_socket(sock, server_hostname=host, suppress_ragged_eofs=False)
            sock.sendall(head)
            status, reason, headers, length = parse_head(self.url, _read_head(sock))
            body = _read_body(sock, length) if status != 101 else b""
        except OSError as e:
            sock.close()
            raise DaemonUnreachable(unreachable_message(self.url, e)) from None
        except BaseException:
            sock.close()
            raise
        try:
            port_opened(self.url, status, reason, headers, body)
        except BaseException:
            sock.close()
            raise
        # A bridge lasts as long as its client needs the port, so the
        # timeout of one request is not its timeout.
        sock.settimeout(None)
        return sock


def _read_head(sock: socket.socket) -> bytes:
    """The head of an answer, read one byte at a time: a socket keeps no
    bytes that were read too soon, and what follows the head is the stream
    of the port."""
    raw = b""
    while not head_read(raw):
        piece = sock.recv(1)
        if not piece:
            raise BoxforkError("the daemon closed the connection before it answered")
        raw += piece
    return raw


def _read_body(sock: socket.socket, length: Optional[int]) -> bytes:
    """The body of an answer that is not the upgrade, so that the error of
    the API can be read from it."""
    want = min(length, 1 << 20) if length is not None else 1 << 20
    body = b""
    while len(body) < want:
        piece = sock.recv(min(PORT_PIECE, want - len(body)))
        if not piece:
            break
        body += piece
    return body
