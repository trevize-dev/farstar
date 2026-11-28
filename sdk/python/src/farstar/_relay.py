"""Relay protocol pieces shared by the sync and async clients (no I/O here)."""

from __future__ import annotations

import base64
import binascii
import codecs
import math
import re
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from typing import Dict, List, Mapping, Optional, Sequence, Tuple, Union
from urllib.parse import quote, urlencode

from ._wire import Duration, JSONValue, dumps, duration_seconds, get_float, get_str, loads_object
from .errors import APIError, CommandTimeoutError, ExecError, FarstarError, relay_error
from .types import ExecEvent, ExecResult, exec_event_from_json

#: Scopes of the token the SDK mints for its own relay calls.
SESSION_SCOPES = ("exec", "files", "ports")
#: Scope of the token put into preview links.
PREVIEW_SCOPES = ("ports",)
PREVIEW_TOKEN_PARAM = "farstar_token"

# Refresh this long before the expiry, so a token never dies mid-request.
_REFRESH_SKEW = timedelta(seconds=60)
# Extra read time granted on top of a command's own timeout.
EXEC_TIMEOUT_GRACE = 30.0
# Terminal input is split so no WebSocket message exceeds the agent's 1 MiB limit.
PTY_WRITE_CHUNK = 256 * 1024


def now() -> datetime:
    return datetime.now(timezone.utc)


def token_expiry(token: str) -> Optional[datetime]:
    """Reads the expiry out of a sandbox token ("fst1.<claims>.<signature>").

    Best effort: the token is opaque to clients, so None is returned for
    anything that does not look like the documented format.
    """
    parts = token.split(".")
    if len(parts) != 3 or parts[0] != "fst1":
        return None
    payload = parts[1]
    try:
        raw = base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4))
    except (binascii.Error, ValueError):
        return None
    exp = get_float(loads_object(raw), "exp")
    if exp <= 0:
        return None
    try:
        return datetime.fromtimestamp(exp, timezone.utc)
    except (OverflowError, OSError, ValueError):
        return None


@dataclass
class TokenState:
    """The sandbox token a client currently holds."""

    token: Optional[str] = None
    expires_at: Optional[datetime] = None

    def expired(self) -> bool:
        return self.expires_at is not None and now() >= self.expires_at

    def needs_refresh(self) -> bool:
        if self.token is None:
            return True
        return self.expires_at is not None and now() >= self.expires_at - _REFRESH_SKEW


def sandbox_url(relay_url: str, sandbox_id: str, path: str) -> str:
    if not relay_url:
        raise FarstarError(
            f"sandbox {sandbox_id} has no relay URL yet; it is probably not running "
            "(call wait_until_running() or refresh())"
        )
    return f"{relay_url.rstrip('/')}/v1/sandboxes/{quote(sandbox_id, safe='')}{path}"


def websocket_url(http_url: str) -> str:
    if http_url.startswith("https://"):
        return "wss://" + http_url[len("https://") :]
    if http_url.startswith("http://"):
        return "ws://" + http_url[len("http://") :]
    raise FarstarError(f"relay URL must start with http:// or https://: {http_url!r}")


_SANDBOX_ID = re.compile(r"^[a-z0-9]{6,40}$")
_DNS_LABEL = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")


def parse_preview_domain(domain: str) -> Tuple[Optional[str], str]:
    """Splits a preview domain into its scheme (if written) and host.

    The host must be a plain hostname with an optional port. Anything else
    (userinfo, a path, a query, a fragment) could send a preview link, and
    the token in it, to another host, so it is refused with ValueError.
    """
    text = domain.strip().lower()
    scheme: Optional[str] = None
    for candidate in ("https", "http"):
        if text.startswith(candidate + "://"):
            scheme = candidate
            text = text[len(candidate) + 3 :]
            break
    text = text.rstrip("/")
    name, colon, port = text.rpartition(":")
    if not colon:
        name, port = text, ""
    name = name.strip(".")
    valid_name = 0 < len(name) <= 253 and all(_DNS_LABEL.match(p) for p in name.split("."))
    valid_port = not colon or (
        port.isascii() and port.isdigit() and len(port) <= 5 and 1 <= int(port) <= 65535
    )
    if not valid_name or not valid_port:
        raise ValueError(
            f"invalid preview domain {domain!r}: use a hostname such as 'preview.example.com', "
            "optionally with a port"
        )
    return scheme, f"{name}:{port}" if colon else name


def preview_url(
    sandbox_id: str,
    preview_domain: str,
    port: int,
    token: Optional[str] = None,
    scheme: str = "https",
) -> str:
    if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
        raise ValueError(f"port must be 1-65535, got {port!r}")
    if scheme not in ("https", "http"):
        raise ValueError(f"preview_scheme must be 'https' or 'http', got {scheme!r}")
    if not preview_domain:
        raise FarstarError(
            "the preview domain of this sandbox is unknown; previews may be disabled on the "
            "relay, or pass preview_domain= to Sandbox.connect()"
        )
    if not _SANDBOX_ID.match(sandbox_id):
        raise ValueError(f"invalid sandbox ID {sandbox_id!r}")
    # A scheme written into the preview domain itself wins, as in the TypeScript SDK.
    written, host = parse_preview_domain(preview_domain)
    url = f"{written or scheme}://{port}-{sandbox_id}.{host}"
    if token:
        url += "/?" + urlencode({PREVIEW_TOKEN_PARAM: token})
    return url


# Error messages taken from a response body are cut to this many characters, so
# an HTML error page or a huge body does not end up in logs and tracebacks.
_MAX_ERROR = 500


def response_error(status: int, body: bytes, *, token_expired: bool = False) -> APIError:
    """The error for a non-2xx relay response: ``{"error": "..."}`` or plain text."""
    message = get_str(loads_object(body), "error")[:_MAX_ERROR]
    if not message:
        message = body[: _MAX_ERROR * 4].decode("utf-8", errors="replace").strip()[:_MAX_ERROR]
    return relay_error(message or f"HTTP {status}", status=status, token_expired=token_expired)


def file_mode(mode: int) -> str:
    if isinstance(mode, bool) or not 0 <= mode <= 0o777:
        raise ValueError(f"mode must be permission bits between 0 and 0o777, got {mode!r}")
    return format(mode, "o")


# -- exec --------------------------------------------------------------------


@dataclass(frozen=True)
class ExecRequest:
    """Body of POST /agent/v1/exec."""

    cmd: Sequence[str]
    cwd: str = ""
    env: Optional[Mapping[str, str]] = None
    stdin: bytes = b""
    #: Kills the command after this long; zero means no limit.
    timeout_seconds: int = 0

    def to_json(self) -> Dict[str, JSONValue]:
        out: Dict[str, JSONValue] = {"cmd": list(self.cmd)}
        if self.cwd:
            out["cwd"] = self.cwd
        if self.env:
            out["env"] = dict(self.env)
        if self.stdin:
            out["stdin"] = base64.b64encode(self.stdin).decode("ascii")
        if self.timeout_seconds:
            out["timeout_seconds"] = self.timeout_seconds
        return out

    def body(self) -> bytes:
        return dumps(self.to_json())

    def read_timeout(self) -> Optional[float]:
        """How long to wait for output: unbounded unless the command has a timeout."""
        return self.timeout_seconds + EXEC_TIMEOUT_GRACE if self.timeout_seconds else None


def exec_request(
    cmd: Union[str, Sequence[str]],
    *,
    cwd: Optional[str],
    env: Optional[Mapping[str, str]],
    stdin: Union[str, bytes, None],
    timeout: Optional[Duration],
) -> ExecRequest:
    """A string runs through ``sh -c``; a sequence runs as-is, without a shell."""
    argv: List[str]
    if isinstance(cmd, str):
        argv = ["sh", "-c", cmd]
    else:
        argv = list(cmd)
        if not argv or not all(isinstance(arg, str) for arg in argv):
            raise ValueError("cmd must be a string or a non-empty sequence of strings")
    seconds = 0
    if timeout is not None:
        # The agent takes whole seconds, and zero would mean "no limit".
        seconds = max(1, math.ceil(duration_seconds(timeout)))
    return ExecRequest(
        cmd=argv,
        cwd=cwd or "",
        env=env,
        stdin=stdin.encode() if isinstance(stdin, str) else (stdin or b""),
        timeout_seconds=seconds,
    )


class ExecStreamDecoder:
    """Decodes the newline-delimited JSON event stream of an exec call.

    Feed it response chunks as they arrive; a JSON line may be split across
    chunks anywhere. The stream is finished after an exit event. An error
    event raises ExecError (CommandTimeoutError for a timeout).
    """

    def __init__(self) -> None:
        self._buffer = bytearray()
        self.finished = False
        # One incremental decoder per stream, so a codepoint split across
        # two chunks decodes whole in ``event.text``.
        self._text = {
            "stdout": codecs.getincrementaldecoder("utf-8")(errors="replace"),
            "stderr": codecs.getincrementaldecoder("utf-8")(errors="replace"),
        }

    def feed(self, chunk: bytes) -> List[ExecEvent]:
        self._buffer += chunk
        events: List[ExecEvent] = []
        while not self.finished:
            newline = self._buffer.find(b"\n")
            if newline < 0:
                break
            line = bytes(self._buffer[:newline])
            del self._buffer[: newline + 1]
            self._emit(events, self._decode(line))
        return events

    def close(self) -> List[ExecEvent]:
        """Call at end of stream. Raises if no exit event was seen."""
        events: List[ExecEvent] = []
        if not self.finished and self._buffer.strip():
            # A final line without a trailing newline.
            line = bytes(self._buffer)
            self._buffer.clear()
            self._emit(events, self._decode(line))
        if not self.finished:
            raise ExecError("the exec stream ended without an exit event")
        return events

    def _decode(self, line: bytes) -> Optional[ExecEvent]:
        if not line.strip():
            return None
        try:
            obj = loads_object(line)
            if not obj:
                raise ValueError("not a JSON object")
            event = exec_event_from_json(obj)
        except ValueError as exc:
            raise ExecError(f"bad exec event: {exc}") from exc
        if event.type == "error":
            message = get_str(obj, "message") or "the command could not be run"
            # "reason" is the agent's stable code. Agents older than it send
            # none and are recognised by their message.
            reason = get_str(obj, "reason")
            timed_out = reason == "timeout" if reason else message == "command timed out"
            if timed_out:
                raise CommandTimeoutError(message)
            raise ExecError(message)
        if event.type == "exit":
            self.finished = True
            return event
        if event.type in ("stdout", "stderr"):
            return ExecEvent(
                type=event.type,
                data=event.data,
                decoded=self._text[event.type].decode(event.data),
            )
        return None  # an event type this SDK version does not know

    def _emit(self, events: List[ExecEvent], event: Optional[ExecEvent]) -> None:
        if event is None:
            return
        if event.type == "exit":
            events.extend(self._flush())
        events.append(event)

    def _flush(self) -> List[ExecEvent]:
        """Text the decoders still hold: a codepoint cut off by the end of output."""
        out: List[ExecEvent] = []
        for kind, decoder in self._text.items():
            rest = decoder.decode(b"", final=True)
            if rest:
                out.append(ExecEvent(type=kind, data=b"", decoded=rest))
        return out


class ExecCollector:
    """Accumulates streamed events into an ExecResult."""

    def __init__(self) -> None:
        self._stdout = bytearray()
        self._stderr = bytearray()
        self._exit_code = 0

    def add(self, event: ExecEvent) -> None:
        if event.type == "stdout":
            self._stdout += event.data
        elif event.type == "stderr":
            self._stderr += event.data
        elif event.type == "exit" and event.exit_code is not None:
            self._exit_code = event.exit_code

    def result(self) -> ExecResult:
        stdout, stderr = bytes(self._stdout), bytes(self._stderr)
        return ExecResult(
            stdout=stdout.decode("utf-8", errors="replace"),
            stderr=stderr.decode("utf-8", errors="replace"),
            exit_code=self._exit_code,
            stdout_bytes=stdout,
            stderr_bytes=stderr,
        )


# -- terminals ---------------------------------------------------------------


@dataclass(frozen=True)
class PTYStart:
    """The first (text) message on the PTY WebSocket."""

    cmd: Sequence[str] = ()
    cwd: str = ""
    env: Optional[Mapping[str, str]] = None
    cols: int = 0
    rows: int = 0

    def to_json(self) -> Dict[str, JSONValue]:
        out: Dict[str, JSONValue] = {}
        if self.cmd:
            out["cmd"] = list(self.cmd)
        if self.cwd:
            out["cwd"] = self.cwd
        if self.env:
            out["env"] = dict(self.env)
        if self.cols:
            out["cols"] = self.cols
        if self.rows:
            out["rows"] = self.rows
        return out


def _check_size(cols: int, rows: int) -> None:
    for name, value in (("cols", cols), ("rows", rows)):
        if isinstance(value, bool) or not 1 <= value <= 65535:
            raise ValueError(f"{name} must be 1-65535, got {value!r}")


def pty_start(
    cmd: Union[str, Sequence[str], None],
    *,
    cwd: Optional[str],
    env: Optional[Mapping[str, str]],
    cols: int,
    rows: int,
) -> PTYStart:
    _check_size(cols, rows)
    argv: List[str] = []
    if isinstance(cmd, str):
        argv = ["sh", "-c", cmd]
    elif cmd is not None:
        argv = list(cmd)
    return PTYStart(cmd=argv, cwd=cwd or "", env=env, cols=cols, rows=rows)


def pty_resize(cols: int, rows: int) -> str:
    _check_size(cols, rows)
    return dumps({"resize": {"cols": cols, "rows": rows}}).decode()


def pty_exit_code(message: str) -> Optional[int]:
    """The exit code of a PTY control message, or None if it is not an exit."""
    obj = loads_object(message)
    value = obj.get("exit")
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    return int(value)


def pty_chunks(data: Union[str, bytes]) -> List[bytes]:
    raw = data.encode() if isinstance(data, str) else bytes(data)
    return [raw[i : i + PTY_WRITE_CHUNK] for i in range(0, len(raw), PTY_WRITE_CHUNK)]
