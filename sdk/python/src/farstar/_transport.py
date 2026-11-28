"""HTTP plumbing: the Connect JSON control-plane transport, sync and async."""

from __future__ import annotations

from typing import Dict, Mapping, Optional, Sequence

import httpx

from . import _messages as m
from ._version import __version__
from ._wire import Duration, JSONObject, JSONValue, dumps, get_str, loads_object
from .errors import APIError, TransportError, api_error, code_for_status
from .types import SandboxToken, sandbox_token_from_json

DEFAULT_BASE_URL = "https://api.farstar.sh"
DEFAULT_TIMEOUT = httpx.Timeout(60.0, connect=10.0)
# CreateSandbox waits for the sandbox to be RUNNING, and TestConnection runs a
# whole probe, so those calls get far longer than the default.
LONG_CALL_TIMEOUT = httpx.Timeout(600.0, connect=10.0)
USER_AGENT = f"farstar-python/{__version__}"


def transport_error(exc: httpx.HTTPError) -> TransportError:
    return TransportError(f"{type(exc).__name__}: {exc}" if str(exc) else type(exc).__name__)


def _control_headers(api_key: str) -> Dict[str, str]:
    return {
        "Content-Type": "application/json",
        # Connect servers may refuse unary calls that do not name the protocol version.
        "Connect-Protocol-Version": "1",
        "Authorization": f"Bearer {api_key}",
        "User-Agent": USER_AGENT,
    }


def connect_error(status: int, body: bytes) -> APIError:
    """Decodes a Connect error: ``{"code": "...", "message": "..."}`` with a non-200 status."""
    obj = loads_object(body)
    code = get_str(obj, "code") or code_for_status(status)
    message = get_str(obj, "message")
    if not message and not obj:
        message = body.decode("utf-8", errors="replace").strip()[:500]
    return api_error(message or f"HTTP {status}", code=code, status=status)


def _decode(response: httpx.Response) -> JSONObject:
    if response.status_code != 200:
        raise connect_error(response.status_code, response.content)
    return loads_object(response.content)


def _token_request(
    sandbox_id: str, scopes: Sequence[str], ttl: Optional[Duration]
) -> Dict[str, JSONValue]:
    return m.CreateSandboxTokenRequest(sandbox_id=sandbox_id, scopes=scopes, ttl=ttl).to_json()


class ControlPlane:
    """Calls control-plane methods: POST {base_url}/farstar.v1.<Service>/<Method>."""

    def __init__(self, http: httpx.Client, base_url: str, api_key: str) -> None:
        self.http = http
        self.base_url = base_url.rstrip("/")
        self._headers = _control_headers(api_key)

    def call(
        self,
        service: str,
        method: str,
        request: Mapping[str, JSONValue],
        *,
        timeout: Optional[httpx.Timeout] = None,
    ) -> JSONObject:
        try:
            response = self.http.post(
                f"{self.base_url}/{service}/{method}",
                content=dumps(request),
                headers=self._headers,
                timeout=timeout or DEFAULT_TIMEOUT,
            )
        except httpx.HTTPError as exc:
            raise transport_error(exc) from exc
        return _decode(response)

    def create_sandbox_token(
        self, sandbox_id: str, scopes: Sequence[str], ttl: Optional[Duration] = None
    ) -> SandboxToken:
        request = _token_request(sandbox_id, scopes, ttl)
        return sandbox_token_from_json(self.call(m.SANDBOX_SERVICE, "CreateSandboxToken", request))


class AsyncControlPlane:
    """Async twin of ControlPlane."""

    def __init__(self, http: httpx.AsyncClient, base_url: str, api_key: str) -> None:
        self.http = http
        self.base_url = base_url.rstrip("/")
        self._headers = _control_headers(api_key)

    async def call(
        self,
        service: str,
        method: str,
        request: Mapping[str, JSONValue],
        *,
        timeout: Optional[httpx.Timeout] = None,
    ) -> JSONObject:
        try:
            response = await self.http.post(
                f"{self.base_url}/{service}/{method}",
                content=dumps(request),
                headers=self._headers,
                timeout=timeout or DEFAULT_TIMEOUT,
            )
        except httpx.HTTPError as exc:
            raise transport_error(exc) from exc
        return _decode(response)

    async def create_sandbox_token(
        self, sandbox_id: str, scopes: Sequence[str], ttl: Optional[Duration] = None
    ) -> SandboxToken:
        request = _token_request(sandbox_id, scopes, ttl)
        return sandbox_token_from_json(
            await self.call(m.SANDBOX_SERVICE, "CreateSandboxToken", request)
        )
