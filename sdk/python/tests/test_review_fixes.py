"""Edge cases: wire decoding, previews, responses, tokens, waits and public ports."""

import asyncio
import json
from datetime import timedelta

import httpx
import pytest

from farstar import FarstarError, PublicPort, SandboxState, WaitTimeoutError
from farstar._relay import ExecStreamDecoder, parse_preview_domain, preview_url, response_error
from farstar._wire import duration_to_proto, get_duration, get_int, parse_timestamp
from farstar.types import SandboxToken

from .conftest import SANDBOX_ID, Harness, sandbox_json
from .test_exec_stream import line

# -- wire --------------------------------------------------------------------


def test_int64_strings_keep_every_digit():
    assert get_int({"n": "9007199254740993"}, "n") == 9007199254740993
    assert get_int({"n": 9007199254740993}, "n") == 9007199254740993
    assert get_int({"n": "1.5"}, "n") == 1
    assert get_int({"n": "inf"}, "n") == 0
    assert get_int({"n": "nan"}, "n") == 0
    assert get_int({"n": True}, "n") == 0


def test_durations_too_long_for_a_timedelta_read_as_unknown():
    assert get_duration({"d": "1e20s"}, "d") is None
    assert get_duration({"d": "nans"}, "d") is None
    assert get_duration({"d": "1.5s"}, "d") == timedelta(seconds=1.5)


def test_offsets_of_24_hours_or_more_are_invalid_not_a_crash():
    assert parse_timestamp("2026-01-02T03:04:05+24:00") is None
    assert parse_timestamp("2026-01-02T03:04:05-99:00") is None
    assert parse_timestamp("2026-01-02T03:04:05+23:59") is not None


def test_duration_to_proto_refuses_more_than_the_proto_range():
    with pytest.raises(ValueError):
        duration_to_proto(1e300)
    assert duration_to_proto(315_576_000_000) == "315576000000s"


# -- exec text ---------------------------------------------------------------


def test_text_is_decoded_across_events():
    euro = "€".encode()
    decoder = ExecStreamDecoder()
    events = decoder.feed(
        line(type="stdout", data=euro[:1])
        + line(type="stderr", data=b"x")
        + line(type="stdout", data=euro[1:])
        + line(type="exit", code=0)
    )
    stdout = [e for e in events if e.type == "stdout"]
    assert "".join(e.text for e in stdout) == "€"
    assert [e.data for e in stdout] == [euro[:1], euro[1:]]


def test_a_codepoint_cut_off_at_the_end_is_flushed_before_exit():
    decoder = ExecStreamDecoder()
    events = decoder.feed(line(type="stdout", data="€".encode()[:2]) + line(type="exit", code=0))
    assert "".join(e.text for e in events if e.type == "stdout") == "�"
    assert events[-1].type == "exit"


# -- previews ----------------------------------------------------------------


@pytest.mark.parametrize(
    "domain",
    [
        "evil.test?x=",
        "evil.test#",
        "user@evil.test",
        "p.test@evil.test",
        "p.test/evil",
        "https://evil.test/x",
        "p.test:99999",
        "p.test:",
        "p..test",
        "-p.test",
        "p_test.example",
    ],
)
def test_preview_domains_that_point_elsewhere_are_refused(domain):
    with pytest.raises(ValueError, match="invalid preview domain"):
        preview_url(SANDBOX_ID, domain, 3000, "tok")


@pytest.mark.parametrize("sandbox_id", ["evil.test#", "abc", "UPPERCASE1", "a@b.example"])
def test_sandbox_ids_that_point_elsewhere_are_refused(sandbox_id):
    with pytest.raises(ValueError, match="invalid sandbox ID"):
        preview_url(sandbox_id, "p.test", 3000)


def test_a_scheme_in_the_preview_domain_is_used_not_doubled():
    assert parse_preview_domain("HTTPS://P.Test./") == ("https", "p.test")
    assert preview_url(SANDBOX_ID, "http://preview.localhost:8080", 5173) == (
        f"http://5173-{SANDBOX_ID}.preview.localhost:8080"
    )
    assert preview_url(SANDBOX_ID, "preview.localhost:8080", 5173, scheme="http") == (
        f"http://5173-{SANDBOX_ID}.preview.localhost:8080"
    )


# -- responses ---------------------------------------------------------------


def test_relay_error_bodies_are_truncated():
    err = response_error(502, b"<html>" + b"x" * 10_000)
    assert len(str(err)) < 600
    err = response_error(400, json.dumps({"error": "y" * 10_000}).encode())
    assert len(str(err)) < 600


def test_files_list_with_a_body_that_is_not_json(h):
    sandbox = h.created()
    h.fake.relay("GET", "/agent/v1/files/list", lambda request: httpx.Response(200, text="<html>"))
    with pytest.raises(FarstarError, match="not JSON"):
        h.run(sandbox.files.list("/work"))


def test_a_response_without_its_message_is_an_error_not_an_empty_record(h):
    h.fake.rpc("SandboxService", "GetSandbox", {})
    with pytest.raises(FarstarError, match="no sandbox"):
        h.run(h.farstar().sandboxes.get(SANDBOX_ID))


def test_control_calls_name_the_connect_protocol_version(h):
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json()})
    h.run(h.farstar().sandboxes.get(SANDBOX_ID))
    assert h.fake.calls("/GetSandbox")[0].headers["Connect-Protocol-Version"] == "1"


def test_tokens_and_credentials_stay_out_of_repr():
    assert "secret-token" not in repr(SandboxToken(token="secret-token"))
    from farstar._messages import CreateConnectionRequest, CreateSandboxResponse

    assert "hunter2" not in repr(CreateConnectionRequest("n", "e2b", {"api_key": "hunter2"}))
    info = CreateSandboxResponse.from_json({"sandbox": sandbox_json(), "token": "secret-token"})
    assert "secret-token" not in repr(info)


# -- tokens ------------------------------------------------------------------


def test_a_token_already_replaced_is_not_refreshed_again(h):
    sandbox = h.created()
    assert h.run(sandbox._bearer()) == "tok-create"
    assert h.run(sandbox._bearer(rejected="tok-create")) == "tok-1"
    # Another request still holding the old token gets the replacement.
    assert h.run(sandbox._bearer(rejected="tok-create")) == "tok-1"
    assert len(h.fake.minted) == 1


def test_concurrent_401s_refresh_once():
    h = Harness("async")
    sandbox = h.created()
    h.fake.valid_tokens.discard("tok-create")
    h.fake.relay("GET", "/status", lambda request: httpx.Response(200, json={"connected": True}))

    async def many():
        return await asyncio.gather(*(sandbox.status() for _ in range(5)))

    try:
        results = h.run(many())
        assert all(r.connected for r in results)
        assert len(h.fake.minted) == 1
    finally:
        h.close()


# -- waits -------------------------------------------------------------------


def test_wait_checks_once_more_at_the_deadline(h):
    states = iter(["SANDBOX_STATE_PENDING", "SANDBOX_STATE_RUNNING"])
    h.fake.rpc(
        "SandboxService",
        "GetSandbox",
        lambda request: httpx.Response(200, json={"sandbox": sandbox_json(state=next(states))}),
    )
    sandbox = h.created()
    info = h.run(sandbox.wait_until_running(0.05, interval=10))
    assert info.state is SandboxState.RUNNING


@pytest.mark.parametrize("interval", [0, -1, float("nan"), float("inf")])
def test_wait_rejects_an_interval_that_is_not_positive(h, interval):
    sandbox = h.created()
    with pytest.raises(ValueError):
        h.run(sandbox.wait_until_running(1, interval=interval))


def test_wait_still_times_out(h):
    h.fake.rpc("SandboxService", "GetSandbox", {"sandbox": sandbox_json(state="PENDING")})
    sandbox = h.created()
    with pytest.raises(WaitTimeoutError):
        h.run(sandbox.wait_until_running(0.02, interval=0.005))


def test_list_stops_on_a_page_token_it_saw_before(h):
    def pages(request: httpx.Request) -> httpx.Response:
        token = json.loads(request.content).get("pageToken", "")
        nxt = {"": "a", "a": "b", "b": "a"}[token]
        return httpx.Response(200, json={"sandboxes": [sandbox_json()], "nextPageToken": nxt})

    h.fake.rpc("SandboxService", "ListSandboxes", pages)
    assert len(h.run(h.farstar().sandboxes.list())) == 3


# -- public ports ------------------------------------------------------------


def test_public_ports(h):
    published = {
        "sandboxId": SANDBOX_ID,
        "port": 3000,
        "label": "ppabc",
        "url": "https://route.example.net/ppabc",
        "createdAt": "2026-11-28T10:00:00Z",
    }
    h.fake.rpc("PublicPortService", "PublishPort", {"publicPort": published})
    h.fake.rpc("PublicPortService", "ListPublicPorts", {"publicPorts": [published]})
    h.fake.rpc("PublicPortService", "UnpublishPort", {})
    farstar = h.farstar()
    port = h.run(farstar.public_ports.publish(SANDBOX_ID, 3000))
    assert isinstance(port, PublicPort)
    assert port.url == "https://route.example.net/ppabc"  # as given, not built from the label
    assert port.created_at is not None
    assert h.fake.bodies("/PublishPort") == [{"sandboxId": SANDBOX_ID, "port": 3000}]
    assert [p.port for p in h.run(farstar.public_ports.list(SANDBOX_ID))] == [3000]
    h.run(farstar.public_ports.list())
    assert h.fake.bodies("/ListPublicPorts") == [{"sandboxId": SANDBOX_ID}, {}]
    h.run(farstar.public_ports.unpublish(SANDBOX_ID, 3000))
    assert h.fake.bodies("/UnpublishPort") == [{"sandboxId": SANDBOX_ID, "port": 3000}]
    with pytest.raises(ValueError):
        h.run(farstar.public_ports.publish(SANDBOX_ID, 0))
