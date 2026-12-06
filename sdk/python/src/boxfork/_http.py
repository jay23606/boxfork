"""The connection to a daemon, for the sync client. Standard library only."""

from __future__ import annotations

import contextlib
import http.client
import json
import os
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Iterable, Mapping, Optional, Tuple, Union

from ._api import (REDIRECTS, Request, api_error, content_length, cut_answer, redirect_refused, sandbox_path,
                   unreachable_message)
from .errors import BoxforkError, DaemonUnreachable

DEFAULT_URL = "http://127.0.0.1:7070"


def _data_dir() -> str:
    if os.environ.get("BOXFORK_DATA_DIR"):
        return os.environ["BOXFORK_DATA_DIR"]
    if hasattr(os, "geteuid") and os.geteuid() == 0:
        return "/var/lib/boxfork"
    return os.path.join(os.path.expanduser("~"), ".boxfork")


def is_local(url: str) -> bool:
    return urllib.parse.urlsplit(url).hostname in ("localhost", "127.0.0.1", "::1")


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
