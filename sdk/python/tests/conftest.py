"""Test harness: one fake backend and a driver that runs every test against
both the sync and the async client."""

from __future__ import annotations

import asyncio
import base64
import inspect
import json
from datetime import datetime, timedelta, timezone
from typing import Any, AsyncIterator, Callable, Dict, Iterator, List, Optional, Tuple

import httpx
import pytest

from farstar import AsyncFarstar, AsyncSandbox, Farstar, Sandbox

API = "https://api.test"
RELAY = "https://relay.test"
SANDBOX_ID = "sbx0000001"
API_KEY = "fsk_test"

Route = Callable[[httpx.Request], httpx.Response]


def rfc3339(when: datetime) -> str:
    return when.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def in_future(seconds: float = 3600) -> str:
    return rfc3339(datetime.now(timezone.utc) + timedelta(seconds=seconds))


def signed_token(exp: float, sandbox: str = SANDBOX_ID) -> str:
    """A token in the real "fst1.<claims>.<signature>" shape (signature is fake)."""
    claims = json.dumps({"sub": sandbox, "scp": ["exec", "files", "ports"], "exp": int(exp)})
    payload = base64.urlsafe_b64encode(claims.encode()).rstrip(b"=").decode()
    return f"fst1.{payload}.c2ln"


def sandbox_json(**overrides: Any) -> Dict[str, Any]:
    out: Dict[str, Any] = {
        "id": SANDBOX_ID,
        "state": "SANDBOX_STATE_RUNNING",
        "connectionId": "conn_1",
        "provider": "e2b",
        "providerSandboxId": "prov-1",
        "image": "python:3.12",
        "region": "eu",
        "resources": {"cpu": 2, "memoryMb": 4096},
        "labels": {"team": "a"},
        "createdAt": "2026-01-02T03:04:05.123456789Z",
        "expiresAt": "2026-01-02T05:04:05Z",
        "relayUrl": RELAY,
        "previewDomain": "preview.test",
        "attempts": [
            {
                "connectionId": "conn_0",
                "provider": "daytona",
                "error": "no capacity",
                "errorKind": "capacity",
                "duration": "1.500s",
            },
            {"connectionId": "conn_1", "provider": "e2b", "duration": "3s"},
        ],
    }
    out.update(overrides)
    return out


class Fake:
    """A fake control plane and relay behind one httpx mock transport."""

    def __init__(self, is_async: bool) -> None:
        self.is_async = is_async
        self.requests: List[httpx.Request] = []
        self.routes: Dict[Tuple[str, str], Route] = {}
        self.minted: List[Dict[str, Any]] = []
        self.valid_tokens = {"tok-create"}
        self.rpc("SandboxService", "CreateSandboxToken", self._mint)

    # -- routing -------------------------------------------------------------

    def on(self, method: str, url: str, route: Route) -> None:
        self.routes[(method, url)] = route

    def rpc(self, service: str, method: str, reply: Any) -> None:
        """Registers a control-plane method; reply is a JSON object or a route."""
        route = reply if callable(reply) else (lambda request: httpx.Response(200, json=reply))
        self.on("POST", f"{API}/farstar.v1.{service}/{method}", route)

    def relay(self, method: str, path: str, reply: Route, *, sandbox: str = SANDBOX_ID) -> None:
        """Registers a relay route that first checks the bearer token."""

        def route(request: httpx.Request) -> httpx.Response:
            token = request.headers.get("Authorization", "").replace("Bearer ", "")
            if token not in self.valid_tokens:
                return httpx.Response(401, json={"error": "a valid sandbox token is required"})
            return reply(request)

        self.on(method, f"{RELAY}/v1/sandboxes/{sandbox}{path}", route)

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        url = str(request.url.copy_with(query=None))
        route = self.routes.get((request.method, url))
        if route is None:
            return httpx.Response(404, json={"code": "unimplemented", "message": f"no route {url}"})
        return route(request)

    def _mint(self, request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        self.minted.append(body)
        token = f"tok-{len(self.minted)}"
        self.valid_tokens.add(token)
        return httpx.Response(200, json={"token": token, "expiresAt": in_future()})

    # -- helpers -------------------------------------------------------------

    def stream(self, chunks: List[bytes], status: int = 200) -> httpx.Response:
        """A response whose body arrives in exactly these chunks."""
        if self.is_async:

            async def agen() -> AsyncIterator[bytes]:
                for chunk in chunks:
                    yield chunk

            return httpx.Response(status, content=agen())

        def gen() -> Iterator[bytes]:
            yield from chunks

        return httpx.Response(status, content=gen())

    def calls(self, suffix: str) -> List[httpx.Request]:
        return [r for r in self.requests if r.url.path.endswith(suffix)]

    def bodies(self, suffix: str) -> List[Any]:
        return [json.loads(r.content) for r in self.calls(suffix)]


class Harness:
    """Runs the same test body against the sync or the async client."""

    def __init__(self, kind: str) -> None:
        self.kind = kind
        self.is_async = kind == "async"
        self.fake = Fake(self.is_async)
        self.loop = asyncio.new_event_loop()
        self._closers: List[Callable[[], Any]] = []

    def http(self) -> Any:
        transport = httpx.MockTransport(self.fake)
        if self.is_async:
            client: Any = httpx.AsyncClient(transport=transport)
            self._closers.append(client.aclose)
        else:
            client = httpx.Client(transport=transport)
            self._closers.append(client.close)
        return client

    def farstar(self, http: bool = True) -> Any:
        cls: Any = AsyncFarstar if self.is_async else Farstar
        return cls(api_key=API_KEY, base_url=API, http_client=self.http() if http else None)

    def connect(self, token: str = "tok-create", **kwargs: Any) -> Any:
        cls: Any = AsyncSandbox if self.is_async else Sandbox
        kwargs.setdefault("relay_url", RELAY)
        kwargs.setdefault("http_client", self.http())
        return cls.connect(id=SANDBOX_ID, token=token, **kwargs)

    def created(self, **response: Any) -> Any:
        """A sandbox handle as returned by sandboxes.create()."""
        reply = {"sandbox": sandbox_json(), "token": "tok-create", "tokenExpiresAt": in_future()}
        reply.update(response)
        self.fake.rpc("SandboxService", "CreateSandbox", reply)
        return self.run(self.farstar().sandboxes.create(image="python:3.12"))

    def run(self, value: Any) -> Any:
        """Awaits coroutines; returns plain values unchanged."""
        if inspect.isawaitable(value):

            async def wrap() -> Any:
                return await value

            return self.loop.run_until_complete(wrap())
        return value

    def items(self, iterable: Any, limit: Optional[int] = None) -> List[Any]:
        """Collects a sync or async iterator."""
        if hasattr(iterable, "__aiter__"):

            async def collect() -> List[Any]:
                out = []
                async for item in iterable:
                    out.append(item)
                    if limit is not None and len(out) >= limit:
                        await iterable.aclose()
                        break
                return out

            return self.loop.run_until_complete(collect())
        out = []
        for item in iterable:
            out.append(item)
            if limit is not None and len(out) >= limit:
                iterable.close()
                break
        return out

    def close(self) -> None:
        for closer in self._closers:
            self.run(closer())
        # As asyncio.run() does: finalize async generators before closing the loop.
        self.loop.run_until_complete(self.loop.shutdown_asyncgens())
        self.loop.close()


@pytest.fixture(params=["sync", "async"])
def h(request: pytest.FixtureRequest) -> Iterator[Harness]:
    harness = Harness(request.param)
    yield harness
    harness.close()
