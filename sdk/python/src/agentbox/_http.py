"""The connection to a daemon. Standard library only."""

from __future__ import annotations

import json
import os
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, BinaryIO, Mapping, Optional, Union

from .errors import AgentboxError, DaemonUnreachable, from_response

DEFAULT_URL = "http://127.0.0.1:7070"


def _data_dir() -> str:
    if os.environ.get("AGENTBOX_DATA_DIR"):
        return os.environ["AGENTBOX_DATA_DIR"]
    if hasattr(os, "geteuid") and os.geteuid() == 0:
        return "/var/lib/agentbox"
    return os.path.join(os.path.expanduser("~"), ".agentbox")


def _is_local(url: str) -> bool:
    return urllib.parse.urlsplit(url).hostname in ("localhost", "127.0.0.1", "::1")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """The daemon never redirects. Whatever does is not the daemon, and
    following it would hand the API key to wherever it points."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        fp.close()
        origin = "{0.scheme}://{0.netloc}".format(urllib.parse.urlsplit(req.full_url))
        raise from_response(code, "http_error", (
            f"{origin} answered with a redirect to {newurl!r}, which the agentbox daemon never does; "
            "it was not followed, so that the API key goes nowhere else. Check the address."))


class Connection:
    """Where a daemon is and the key to it.

    An address left out falls back to $AGENTBOX_URL and then to a daemon on
    this machine. A key left out falls back to $AGENTBOX_API_KEY and then,
    for a daemon on this machine only, to the key file that daemon wrote.
    """

    def __init__(self, url: Optional[str] = None, api_key: Optional[str] = None,
                 request_timeout: Optional[float] = None):
        url = url or os.environ.get("AGENTBOX_URL") or DEFAULT_URL
        if "://" not in url:
            url = "http://" + url
        parts = urllib.parse.urlsplit(url)
        if parts.scheme not in ("http", "https") or not parts.netloc:
            raise AgentboxError(f"{url!r} is not a daemon address; it should look like {DEFAULT_URL}")
        self.url = url.rstrip("/")
        key = api_key or os.environ.get("AGENTBOX_API_KEY")
        if not key and _is_local(self.url):
            try:
                with open(os.path.join(_data_dir(), "api-key"), encoding="utf-8") as f:
                    key = f.read().strip()
            except FileNotFoundError:
                pass
        if not key:
            raise AgentboxError(
                "no API key: pass api_key, or set AGENTBOX_API_KEY "
                "(the daemon keeps its key in the api-key file of its data directory)")
        self.api_key = key
        # None waits as long as the daemon takes: it is the daemon that
        # enforces time limits on sandboxes and commands.
        self.request_timeout = request_timeout
        handlers: list = [_NoRedirect()]
        if _is_local(self.url):
            # A proxy named in the environment is for the world outside. It
            # could not reach a daemon on this machine, and it has no business
            # with that daemon's key.
            handlers.append(urllib.request.ProxyHandler({}))
        self._opener = urllib.request.build_opener(*handlers)

    def open(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
             body: Union[None, bytes, BinaryIO] = None, json_body: Any = None,
             length: Optional[int] = None):
        """Send a request and return the open response. The caller closes it."""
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
            return self._opener.open(req, timeout=self.request_timeout)
        except urllib.error.HTTPError as e:
            with e:  # an error answer is a response too, and is closed like one
                raw = e.read(1 << 20)
            code, message = "http_error", f"the daemon answered {e.code} {e.reason}"
            try:
                err = json.loads(raw)["error"]
                code, message = err["code"], err["message"]
            except (ValueError, KeyError, TypeError):
                pass
            raise from_response(e.code, code, message) from None
        except (urllib.error.URLError, OSError) as e:
            reason = getattr(e, "reason", e)
            raise DaemonUnreachable(
                f"the agentbox daemon at {self.url} could not be reached ({reason}); "
                'is "agentbox serve" running?') from None

    def call(self, method: str, path: str, *, query: Optional[Mapping[str, str]] = None,
             json_body: Any = None) -> Any:
        """Send a request and return its JSON answer, or None if it has none."""
        with self.open(method, path, query=query, json_body=json_body) as res:
            raw = res.read()
        return json.loads(raw) if raw.strip() else None


def sandbox_path(sandbox_id: str, rest: str = "") -> str:
    return "/v1/sandboxes/" + urllib.parse.quote(sandbox_id, safe="") + rest
