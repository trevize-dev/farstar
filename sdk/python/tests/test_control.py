"""Control plane: Connect JSON requests, responses and errors (sync and async)."""

import json
from datetime import datetime, timedelta, timezone

import httpx
import pytest

from farstar import (
    APIError,
    APIKeyRequiredError,
    AsyncFarstar,
    AuthenticationError,
    ConnectionHealth,
    ConnectionUsage,
    Farstar,
    FarstarError,
    NotFoundError,
    PermissionDeniedError,
    Resources,
    SandboxState,
    TransportError,
    Usage,
    WaitTimeoutError,
)

from .conftest import API, API_KEY, RELAY, SANDBOX_ID, in_future, sandbox_json


def test_create_sends_proto3_json_and_decodes_the_sandbox(h):
    h.fake.rpc(
        "SandboxService",
        "CreateSandbox",
        {"sandbox": sandbox_json(), "token": "tok-create", "tokenExpiresAt": in_future()},
    )
    sandbox = h.run(
        h.farstar().sandboxes.create(
            image="python:3.12",
            resources=Resources(cpu=2, memory_mb=4096),
            env={"A": "1"},
            labels={"team": "a"},
            connections=["e2b-main", "daytona"],
            lifetime="2h",
            auto_stop_after=timedelta(minutes=10),
            secrets=["github"],
            allowed_hosts=["registry.npmjs.org", "*.example.com"],
            idempotency_key="key-1",
        )
    )
    (request,) = h.fake.calls("/farstar.v1.SandboxService/CreateSandbox")
    assert request.method == "POST"
    assert request.headers["Content-Type"] == "application/json"
    assert request.headers["Authorization"] == f"Bearer {API_KEY}"
    assert request.headers["User-Agent"].startswith("farstar-python/")
    assert json.loads(request.content) == {
        "image": "python:3.12",
        "resources": {"cpu": 2, "memoryMb": 4096},
        "env": {"A": "1"},
        "labels": {"team": "a"},
        "connections": ["e2b-main", "daytona"],
        "lifetime": "7200s",
        "autoStopAfter": "600s",
        "secrets": ["github"],
        "allowedHosts": ["registry.npmjs.org", "*.example.com"],
        "idempotencyKey": "key-1",
    }

    assert sandbox.id == SANDBOX_ID
    assert sandbox.state is SandboxState.RUNNING
    assert sandbox.relay_url == RELAY
    assert sandbox.token == "tok-create"
    info = sandbox.info
    assert info.resources == Resources(cpu=2.0, memory_mb=4096)
    assert info.labels == {"team": "a"}
    assert info.created_at == datetime(2026, 1, 2, 3, 4, 5, 123456, tzinfo=timezone.utc)
    assert info.expires_at == datetime(2026, 1, 2, 5, 4, 5, tzinfo=timezone.utc)
    assert [a.error_kind for a in info.attempts] == ["capacity", ""]
    assert info.attempts[0].duration == timedelta(seconds=1.5)
    # A server older than these fields sends neither.
    assert info.allowed_hosts == []
    assert info.preview_scheme == "https"


def test_create_from_pool_snapshot_and_no_wait(h):
    h.fake.rpc(
        "SandboxService",
        "CreateSandbox",
        {"sandbox": sandbox_json(state="SANDBOX_STATE_PENDING", relayUrl="")},
    )
    sandbox = h.run(h.farstar().sandboxes.create(pool="warm", snapshot="snap_1", wait=False))
    assert h.fake.bodies("/CreateSandbox") == [
        {"snapshotId": "snap_1", "pool": "warm", "noWait": True}
    ]
    assert sandbox.state is SandboxState.PENDING
    assert sandbox.token is None
    with pytest.raises(FarstarError, match="no relay URL yet"):
        h.run(sandbox.exec("true"))


def test_allowed_hosts_are_reported(h):
    hosts = ["registry.npmjs.org", "*.example.com"]
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json(allowedHosts=hosts)})
    assert h.run(h.farstar().sandboxes.get(SANDBOX_ID)).info.allowed_hosts == hosts


def test_get_and_list_follow_pages(h):
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json(state="STOPPED")})

    def pages(request: httpx.Request) -> httpx.Response:
        token = json.loads(request.content).get("pageToken", "")
        if token == "":
            return httpx.Response(
                200, json={"sandboxes": [sandbox_json(id="sbxaaaaaa1")], "nextPageToken": "p2"}
            )
        return httpx.Response(200, json={"sandboxes": [sandbox_json(id="sbxbbbbbb2")]})

    h.fake.rpc("SandboxService", "ListSandboxes", pages)
    farstar = h.farstar()
    assert h.run(farstar.sandboxes.get(SANDBOX_ID)).state is SandboxState.STOPPED
    assert h.fake.bodies("/GetSandbox") == [{"id": SANDBOX_ID}]
    listed = h.run(farstar.sandboxes.list(labels={"team": "a"}, include_terminated=True))
    assert [s.id for s in listed] == ["sbxaaaaaa1", "sbxbbbbbb2"]
    assert h.fake.bodies("/ListSandboxes") == [
        {"labels": {"team": "a"}, "includeTerminated": True},
        {"labels": {"team": "a"}, "includeTerminated": True, "pageToken": "p2"},
    ]


def test_lifecycle(h):
    sandbox = h.created()
    h.fake.rpc("SandboxService", "StopSandbox", {"sandbox": sandbox_json(state="STOPPED")})
    h.fake.rpc("SandboxService", "StartSandbox", {"sandbox": sandbox_json()})
    h.fake.rpc(
        "SandboxService",
        "CreateSnapshot",
        {
            "snapshot": {
                "id": "snap_1",
                "name": "base",
                "sandboxId": SANDBOX_ID,
                "includesMemory": True,
                "createdAt": "2026-01-02T03:04:05Z",
            }
        },
    )
    h.fake.rpc("SandboxService", "DeleteSandbox", {})

    assert h.run(sandbox.stop()).state is SandboxState.STOPPED
    assert sandbox.state is SandboxState.STOPPED
    assert h.run(sandbox.start()).state is SandboxState.RUNNING
    snapshot = h.run(sandbox.snapshot("base"))
    assert (snapshot.id, snapshot.name, snapshot.includes_memory) == ("snap_1", "base", True)
    assert h.fake.bodies("/CreateSnapshot") == [{"sandboxId": SANDBOX_ID, "name": "base"}]
    h.run(sandbox.delete())
    assert h.fake.bodies("/DeleteSandbox") == [{"id": SANDBOX_ID}]


def test_context_manager_deletes_the_sandbox(h):
    sandbox = h.created()
    h.fake.rpc("SandboxService", "DeleteSandbox", {})
    if h.is_async:

        async def use() -> None:
            async with sandbox as entered:
                assert entered is sandbox

        h.run(use())
    else:
        with sandbox as entered:
            assert entered is sandbox
    assert h.fake.bodies("/DeleteSandbox") == [{"id": SANDBOX_ID}]


def test_wait_until_running(h):
    states = iter(["PENDING", "SANDBOX_STATE_PROVISIONING", "SANDBOX_STATE_RUNNING"])
    h.fake.rpc(
        "SandboxService",
        "GetSandbox",
        lambda request: httpx.Response(200, json={"sandbox": sandbox_json(state=next(states))}),
    )
    sandbox = h.created(sandbox=sandbox_json(state="SANDBOX_STATE_PENDING", relayUrl=""))
    assert sandbox.relay_url == ""
    info = h.run(sandbox.wait_until_running(interval=0.001))
    assert info.state is SandboxState.RUNNING
    assert sandbox.relay_url == RELAY  # picked up once the sandbox has a relay


def test_wait_until_running_fails_and_times_out(h):
    sandbox = h.created()
    h.fake.rpc(
        "SandboxService",
        "GetSandbox",
        {"sandbox": sandbox_json(state="SANDBOX_STATE_FAILED", error="no capacity anywhere")},
    )
    with pytest.raises(FarstarError, match="failed: no capacity anywhere"):
        h.run(sandbox.wait_until_running(interval=0.001))
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json(state="PENDING")})
    with pytest.raises(WaitTimeoutError, match="still pending"):
        h.run(sandbox.wait_until_running(0.01, interval=0.005))


def test_snapshots(h):
    h.fake.rpc("SandboxService", "ListSnapshots", {"snapshots": [{"id": "s1"}, {"id": "s2"}]})
    h.fake.rpc("SandboxService", "DeleteSnapshot", {})
    farstar = h.farstar()
    assert [s.id for s in h.run(farstar.snapshots.list())] == ["s1", "s2"]
    h.run(farstar.snapshots.delete("s1"))
    assert h.fake.bodies("/DeleteSnapshot") == [{"id": "s1"}]


def test_connections(h):
    connection = {
        "id": "conn_1",
        "name": "e2b-main",
        "provider": "e2b",
        "priority": 5,
        "capabilities": {
            "customImage": True,
            "stop": True,
            "maxLifetime": "86400s",
            "regions": ["eu", "us"],
        },
        "health": "CONNECTION_HEALTH_UNHEALTHY",
        "createdAt": "2026-01-02T03:04:05Z",
    }
    h.fake.rpc(
        "ConnectionService",
        "ListProviders",
        {"providers": [{"name": "e2b", "credentialKeys": ["api_key"]}]},
    )
    h.fake.rpc("ConnectionService", "CreateConnection", {"connection": connection})
    h.fake.rpc("ConnectionService", "ListConnections", {"connections": [connection]})
    h.fake.rpc("ConnectionService", "UpdateConnection", {"connection": connection})
    h.fake.rpc("ConnectionService", "DeleteConnection", {})
    h.fake.rpc(
        "ConnectionService",
        "TestConnection",
        {
            "ok": False,
            "steps": [
                {"name": "create", "ok": True, "duration": "2s"},
                {"name": "exec", "error": "boom"},
            ],
        },
    )
    connections = h.farstar().connections

    assert h.run(connections.providers())[0].credential_keys == ["api_key"]
    created = h.run(
        connections.create(name="e2b-main", provider="e2b", credentials={"api_key": "k"})
    )
    assert h.fake.bodies("/CreateConnection") == [
        {"name": "e2b-main", "provider": "e2b", "credentials": {"api_key": "k"}}
    ]
    assert created.health is ConnectionHealth.UNHEALTHY
    assert created.capabilities.custom_image and not created.capabilities.snapshot
    assert created.capabilities.max_lifetime == timedelta(days=1)
    assert created.capabilities.regions == ["eu", "us"]
    assert h.run(connections.list()) == [created]

    # A provider that reads no credentials is connected without any.
    h.run(connections.create(name="local", provider="docker"))
    assert h.fake.bodies("/CreateConnection")[1] == {"name": "local", "provider": "docker"}

    # priority=0 is a real value (optional int32) and must be sent; None is omitted.
    h.run(connections.update("conn_1", priority=0))
    h.run(connections.update("conn_1", credentials={"api_key": "new"}))
    assert h.fake.bodies("/UpdateConnection") == [
        {"id": "conn_1", "priority": 0},
        {"id": "conn_1", "credentials": {"api_key": "new"}},
    ]
    h.run(connections.delete("conn_1"))
    result = h.run(connections.test("conn_1", image="alpine"))
    assert h.fake.bodies("/TestConnection") == [{"id": "conn_1", "image": "alpine"}]
    assert not result.ok
    assert [(s.name, s.ok, s.error) for s in result.steps] == [
        ("create", True, ""),
        ("exec", False, "boom"),
    ]


def test_usage(h):
    h.fake.rpc(
        "UsageService",
        "GetUsage",
        {
            "start": "2026-01-01T00:00:00Z",
            "end": "2026-02-01T00:00:00Z",
            "sandboxSeconds": "45090",  # int64 is a string in proto3 JSON
            "sandboxes": 7,
            "connections": [
                {
                    "connectionId": "conn_1",
                    "provider": "e2b",
                    "sandboxSeconds": "45000",
                    "sandboxes": 6,
                },
                {"connectionId": "conn_2", "provider": "docker", "sandboxSeconds": 90},
            ],
        },
    )
    farstar = h.farstar()
    start = datetime(2026, 1, 1, tzinfo=timezone.utc)
    end = datetime(2026, 2, 1, 1, 0, 0, 500000, tzinfo=timezone(timedelta(hours=1)))
    usage = h.run(farstar.usage.get(start=start, end=end))
    assert usage == Usage(
        start=start,
        end=datetime(2026, 2, 1, tzinfo=timezone.utc),
        sandbox_seconds=45090,
        sandboxes=7,
        connections=[
            ConnectionUsage("conn_1", "e2b", sandbox_seconds=45000, sandboxes=6),
            ConnectionUsage("conn_2", "docker", sandbox_seconds=90, sandboxes=0),
        ],
    )
    # Without a period, the server picks the last 30 days.
    h.run(farstar.usage.get())
    (request, _) = h.fake.calls("/farstar.v1.UsageService/GetUsage")
    assert request.headers["Authorization"] == f"Bearer {API_KEY}"
    assert h.fake.bodies("/GetUsage") == [
        {"start": "2026-01-01T00:00:00Z", "end": "2026-02-01T00:00:00.500000Z"},
        {},
    ]


def test_secrets_and_pools(h):
    secret = {
        "name": "github",
        "hosts": ["api.github.com"],
        "env": "GITHUB_TOKEN",
        "placeholder": "fsp_x",
        "updatedAt": "2026-01-02T03:04:05Z",
    }
    pool = {
        "name": "warm",
        "connectionId": "conn_1",
        "image": "python:3.12",
        "resources": {"cpu": 1.5},
        "size": 3,
        "ready": 2,
        "maxAge": "1800s",
    }
    h.fake.rpc("SecretService", "PutSecret", {"secret": secret})
    h.fake.rpc("SecretService", "ListSecrets", {"secrets": [secret]})
    h.fake.rpc("SecretService", "DeleteSecret", {})
    h.fake.rpc("PoolService", "PutPool", {"pool": pool})
    h.fake.rpc("PoolService", "ListPools", {"pools": [pool]})
    h.fake.rpc("PoolService", "DeletePool", {})
    farstar = h.farstar()

    put = h.run(
        farstar.secrets.put("github", "ghp_x", hosts=["api.github.com"], env="GITHUB_TOKEN")
    )
    assert h.fake.bodies("/PutSecret") == [
        {"name": "github", "value": "ghp_x", "hosts": ["api.github.com"], "env": "GITHUB_TOKEN"}
    ]
    assert (put.placeholder, put.hosts) == ("fsp_x", ["api.github.com"])
    assert h.run(farstar.secrets.list()) == [put]
    h.run(farstar.secrets.delete("github"))
    assert h.fake.bodies("/DeleteSecret") == [{"name": "github"}]

    made = h.run(
        farstar.pools.put(
            "warm",
            connection="e2b-main",
            image="python:3.12",
            size=3,
            resources=Resources(cpu=1.5),
            max_age="30m",
        )
    )
    assert h.fake.bodies("/PutPool") == [
        {
            "name": "warm",
            "connection": "e2b-main",
            "image": "python:3.12",
            "resources": {"cpu": 1.5},
            "size": 3,
            "maxAge": "1800s",
        }
    ]
    assert (made.ready, made.size, made.max_age) == (2, 3, timedelta(minutes=30))
    assert made.resources == Resources(cpu=1.5)
    assert h.run(farstar.pools.list()) == [made]
    h.run(farstar.pools.delete("warm"))
    assert h.fake.bodies("/DeletePool") == [{"name": "warm"}]


@pytest.mark.parametrize(
    ("status", "body", "error", "code"),
    [
        (
            401,
            {"code": "unauthenticated", "message": "bad key"},
            AuthenticationError,
            "unauthenticated",
        ),
        (
            403,
            {"code": "permission_denied", "message": "no"},
            PermissionDeniedError,
            "permission_denied",
        ),
        (404, {"code": "not_found", "message": "no such sandbox"}, NotFoundError, "not_found"),
        (
            400,
            {"code": "failed_precondition", "message": "provider cannot stop"},
            APIError,
            "failed_precondition",
        ),
        (
            429,
            {"code": "resource_exhausted", "message": "slow down"},
            APIError,
            "resource_exhausted",
        ),
        (502, "<html>bad gateway</html>", APIError, "unavailable"),
        (500, "", APIError, "unknown"),
    ],
)
def test_error_mapping(h, status, body, error, code):
    def reply(request: httpx.Request) -> httpx.Response:
        if isinstance(body, str):
            return httpx.Response(status, text=body)
        return httpx.Response(status, json=body)

    h.fake.rpc("SandboxService", "GetSandbox", reply)
    with pytest.raises(error) as info:
        h.run(h.farstar().sandboxes.get("sbxmissing1"))
    assert type(info.value) is error
    assert isinstance(info.value, FarstarError)
    assert (info.value.code, info.value.status) == (code, status)
    if isinstance(body, dict):
        assert info.value.message == body["message"]
        assert str(info.value) == f"{code}: {body['message']}"


def test_transport_errors_are_wrapped(h):
    def boom(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused")

    h.fake.rpc("SandboxService", "GetSandbox", boom)
    with pytest.raises(TransportError, match="connection refused"):
        h.run(h.farstar().sandboxes.get(SANDBOX_ID))


def test_api_key_and_base_url_come_from_the_environment(monkeypatch):
    monkeypatch.delenv("FARSTAR_API_KEY", raising=False)
    monkeypatch.delenv("FARSTAR_API_URL", raising=False)
    for cls in (Farstar, AsyncFarstar):
        with pytest.raises(APIKeyRequiredError):
            cls()
    monkeypatch.setenv("FARSTAR_API_KEY", "fsk_env")
    assert Farstar().base_url == "https://api.farstar.sh"
    monkeypatch.setenv("FARSTAR_API_URL", "https://farstar.internal/")
    assert Farstar().base_url == "https://farstar.internal"
    assert AsyncFarstar(base_url=API).base_url == API


def test_environment_api_key_is_sent(monkeypatch):
    monkeypatch.setenv("FARSTAR_API_KEY", "fsk_env")
    seen = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["Authorization"])
        return httpx.Response(200, json={})

    with Farstar(
        base_url=API, http_client=httpx.Client(transport=httpx.MockTransport(handler))
    ) as f:
        assert f.pools.list() == []
    assert seen == ["Bearer fsk_env"]


def test_secret_versions_references_and_stores(h):
    from farstar import SecretReference

    secret = {
        "name": "github",
        "hosts": ["api.github.com"],
        "placeholder": "fsp_x",
        "headerName": "Authorization",
        "headerFormat": "HEADER_FORMAT_BEARER",
        "reference": {"store": "vault", "path": "ci/github", "key": "token"},
    }
    h.fake.rpc("SecretService", "PutSecret", {"secret": secret})
    h.fake.rpc(
        "SecretService",
        "ListSecretVersions",
        {"versions": [{"version": 2, "current": True}, {"version": 1}]},
    )
    h.fake.rpc("SecretService", "RollbackSecret", {"secret": {"name": "github", "version": 3}})
    h.fake.rpc("SecretService", "DeleteSecretVersion", {})
    h.fake.rpc(
        "SecretStoreService",
        "PutSecretStore",
        {
            "store": {
                "name": "vault",
                "kind": "vault",
                "vault": {"address": "https://v"},
                "cacheTtl": "30s",
            }
        },
    )
    h.fake.rpc("SecretStoreService", "TestSecretStore", {"ok": False, "error": "vault: refused"})
    farstar = h.farstar()

    put = h.run(
        farstar.secrets.put(
            "github",
            hosts=["api.github.com"],
            reference=SecretReference(store="vault", path="ci/github", key="token"),
            header_format="bearer",
        )
    )
    assert h.fake.bodies("/PutSecret") == [
        {
            "name": "github",
            "hosts": ["api.github.com"],
            "headerFormat": "HEADER_FORMAT_BEARER",
            "reference": {"store": "vault", "path": "ci/github", "key": "token"},
        }
    ]
    assert put.reference == SecretReference(store="vault", path="ci/github", key="token")
    assert put.header_format == "bearer"
    versions = h.run(farstar.secrets.versions("github"))
    assert [(v.version, v.current) for v in versions] == [(2, True), (1, False)]
    assert h.run(farstar.secrets.rollback("github", 1)).version == 3
    h.run(farstar.secrets.delete_version("github", 1))
    assert h.fake.bodies("/DeleteSecretVersion") == [{"name": "github", "version": 1}]

    store = h.run(
        farstar.secret_stores.put_vault(
            "vault", address="https://v", role_id="r", secret_id="s", cache_ttl="30s"
        )
    )
    assert h.fake.bodies("/PutSecretStore") == [
        {
            "name": "vault",
            "vault": {"address": "https://v", "authMethod": "approle"},
            "cacheTtl": "30s",
            "vaultCredentials": {"roleId": "r", "secretId": "s"},
        }
    ]
    assert store.cache_ttl is not None and store.cache_ttl.total_seconds() == 30
    result = h.run(farstar.secret_stores.test("vault"))
    assert (result.ok, result.error) == (False, "vault: refused")
