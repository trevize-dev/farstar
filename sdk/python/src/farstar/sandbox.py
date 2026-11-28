"""Sandbox handles: commands, files, terminals, previews and lifecycle."""

from __future__ import annotations

import asyncio
import threading
import time
from collections.abc import AsyncGenerator
from datetime import datetime
from ssl import SSLContext
from types import TracebackType
from typing import AsyncIterator, Dict, Iterator, List, Mapping, Optional, Sequence, Type, Union

import httpx

from . import _messages as m
from ._relay import (
    PREVIEW_SCOPES,
    SESSION_SCOPES,
    ExecCollector,
    ExecRequest,
    ExecStreamDecoder,
    TokenState,
    exec_request,
    file_mode,
    preview_url,
    pty_start,
    response_error,
    sandbox_url,
    token_expiry,
    websocket_url,
)
from ._transport import (
    DEFAULT_TIMEOUT,
    USER_AGENT,
    AsyncControlPlane,
    ControlPlane,
    transport_error,
)
from ._wire import Duration, JSONValue, duration_seconds, loads, loads_object
from .errors import (
    APIKeyRequiredError,
    AuthenticationError,
    CommandError,
    FarstarError,
    TokenExpiredError,
    WaitTimeoutError,
)
from .terminal import AsyncTerminal, Terminal, open_async_terminal, open_terminal
from .types import (
    AgentInfo,
    ExecEvent,
    ExecResult,
    FileEntry,
    SandboxInfo,
    SandboxState,
    SandboxStatus,
    SandboxToken,
    Snapshot,
    agent_info_from_json,
    file_entries_from_json,
    sandbox_status_from_json,
)

__all__ = ["AsyncFiles", "AsyncSandbox", "Files", "Sandbox"]

_NO_API_KEY = (
    "this sandbox was attached with only a sandbox token; {what} needs the control plane. "
    "Use Farstar(api_key=...).sandboxes.get(id) instead"
)
_JSON = {"Content-Type": "application/json"}
_BINARY = {"Content-Type": "application/octet-stream"}
# Uploads and downloads can be large; allow a slow transfer but not a dead one.
_FILE_TIMEOUT = httpx.Timeout(300.0, connect=10.0)


def _exec_timeout(request: ExecRequest) -> httpx.Timeout:
    return httpx.Timeout(connect=10.0, read=request.read_timeout(), write=60.0, pool=10.0)


def _listing(body: bytes) -> JSONValue:
    """Parses a directory listing; a body that is not JSON is the agent's error."""
    try:
        return loads(body)
    except ValueError as exc:
        detail = f"the agent returned a directory listing that is not JSON: {exc}"
        raise FarstarError(detail) from exc


def _poll_interval(interval: float) -> float:
    if isinstance(interval, bool) or not interval > 0 or interval == float("inf"):
        raise ValueError(f"interval must be a positive number of seconds, got {interval!r}")
    return float(interval)


def _check(result: ExecResult, check: bool) -> ExecResult:
    if check and result.exit_code != 0:
        raise CommandError(result)
    return result


def _terminal_failure(info: SandboxInfo) -> Optional[FarstarError]:
    if info.state in (SandboxState.FAILED, SandboxState.DELETED):
        detail = f": {info.error}" if info.error else ""
        return FarstarError(f"sandbox {info.id} is {info.state.value}{detail}")
    return None


class _SandboxBase:
    """State shared by Sandbox and AsyncSandbox."""

    def __init__(
        self,
        *,
        id: str,
        relay_url: str,
        preview_domain: str,
        preview_scheme: str,
        info: Optional[SandboxInfo],
        token: Optional[str],
        token_expires_at: Optional[datetime],
    ) -> None:
        self._id = id
        self._relay_url = relay_url
        self._preview_domain = preview_domain
        self._preview_scheme = preview_scheme
        self._info = info
        if token is not None and token_expires_at is None:
            token_expires_at = token_expiry(token)
        self._token_state = TokenState(token=token, expires_at=token_expires_at)

    @property
    def id(self) -> str:
        return self._id

    @property
    def relay_url(self) -> str:
        """Base URL of the relay serving this sandbox."""
        return self._relay_url

    @property
    def preview_domain(self) -> str:
        return self._preview_domain

    @property
    def preview_scheme(self) -> str:
        """The scheme preview URLs are served on: "https" or "http"."""
        return self._preview_scheme

    @property
    def info(self) -> Optional[SandboxInfo]:
        """The control plane's record as of the last call that returned one.

        None for sandboxes attached with ``connect``. ``refresh()`` updates it.
        """
        return self._info

    @property
    def state(self) -> Optional[SandboxState]:
        """The last known state; None for sandboxes attached with ``connect``."""
        return None if self._info is None else self._info.state

    @property
    def token(self) -> Optional[str]:
        """The sandbox token currently in use, for handing to another process."""
        return self._token_state.token

    @property
    def token_expires_at(self) -> Optional[datetime]:
        return self._token_state.expires_at

    def __repr__(self) -> str:
        state = "" if self._info is None else f" state={self._info.state.value}"
        return f"<{type(self).__name__} id={self._id}{state}>"

    def _set_info(self, info: SandboxInfo) -> SandboxInfo:
        self._info = info
        if info.relay_url:
            self._relay_url = info.relay_url
        if info.preview_domain:
            self._preview_domain = info.preview_domain
            self._preview_scheme = info.preview_scheme
        return info

    def _set_token(self, token: SandboxToken) -> str:
        if not token.token:
            raise FarstarError("the control plane returned an empty sandbox token")
        self._token_state = TokenState(
            token=token.token, expires_at=token.expires_at or token_expiry(token.token)
        )
        return token.token

    def _url(self, path: str) -> str:
        return sandbox_url(self._relay_url, self._id, path)

    def _usable_token(self) -> Optional[str]:
        """The held token if it is still good, without any I/O."""
        state = self._token_state
        return None if state.needs_refresh() else state.token

    def _token_without_control(self) -> str:
        state = self._token_state
        if state.token is None or state.expired():
            raise TokenExpiredError(
                "the sandbox token has expired and there is no API key to mint a new one; "
                "attach again with a fresh token"
            )
        return state.token

    def _headers(self, token: str, extra: Optional[Mapping[str, str]]) -> Dict[str, str]:
        headers = {"Authorization": f"Bearer {token}", "User-Agent": USER_AGENT}
        if extra:
            headers.update(extra)
        return headers


# ---------------------------------------------------------------------------
# Sync
# ---------------------------------------------------------------------------


class Files:
    """Files in a sandbox. Paths must be absolute."""

    def __init__(self, sandbox: Sandbox) -> None:
        self._sandbox = sandbox

    def read(self, path: str) -> bytes:
        """Returns the contents of a file."""
        return self._sandbox._request(
            "GET", "/agent/v1/files", params={"path": path}, timeout=_FILE_TIMEOUT
        )

    def read_text(self, path: str, encoding: str = "utf-8") -> str:
        return self.read(path).decode(encoding)

    def write(self, path: str, data: Union[str, bytes], *, mode: int = 0o644) -> None:
        """Writes a file atomically, creating parent directories.

        A string is written as UTF-8. ``mode`` is the permission bits.
        """
        content = data.encode() if isinstance(data, str) else bytes(data)
        self._sandbox._request(
            "PUT",
            "/agent/v1/files",
            params={"path": path, "mode": file_mode(mode)},
            content=content,
            headers=_BINARY,
            timeout=_FILE_TIMEOUT,
        )

    def list(self, path: str) -> List[FileEntry]:
        """Lists a directory."""
        body = self._sandbox._request("GET", "/agent/v1/files/list", params={"path": path})
        return file_entries_from_json(_listing(body))

    def remove(self, path: str) -> None:
        """Removes a file or a whole directory tree. A missing path is not an error."""
        self._sandbox._request("DELETE", "/agent/v1/files", params={"path": path})


class Sandbox(_SandboxBase):
    """A sandbox. Get one from ``farstar.sandboxes.create()`` / ``.get()``, or
    attach to a running one with only a sandbox token using ``Sandbox.connect()``.

    As a context manager, a sandbox from the control plane is deleted on exit::

        with farstar.sandboxes.create(image="python:3.12") as sandbox:
            sandbox.exec("python -V")
    """

    def __init__(
        self,
        *,
        id: str,
        relay_url: str,
        http: httpx.Client,
        control: Optional[ControlPlane] = None,
        info: Optional[SandboxInfo] = None,
        token: Optional[str] = None,
        token_expires_at: Optional[datetime] = None,
        preview_domain: str = "",
        preview_scheme: str = "https",
        owns_http: bool = False,
    ) -> None:
        super().__init__(
            id=id,
            relay_url=relay_url,
            preview_domain=preview_domain,
            preview_scheme=preview_scheme,
            info=info,
            token=token,
            token_expires_at=token_expires_at,
        )
        self._http = http
        self._control = control
        self._owns_http = owns_http
        self._token_lock = threading.Lock()
        self.files = Files(self)

    @classmethod
    def connect(
        cls,
        *,
        id: str,
        relay_url: str,
        token: str,
        preview_domain: str = "",
        preview_scheme: str = "https",
        http_client: Optional[httpx.Client] = None,
    ) -> Sandbox:
        """Attaches to a running sandbox with only a sandbox token; no API key.

        Makes no request. Lifecycle calls (stop, delete, ...) are unavailable,
        and the token cannot be refreshed: once it expires, calls raise
        ``TokenExpiredError``.
        """
        if not token:
            raise ValueError("token is required")
        return cls(
            id=id,
            relay_url=relay_url,
            token=token,
            preview_domain=preview_domain,
            preview_scheme=preview_scheme,
            http=http_client or httpx.Client(timeout=DEFAULT_TIMEOUT),
            owns_http=http_client is None,
        )

    # -- plumbing ------------------------------------------------------------

    def _require_control(self, what: str) -> ControlPlane:
        if self._control is None:
            raise APIKeyRequiredError(_NO_API_KEY.format(what=what))
        return self._control

    def _bearer(self, *, rejected: Optional[str] = None) -> str:
        """Returns a valid sandbox token, minting a new one when needed."""
        if self._control is None:
            return self._token_without_control()
        with self._token_lock:
            token = self._usable_token()
            # A refresh is forced for the token the relay refused; when
            # another request already replaced it, use the replacement, so
            # concurrent 401s mint only one new token.
            if token is None or token == rejected:
                token = self._set_token(
                    self._control.create_sandbox_token(self._id, SESSION_SCOPES)
                )
            return token

    def _open(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        content: Optional[bytes] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[httpx.Timeout] = None,
    ) -> httpx.Response:
        """Sends a relay request and returns the open (streaming) response.

        A 401 is retried once with a freshly minted token when an API key is
        available. The caller must close the response.
        """
        url = self._url(path)
        attempt = 0
        rejected: Optional[str] = None
        while True:
            token = self._bearer(rejected=rejected)
            request = self._http.build_request(
                method,
                url,
                params=params,
                content=content,
                headers=self._headers(token, headers),
                timeout=timeout or DEFAULT_TIMEOUT,
            )
            try:
                response = self._http.send(request, stream=True)
                if response.status_code < 300:
                    return response
                try:
                    body = response.read()
                finally:
                    response.close()
            except httpx.HTTPError as exc:
                raise transport_error(exc) from exc
            if response.status_code == 401 and attempt == 0 and self._control is not None:
                attempt += 1
                rejected = token
                continue
            raise response_error(
                response.status_code, body, token_expired=self._token_state.expired()
            )

    def _request(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        content: Optional[bytes] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[httpx.Timeout] = None,
    ) -> bytes:
        response = self._open(
            method, path, params=params, content=content, headers=headers, timeout=timeout
        )
        try:
            return response.read()
        except httpx.HTTPError as exc:
            raise transport_error(exc) from exc
        finally:
            response.close()

    # -- relay ---------------------------------------------------------------

    def status(self) -> SandboxStatus:
        """Whether the sandbox's agent is connected to the relay."""
        return sandbox_status_from_json(loads_object(self._request("GET", "/status")))

    def agent_info(self) -> AgentInfo:
        return agent_info_from_json(loads_object(self._request("GET", "/agent/v1/info")))

    def exec(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Union[str, bytes, None] = None,
        timeout: Optional[Duration] = None,
        check: bool = False,
    ) -> ExecResult:
        """Runs a command and waits for it to finish.

        A string runs through ``sh -c``; a list runs as-is, without a shell.
        ``env`` is added to the sandbox's environment. ``timeout`` kills the
        command and raises ``CommandTimeoutError``. A non-zero exit code is
        not an error unless ``check=True`` (then ``CommandError``).
        """
        collector = ExecCollector()
        for event in self.exec_stream(cmd, cwd=cwd, env=env, stdin=stdin, timeout=timeout):
            collector.add(event)
        return _check(collector.result(), check)

    def exec_stream(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Union[str, bytes, None] = None,
        timeout: Optional[Duration] = None,
    ) -> Iterator[ExecEvent]:
        """Runs a command and yields its output as it is produced.

        Yields "stdout" and "stderr" events and ends with one "exit" event.
        Abandoning the iterator (``close()`` or ``break``) kills the command.
        """
        return self._exec_events(exec_request(cmd, cwd=cwd, env=env, stdin=stdin, timeout=timeout))

    def _exec_events(self, request: ExecRequest) -> Iterator[ExecEvent]:
        response = self._open(
            "POST",
            "/agent/v1/exec",
            content=request.body(),
            headers=_JSON,
            timeout=_exec_timeout(request),
        )
        decoder = ExecStreamDecoder()
        try:
            chunks = response.iter_bytes()
            while not decoder.finished:
                try:
                    chunk = next(chunks, None)
                except httpx.HTTPError as exc:
                    raise transport_error(exc) from exc
                if chunk is None:
                    yield from decoder.close()
                    return
                yield from decoder.feed(chunk)
        finally:
            response.close()

    def terminal(
        self,
        cmd: Union[str, Sequence[str], None] = None,
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        cols: int = 80,
        rows: int = 24,
        ssl: Optional[SSLContext] = None,
    ) -> Terminal:
        """Opens an interactive terminal. ``cmd`` defaults to the user's shell.

        Needs the ``websockets`` package (``pip install "farstar[terminal]"``).

        The terminal's WebSocket does not go through ``http_client``: pass
        ``ssl`` to trust a private CA for it. Proxies come from the
        ``HTTPS_PROXY``/``HTTP_PROXY`` environment variables (websockets 15
        or newer).
        """
        start = pty_start(cmd, cwd=cwd, env=env, cols=cols, rows=rows)
        url = websocket_url(self._url("/agent/v1/pty"))
        token = self._bearer()
        try:
            return open_terminal(url, token, start, ssl=ssl)
        except AuthenticationError:
            if self._control is None:
                if self._token_state.expired():
                    raise TokenExpiredError() from None
                raise
        return open_terminal(url, self._bearer(rejected=token), start, ssl=ssl)

    def preview_url(
        self, port: int, *, token: Union[bool, str] = False, ttl: Optional[Duration] = None
    ) -> str:
        """The public URL of a port: ``<scheme>://<port>-<id>.<preview_domain>``.

        The scheme is the one the sandbox reports (``preview_scheme``): https,
        or http on an installation that serves previews without TLS.

        Previews need a token with the ports scope, sent as a Bearer header.
        ``token=True`` mints a ports-only token (valid for ``ttl``, default
        one hour) and puts it in the link, so it opens in a browser: the relay
        stores it in a cookie and redirects to the clean URL. Pass a string
        to embed a token you already have.
        """
        embedded: Optional[str] = None
        if isinstance(token, str):
            embedded = token
        elif token:
            embedded = self.create_token(PREVIEW_SCOPES, ttl=ttl).token
        return preview_url(self._id, self._preview_domain, port, embedded, self._preview_scheme)

    # -- control plane -------------------------------------------------------

    def create_token(
        self, scopes: Sequence[str] = SESSION_SCOPES, *, ttl: Optional[Duration] = None
    ) -> SandboxToken:
        """Mints a sandbox token with any of the "exec", "files", "ports" scopes."""
        return self._require_control("minting a token").create_sandbox_token(self._id, scopes, ttl)

    def refresh(self) -> SandboxInfo:
        """Fetches the sandbox's current record from the control plane."""
        control = self._require_control("refresh()")
        response = control.call(
            m.SANDBOX_SERVICE, "GetSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    def wait_until_running(self, timeout: Duration = 300, *, interval: float = 1.0) -> SandboxInfo:
        """Polls until the sandbox is RUNNING, for sandboxes created with ``wait=False``."""
        interval = _poll_interval(interval)
        deadline = time.monotonic() + duration_seconds(timeout)
        while True:
            info = self.refresh()
            if info.state is SandboxState.RUNNING:
                return info
            failure = _terminal_failure(info)
            if failure is not None:
                raise failure
            # Sleep until the next check or only until the deadline, so the
            # last check happens at the deadline instead of an interval early.
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise WaitTimeoutError(
                    f"sandbox {self._id} is still {info.state.value} after {timeout!r}"
                )
            time.sleep(min(interval, remaining))

    def stop(self) -> SandboxInfo:
        """Stops the sandbox, keeping its disk.

        Raises APIError with code ``failed_precondition`` when the provider
        cannot stop sandboxes.
        """
        control = self._require_control("stop()")
        response = control.call(
            m.SANDBOX_SERVICE, "StopSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    def start(self) -> SandboxInfo:
        """Starts a stopped sandbox."""
        control = self._require_control("start()")
        response = control.call(
            m.SANDBOX_SERVICE, "StartSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    def snapshot(self, name: str = "") -> Snapshot:
        """Snapshots the sandbox. Restore with ``sandboxes.create(snapshot=...)``."""
        control = self._require_control("snapshot()")
        request = m.CreateSnapshotRequest(sandbox_id=self._id, name=name)
        return m.snapshot_from_response(
            control.call(m.SANDBOX_SERVICE, "CreateSnapshot", request.to_json())
        )

    def delete(self) -> None:
        """Deletes the sandbox at the provider. Deleting twice is not an error."""
        control = self._require_control("delete()")
        control.call(m.SANDBOX_SERVICE, "DeleteSandbox", m.SandboxIDRequest(self._id).to_json())

    def close(self) -> None:
        """Releases the HTTP connections of a sandbox attached with ``connect``.

        Does not touch the sandbox itself.
        """
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> Sandbox:
        return self

    def __exit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        # A sandbox attached with only a token cannot be deleted; just close.
        try:
            if self._control is not None:
                self.delete()
        finally:
            self.close()


# ---------------------------------------------------------------------------
# Async
# ---------------------------------------------------------------------------


class AsyncFiles:
    """Files in a sandbox. Paths must be absolute."""

    def __init__(self, sandbox: AsyncSandbox) -> None:
        self._sandbox = sandbox

    async def read(self, path: str) -> bytes:
        """Returns the contents of a file."""
        return await self._sandbox._request(
            "GET", "/agent/v1/files", params={"path": path}, timeout=_FILE_TIMEOUT
        )

    async def read_text(self, path: str, encoding: str = "utf-8") -> str:
        return (await self.read(path)).decode(encoding)

    async def write(self, path: str, data: Union[str, bytes], *, mode: int = 0o644) -> None:
        """Writes a file atomically, creating parent directories.

        A string is written as UTF-8. ``mode`` is the permission bits.
        """
        content = data.encode() if isinstance(data, str) else bytes(data)
        await self._sandbox._request(
            "PUT",
            "/agent/v1/files",
            params={"path": path, "mode": file_mode(mode)},
            content=content,
            headers=_BINARY,
            timeout=_FILE_TIMEOUT,
        )

    async def list(self, path: str) -> List[FileEntry]:
        """Lists a directory."""
        body = await self._sandbox._request("GET", "/agent/v1/files/list", params={"path": path})
        return file_entries_from_json(_listing(body))

    async def remove(self, path: str) -> None:
        """Removes a file or a whole directory tree. A missing path is not an error."""
        await self._sandbox._request("DELETE", "/agent/v1/files", params={"path": path})


class AsyncSandbox(_SandboxBase):
    """Async twin of Sandbox. As an async context manager, a sandbox from the
    control plane is deleted on exit."""

    def __init__(
        self,
        *,
        id: str,
        relay_url: str,
        http: httpx.AsyncClient,
        control: Optional[AsyncControlPlane] = None,
        info: Optional[SandboxInfo] = None,
        token: Optional[str] = None,
        token_expires_at: Optional[datetime] = None,
        preview_domain: str = "",
        preview_scheme: str = "https",
        owns_http: bool = False,
    ) -> None:
        super().__init__(
            id=id,
            relay_url=relay_url,
            preview_domain=preview_domain,
            preview_scheme=preview_scheme,
            info=info,
            token=token,
            token_expires_at=token_expires_at,
        )
        self._http = http
        self._control = control
        self._owns_http = owns_http
        # Created on first use: on Python 3.9 a lock binds to the running loop.
        self._token_lock: Optional[asyncio.Lock] = None
        self.files = AsyncFiles(self)

    @classmethod
    def connect(
        cls,
        *,
        id: str,
        relay_url: str,
        token: str,
        preview_domain: str = "",
        preview_scheme: str = "https",
        http_client: Optional[httpx.AsyncClient] = None,
    ) -> AsyncSandbox:
        """Attaches to a running sandbox with only a sandbox token; no API key.

        Not a coroutine: it makes no request. Lifecycle calls are unavailable
        and the token cannot be refreshed: once it expires, calls raise
        ``TokenExpiredError``.
        """
        if not token:
            raise ValueError("token is required")
        return cls(
            id=id,
            relay_url=relay_url,
            token=token,
            preview_domain=preview_domain,
            preview_scheme=preview_scheme,
            http=http_client or httpx.AsyncClient(timeout=DEFAULT_TIMEOUT),
            owns_http=http_client is None,
        )

    # -- plumbing ------------------------------------------------------------

    def _require_control(self, what: str) -> AsyncControlPlane:
        if self._control is None:
            raise APIKeyRequiredError(_NO_API_KEY.format(what=what))
        return self._control

    async def _bearer(self, *, rejected: Optional[str] = None) -> str:
        """Returns a valid sandbox token, minting a new one when needed."""
        if self._control is None:
            return self._token_without_control()
        if self._token_lock is None:
            self._token_lock = asyncio.Lock()
        async with self._token_lock:
            token = self._usable_token()
            # A refresh is forced for the token the relay refused; when
            # another request already replaced it, use the replacement, so
            # concurrent 401s mint only one new token.
            if token is None or token == rejected:
                token = self._set_token(
                    await self._control.create_sandbox_token(self._id, SESSION_SCOPES)
                )
            return token

    async def _open(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        content: Optional[bytes] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[httpx.Timeout] = None,
    ) -> httpx.Response:
        """Sends a relay request and returns the open (streaming) response.

        A 401 is retried once with a freshly minted token when an API key is
        available. The caller must close the response.
        """
        url = self._url(path)
        attempt = 0
        rejected: Optional[str] = None
        while True:
            token = await self._bearer(rejected=rejected)
            request = self._http.build_request(
                method,
                url,
                params=params,
                content=content,
                headers=self._headers(token, headers),
                timeout=timeout or DEFAULT_TIMEOUT,
            )
            try:
                response = await self._http.send(request, stream=True)
                if response.status_code < 300:
                    return response
                try:
                    body = await response.aread()
                finally:
                    await response.aclose()
            except httpx.HTTPError as exc:
                raise transport_error(exc) from exc
            if response.status_code == 401 and attempt == 0 and self._control is not None:
                attempt += 1
                rejected = token
                continue
            raise response_error(
                response.status_code, body, token_expired=self._token_state.expired()
            )

    async def _request(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        content: Optional[bytes] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[httpx.Timeout] = None,
    ) -> bytes:
        response = await self._open(
            method, path, params=params, content=content, headers=headers, timeout=timeout
        )
        try:
            return await response.aread()
        except httpx.HTTPError as exc:
            raise transport_error(exc) from exc
        finally:
            await response.aclose()

    # -- relay ---------------------------------------------------------------

    async def status(self) -> SandboxStatus:
        """Whether the sandbox's agent is connected to the relay."""
        return sandbox_status_from_json(loads_object(await self._request("GET", "/status")))

    async def agent_info(self) -> AgentInfo:
        return agent_info_from_json(loads_object(await self._request("GET", "/agent/v1/info")))

    async def exec(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Union[str, bytes, None] = None,
        timeout: Optional[Duration] = None,
        check: bool = False,
    ) -> ExecResult:
        """Runs a command and waits for it to finish.

        A string runs through ``sh -c``; a list runs as-is, without a shell.
        ``env`` is added to the sandbox's environment. ``timeout`` kills the
        command and raises ``CommandTimeoutError``. A non-zero exit code is
        not an error unless ``check=True`` (then ``CommandError``).
        """
        collector = ExecCollector()
        stream = self.exec_stream(cmd, cwd=cwd, env=env, stdin=stdin, timeout=timeout)
        async for event in stream:
            collector.add(event)
        return _check(collector.result(), check)

    def exec_stream(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Union[str, bytes, None] = None,
        timeout: Optional[Duration] = None,
    ) -> AsyncIterator[ExecEvent]:
        """Runs a command and yields its output as it is produced.

        Use with ``async for``. Yields "stdout" and "stderr" events and ends
        with one "exit" event. Abandoning the iterator (``aclose()``) kills
        the command.
        """
        return self._exec_events(exec_request(cmd, cwd=cwd, env=env, stdin=stdin, timeout=timeout))

    async def _exec_events(self, request: ExecRequest) -> AsyncIterator[ExecEvent]:
        response = await self._open(
            "POST",
            "/agent/v1/exec",
            content=request.body(),
            headers=_JSON,
            timeout=_exec_timeout(request),
        )
        decoder = ExecStreamDecoder()
        chunks = response.aiter_bytes()
        try:
            while not decoder.finished:
                try:
                    chunk = await chunks.__anext__()
                except StopAsyncIteration:
                    for event in decoder.close():
                        yield event
                    return
                except httpx.HTTPError as exc:
                    raise transport_error(exc) from exc
                for event in decoder.feed(chunk):
                    yield event
        finally:
            # The stream is usually left before its end (right after the exit
            # event), so close the byte iterator instead of leaving it to the GC.
            if isinstance(chunks, AsyncGenerator):
                await chunks.aclose()
            await response.aclose()

    async def terminal(
        self,
        cmd: Union[str, Sequence[str], None] = None,
        *,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        cols: int = 80,
        rows: int = 24,
        ssl: Optional[SSLContext] = None,
    ) -> AsyncTerminal:
        """Opens an interactive terminal. ``cmd`` defaults to the user's shell.

        As with ``Sandbox.terminal``, the WebSocket does not go through
        ``http_client``; pass ``ssl`` to trust a private CA for it.

        Needs the ``websockets`` package (``pip install "farstar[terminal]"``)::

            async with await sandbox.terminal(cols=120, rows=40) as term:
                await term.write("ls\\n")
        """
        start = pty_start(cmd, cwd=cwd, env=env, cols=cols, rows=rows)
        url = websocket_url(self._url("/agent/v1/pty"))
        token = await self._bearer()
        try:
            return await open_async_terminal(url, token, start, ssl=ssl)
        except AuthenticationError:
            if self._control is None:
                if self._token_state.expired():
                    raise TokenExpiredError() from None
                raise
        return await open_async_terminal(url, await self._bearer(rejected=token), start, ssl=ssl)

    async def preview_url(
        self, port: int, *, token: Union[bool, str] = False, ttl: Optional[Duration] = None
    ) -> str:
        """The public URL of a port: ``<scheme>://<port>-<id>.<preview_domain>``.

        The scheme is the one the sandbox reports (``preview_scheme``): https,
        or http on an installation that serves previews without TLS.

        Previews need a token with the ports scope, sent as a Bearer header.
        ``token=True`` mints a ports-only token (valid for ``ttl``, default
        one hour) and puts it in the link, so it opens in a browser: the relay
        stores it in a cookie and redirects to the clean URL. Pass a string
        to embed a token you already have.
        """
        embedded: Optional[str] = None
        if isinstance(token, str):
            embedded = token
        elif token:
            embedded = (await self.create_token(PREVIEW_SCOPES, ttl=ttl)).token
        return preview_url(self._id, self._preview_domain, port, embedded, self._preview_scheme)

    # -- control plane -------------------------------------------------------

    async def create_token(
        self, scopes: Sequence[str] = SESSION_SCOPES, *, ttl: Optional[Duration] = None
    ) -> SandboxToken:
        """Mints a sandbox token with any of the "exec", "files", "ports" scopes."""
        return await self._require_control("minting a token").create_sandbox_token(
            self._id, scopes, ttl
        )

    async def refresh(self) -> SandboxInfo:
        """Fetches the sandbox's current record from the control plane."""
        control = self._require_control("refresh()")
        response = await control.call(
            m.SANDBOX_SERVICE, "GetSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    async def wait_until_running(
        self, timeout: Duration = 300, *, interval: float = 1.0
    ) -> SandboxInfo:
        """Polls until the sandbox is RUNNING, for sandboxes created with ``wait=False``."""
        interval = _poll_interval(interval)
        loop = asyncio.get_running_loop()
        deadline = loop.time() + duration_seconds(timeout)
        while True:
            info = await self.refresh()
            if info.state is SandboxState.RUNNING:
                return info
            failure = _terminal_failure(info)
            if failure is not None:
                raise failure
            remaining = deadline - loop.time()
            if remaining <= 0:
                raise WaitTimeoutError(
                    f"sandbox {self._id} is still {info.state.value} after {timeout!r}"
                )
            await asyncio.sleep(min(interval, remaining))

    async def stop(self) -> SandboxInfo:
        """Stops the sandbox, keeping its disk.

        Raises APIError with code ``failed_precondition`` when the provider
        cannot stop sandboxes.
        """
        control = self._require_control("stop()")
        response = await control.call(
            m.SANDBOX_SERVICE, "StopSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    async def start(self) -> SandboxInfo:
        """Starts a stopped sandbox."""
        control = self._require_control("start()")
        response = await control.call(
            m.SANDBOX_SERVICE, "StartSandbox", m.SandboxIDRequest(self._id).to_json()
        )
        return self._set_info(m.sandbox_from_response(response))

    async def snapshot(self, name: str = "") -> Snapshot:
        """Snapshots the sandbox. Restore with ``sandboxes.create(snapshot=...)``."""
        control = self._require_control("snapshot()")
        request = m.CreateSnapshotRequest(sandbox_id=self._id, name=name)
        return m.snapshot_from_response(
            await control.call(m.SANDBOX_SERVICE, "CreateSnapshot", request.to_json())
        )

    async def delete(self) -> None:
        """Deletes the sandbox at the provider. Deleting twice is not an error."""
        control = self._require_control("delete()")
        await control.call(
            m.SANDBOX_SERVICE, "DeleteSandbox", m.SandboxIDRequest(self._id).to_json()
        )

    async def close(self) -> None:
        """Releases the HTTP connections of a sandbox attached with ``connect``.

        Does not touch the sandbox itself.
        """
        if self._owns_http:
            await self._http.aclose()

    async def __aenter__(self) -> AsyncSandbox:
        return self

    async def __aexit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        # A sandbox attached with only a token cannot be deleted; just close.
        try:
            if self._control is not None:
                await self.delete()
        finally:
            await self.close()
