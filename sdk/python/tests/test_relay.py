"""Relay: exec, files, token refresh, errors and previews (sync and async)."""

import base64
import json
import time
from datetime import datetime, timezone
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest

from farstar import (
    APIError,
    APIKeyRequiredError,
    AuthenticationError,
    CommandError,
    CommandTimeoutError,
    ExecError,
    FarstarError,
    NotFoundError,
    PermissionDeniedError,
    SandboxNotConnectedError,
    TokenExpiredError,
)

from .conftest import RELAY, SANDBOX_ID, in_future, sandbox_json, signed_token
from .test_exec_stream import STREAM, line


def exec_route(h, chunks):
    h.fake.relay("POST", "/agent/v1/exec", lambda request: h.fake.stream(chunks))


# -- exec --------------------------------------------------------------------


def test_exec_collects_output(h):
    exec_route(h, [STREAM])
    result = h.run(
        h.connect().exec("pytest -q", cwd="/work", env={"CI": "1"}, stdin=b"in", timeout="2m")
    )
    assert (result.stdout, result.exit_code) == ("hello wörld\n", 3)
    assert result.stderr_bytes == b"\xff\x00warn\n"
    (request,) = h.fake.calls("/agent/v1/exec")
    assert str(request.url) == f"{RELAY}/v1/sandboxes/{SANDBOX_ID}/agent/v1/exec"
    assert request.headers["Authorization"] == "Bearer tok-create"
    assert json.loads(request.content) == {
        "cmd": ["sh", "-c", "pytest -q"],
        "cwd": "/work",
        "env": {"CI": "1"},
        "stdin": base64.b64encode(b"in").decode(),
        "timeout_seconds": 120,
    }


def test_exec_list_runs_without_a_shell(h):
    exec_route(h, [line(type="exit", code=0)])
    assert h.run(h.connect().exec(["make", "build"])).ok
    assert h.fake.bodies("/agent/v1/exec") == [{"cmd": ["make", "build"]}]


@pytest.mark.parametrize("size", [1, 2, 3, 7, 64])
def test_exec_stream_survives_chunk_boundaries_inside_json_lines(h, size):
    exec_route(h, [STREAM[i : i + size] for i in range(0, len(STREAM), size)])
    events = h.items(h.connect().exec_stream(["make"]))
    assert [(e.type, e.data, e.exit_code) for e in events] == [
        ("stdout", b"hello ", None),
        ("stderr", b"\xff\x00warn\n", None),
        ("stdout", "wörld\n".encode(), None),
        ("exit", b"", 3),
    ]


def test_exec_stream_can_be_abandoned(h):
    exec_route(h, [line(type="stdout", data=b"1"), line(type="stdout", data=b"2"), STREAM])
    events = h.items(h.connect().exec_stream("yes"), limit=1)
    assert [e.data for e in events] == [b"1"]


def test_exec_error_event(h):
    exec_route(h, [line(type="stdout", data=b"x"), line(type="error", message="fork/exec: nope")])
    with pytest.raises(ExecError, match="fork/exec: nope"):
        h.run(h.connect().exec(["/nope"]))


@pytest.mark.parametrize(
    "event",
    [
        {"message": "killed after 1s", "reason": "timeout"},
        {"message": "command timed out"},  # an agent older than the reason field
    ],
)
def test_exec_timeout(h, event):
    exec_route(h, [line(type="error", **event)])
    with pytest.raises(CommandTimeoutError) as info:
        h.run(h.connect().exec("sleep 60", timeout=1))
    assert isinstance(info.value, FarstarError)


def test_exec_truncated_stream(h):
    exec_route(h, [line(type="stdout", data=b"x"), b'{"type":"std'])
    with pytest.raises(ExecError):
        h.run(h.connect().exec("x"))


def test_exec_check(h):
    exec_route(h, [STREAM])
    with pytest.raises(CommandError) as info:
        h.run(h.connect().exec("false", check=True))
    assert info.value.result.exit_code == 3
    assert info.value.result.stdout == "hello wörld\n"


# -- files -------------------------------------------------------------------


def test_files_round_trip(h):
    store = {}

    def put(request: httpx.Request) -> httpx.Response:
        store[request.url.params["path"]] = (request.content, request.url.params["mode"])
        return httpx.Response(204)

    def get(request: httpx.Request) -> httpx.Response:
        path = request.url.params["path"]
        if path not in store:
            return httpx.Response(404, json={"error": f"open {path}: no such file or directory"})
        return httpx.Response(200, content=store[path][0])

    def delete(request: httpx.Request) -> httpx.Response:
        store.pop(request.url.params["path"], None)
        return httpx.Response(204)

    listing = [
        {
            "name": "a.bin",
            "size": 3,
            "mode": 0o600,
            "is_dir": False,
            "mod_time": "2026-01-02T03:04:05.123456789+01:00",
        },
        {
            "name": "sub",
            "size": 64,
            "mode": 0o755,
            "is_dir": True,
            "mod_time": "2026-01-02T03:04:05Z",
        },
    ]
    h.fake.relay("PUT", "/agent/v1/files", put)
    h.fake.relay("GET", "/agent/v1/files", get)
    h.fake.relay("DELETE", "/agent/v1/files", delete)
    h.fake.relay("GET", "/agent/v1/files/list", lambda r: httpx.Response(200, json=listing))
    files = h.connect().files

    h.run(files.write("/work/dir with space/a.bin", b"\x00\x01\xff", mode=0o600))
    h.run(files.write("/work/note.txt", "héllo"))
    assert store == {
        "/work/dir with space/a.bin": (b"\x00\x01\xff", "600"),
        "/work/note.txt": ("héllo".encode(), "644"),
    }
    assert h.run(files.read("/work/dir with space/a.bin")) == b"\x00\x01\xff"
    assert h.run(files.read_text("/work/note.txt")) == "héllo"

    entries = h.run(files.list("/work"))
    assert h.fake.calls("/agent/v1/files/list")[0].url.params["path"] == "/work"
    assert [(e.name, e.size, e.mode, e.is_dir) for e in entries] == [
        ("a.bin", 3, 0o600, False),
        ("sub", 64, 0o755, True),
    ]
    assert entries[0].modified_at == datetime(2026, 1, 2, 2, 4, 5, 123456, tzinfo=timezone.utc)

    h.run(files.remove("/work/note.txt"))
    with pytest.raises(NotFoundError, match="no such file"):
        h.run(files.read("/work/note.txt"))
    with pytest.raises(ValueError):
        h.run(files.write("/x", b"", mode=0o7777))


def test_status_and_agent_info(h):
    h.fake.relay(
        "GET",
        "/status",
        lambda r: httpx.Response(200, json={"connected": True, "classes": ["control", "data"]}),
    )
    h.fake.relay(
        "GET",
        "/agent/v1/info",
        lambda r: httpx.Response(
            200, json={"version": "1.2.3", "hostname": "box", "os": "linux", "arch": "amd64"}
        ),
    )
    sandbox = h.connect()
    status = h.run(sandbox.status())
    assert status.connected and status.classes == ["control", "data"]
    info = h.run(sandbox.agent_info())
    assert (info.version, info.hostname, info.os, info.arch) == ("1.2.3", "box", "linux", "amd64")


# -- errors ------------------------------------------------------------------


@pytest.mark.parametrize(
    ("status", "body", "error", "code"),
    [
        (403, {"error": "token lacks the files scope"}, PermissionDeniedError, "permission_denied"),
        (404, {"error": "open /x: no such file or directory"}, NotFoundError, "not_found"),
        (
            503,
            {"error": "sandbox agent is not connected to this relay"},
            SandboxNotConnectedError,
            "unavailable",
        ),
        (400, {"error": "path must be absolute"}, APIError, "invalid_argument"),
        (502, {"error": "nothing is listening"}, APIError, "unavailable"),
        (500, "plain text failure", APIError, "unknown"),
    ],
)
def test_relay_error_mapping(h, status, body, error, code):
    def reply(request: httpx.Request) -> httpx.Response:
        if isinstance(body, str):
            return httpx.Response(status, text=body)
        return httpx.Response(status, json=body)

    h.fake.relay("GET", "/agent/v1/files", reply)
    h.fake.relay("POST", "/agent/v1/exec", reply)
    sandbox = h.connect()
    expected = body if isinstance(body, str) else body["error"]
    for call in (lambda: sandbox.files.read("/x"), lambda: sandbox.exec("true")):
        with pytest.raises(error) as info:
            h.run(call())
        assert type(info.value) is error
        assert (info.value.code, info.value.status, info.value.message) == (code, status, expected)


# -- token refresh -----------------------------------------------------------


def test_token_from_create_is_used_without_minting(h):
    exec_route(h, [line(type="exit", code=0)])
    sandbox = h.created()
    h.run(sandbox.exec("true"))
    assert h.fake.minted == []
    assert h.fake.calls("/agent/v1/exec")[0].headers["Authorization"] == "Bearer tok-create"


def test_expired_token_is_refreshed_before_the_request(h):
    exec_route(h, [line(type="exit", code=0)])
    sandbox = h.created(tokenExpiresAt=in_future(-5))
    h.run(sandbox.exec("true"))
    h.run(sandbox.exec("true"))
    # One mint with the session scopes, reused by the second call.
    assert h.fake.minted == [{"sandboxId": SANDBOX_ID, "scopes": ["exec", "files", "ports"]}]
    assert [r.headers["Authorization"] for r in h.fake.calls("/agent/v1/exec")] == [
        "Bearer tok-1",
        "Bearer tok-1",
    ]
    assert sandbox.token == "tok-1"
    assert sandbox.token_expires_at > datetime.now(timezone.utc)


def test_token_about_to_expire_is_refreshed(h):
    exec_route(h, [line(type="exit", code=0)])
    sandbox = h.created(tokenExpiresAt=in_future(20))  # inside the refresh margin
    h.run(sandbox.exec("true"))
    assert len(h.fake.minted) == 1


def test_sandbox_from_get_mints_its_token_on_first_use(h):
    from .conftest import sandbox_json

    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json()})
    h.fake.relay("GET", "/agent/v1/files", lambda r: httpx.Response(200, content=b"data"))
    sandbox = h.run(h.farstar().sandboxes.get(SANDBOX_ID))
    assert h.fake.minted == []
    assert h.run(sandbox.files.read("/f")) == b"data"
    assert len(h.fake.minted) == 1


def test_relay_401_refreshes_once_and_retries(h):
    exec_route(h, [STREAM])
    h.fake.relay("PUT", "/agent/v1/files", lambda r: httpx.Response(204))
    sandbox = h.created()
    h.fake.valid_tokens.discard("tok-create")  # revoked or expired early, clocks disagree

    assert h.run(sandbox.exec("true")).exit_code == 3
    assert [r.headers["Authorization"] for r in h.fake.calls("/agent/v1/exec")] == [
        "Bearer tok-create",
        "Bearer tok-1",
    ]
    # The retry resends the body, and later calls keep the new token.
    h.run(sandbox.files.write("/f", b"payload"))
    assert [r.content for r in h.fake.calls("/agent/v1/files")] == [b"payload"]
    assert len(h.fake.minted) == 1


def test_relay_401_after_refresh_is_an_authentication_error(h):
    h.fake.on(
        "POST",
        f"{RELAY}/v1/sandboxes/{SANDBOX_ID}/agent/v1/exec",
        lambda r: httpx.Response(401, json={"error": "a valid sandbox token is required"}),
    )
    sandbox = h.created()
    with pytest.raises(AuthenticationError) as info:
        h.run(sandbox.exec("true"))
    assert type(info.value) is AuthenticationError
    assert len(h.fake.calls("/agent/v1/exec")) == 2  # one retry, no loop
    assert len(h.fake.minted) == 1


def test_refresh_failure_surfaces_the_control_plane_error(h):
    h.fake.rpc(
        "SandboxService",
        "CreateSandboxToken",
        lambda r: httpx.Response(404, json={"code": "not_found", "message": "sandbox is gone"}),
    )
    sandbox = h.created(tokenExpiresAt=in_future(-5))
    with pytest.raises(NotFoundError, match="sandbox is gone"):
        h.run(sandbox.exec("true"))


def test_connect_with_expired_token_raises_token_expired_without_a_request(h):
    sandbox = h.connect(token=signed_token(time.time() - 10))
    assert sandbox.token_expires_at < datetime.now(timezone.utc)
    for call in (lambda: sandbox.exec("true"), lambda: sandbox.files.read("/f")):
        with pytest.raises(TokenExpiredError, match="no API key") as info:
            h.run(call())
        assert isinstance(info.value, AuthenticationError)
        assert (info.value.code, info.value.status) == ("unauthenticated", 401)
    assert h.fake.requests == []


def test_connect_with_valid_signed_token_reads_its_expiry(h):
    token = signed_token(time.time() + 3600)
    h.fake.valid_tokens.add(token)
    exec_route(h, [line(type="exit", code=0)])
    sandbox = h.connect(token=token)
    assert sandbox.token_expires_at > datetime.now(timezone.utc)
    assert h.run(sandbox.exec("true")).ok


def test_connect_401_with_opaque_token_is_an_authentication_error(h):
    exec_route(h, [line(type="exit", code=0)])
    sandbox = h.connect(token="rejected")
    with pytest.raises(AuthenticationError) as info:
        h.run(sandbox.exec("true"))
    assert type(info.value) is AuthenticationError
    assert len(h.fake.requests) == 1  # nothing to refresh with, so no retry


def test_connect_has_no_control_plane(h):
    sandbox = h.connect()
    assert sandbox.info is None and sandbox.state is None
    for call in (
        sandbox.stop,
        sandbox.start,
        sandbox.delete,
        sandbox.refresh,
        sandbox.snapshot,
        sandbox.create_token,
        lambda: sandbox.preview_url(3000, token=True),
    ):
        with pytest.raises(APIKeyRequiredError, match=r"sandboxes\.get"):
            h.run(call())
    # Leaving the context closes the connection without trying to delete.
    if h.is_async:

        async def use() -> None:
            async with sandbox:
                pass

        h.run(use())
    else:
        with sandbox:
            pass
    assert h.fake.requests == []


# -- previews ----------------------------------------------------------------


def test_preview_url(h):
    sandbox = h.created()
    assert h.run(sandbox.preview_url(3000)) == f"https://3000-{SANDBOX_ID}.preview.test"
    assert h.fake.minted == []


def test_preview_url_uses_the_scheme_the_sandbox_reports(h):
    sandbox = h.created(sandbox=sandbox_json(previewScheme="http", previewDomain="preview.local"))
    assert sandbox.preview_scheme == "http"
    assert sandbox.info.preview_scheme == "http"
    assert h.run(sandbox.preview_url(3000)) == f"http://3000-{SANDBOX_ID}.preview.local"
    url = urlsplit(h.run(sandbox.preview_url(3000, token=True)))
    assert (url.scheme, url.netloc) == ("http", f"3000-{SANDBOX_ID}.preview.local")

    # refresh() picks up a change; a server older than the field sends none: https.
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json()})
    assert h.run(sandbox.refresh()).preview_scheme == "https"
    assert h.run(sandbox.preview_url(3000)) == f"https://3000-{SANDBOX_ID}.preview.test"


def test_preview_url_scheme_of_a_connected_sandbox(h):
    sandbox = h.connect(preview_domain="preview.local", preview_scheme="http")
    assert h.run(sandbox.preview_url(3000)) == f"http://3000-{SANDBOX_ID}.preview.local"
    with pytest.raises(ValueError, match="preview_scheme"):
        h.run(h.connect(preview_domain="p.test", preview_scheme="ftp").preview_url(3000))


def test_preview_url_with_token_mints_a_ports_only_token(h):
    sandbox = h.created()
    url = urlsplit(h.run(sandbox.preview_url(8080, token=True, ttl="15m")))
    assert (url.scheme, url.netloc, url.path) == ("https", f"8080-{SANDBOX_ID}.preview.test", "/")
    assert parse_qs(url.query) == {"farstar_token": ["tok-1"]}
    assert h.fake.minted == [{"sandboxId": SANDBOX_ID, "scopes": ["ports"], "ttl": "900s"}]
    # The preview token does not replace the session token.
    assert sandbox.token == "tok-create"


def test_preview_url_with_a_given_token_is_escaped(h):
    sandbox = h.connect(preview_domain=".preview.test.")
    url = h.run(sandbox.preview_url(3000, token="a+b/c=&d"))
    assert url == f"https://3000-{SANDBOX_ID}.preview.test/?farstar_token=a%2Bb%2Fc%3D%26d"
    assert h.fake.requests == []


def test_preview_url_errors(h):
    with pytest.raises(FarstarError, match="preview domain"):
        h.run(h.connect().preview_url(3000))
    sandbox = h.connect(preview_domain="preview.test")
    for port in (0, 65536, -1):
        with pytest.raises(ValueError):
            h.run(sandbox.preview_url(port))


def test_create_token(h):
    sandbox = h.created()
    token = h.run(sandbox.create_token(["files"], ttl=300))
    assert token.token == "tok-1" and token.expires_at is not None
    assert h.fake.minted == [{"sandboxId": SANDBOX_ID, "scopes": ["files"], "ttl": "300s"}]
