"""The exec stream decoder, independent of any HTTP client."""

import base64
import json

import pytest

from farstar import CommandTimeoutError, ExecError
from farstar._relay import ExecCollector, ExecStreamDecoder, exec_request


def line(**event) -> bytes:
    if "data" in event:
        event["data"] = base64.b64encode(event["data"]).decode()
    return json.dumps(event).encode() + b"\n"


STREAM = (
    line(type="stdout", data=b"hello ", code=0)
    + line(type="stderr", data=b"\xff\x00warn\n", code=0)
    + line(type="stdout", data="wörld\n".encode(), code=0)
    + line(type="exit", code=3)
)


def decode(chunks):
    decoder = ExecStreamDecoder()
    events = []
    for chunk in chunks:
        events += decoder.feed(chunk)
    events += decoder.close()
    return events


def test_decodes_events_and_base64():
    events = decode([STREAM])
    assert [(e.type, e.data, e.exit_code) for e in events] == [
        ("stdout", b"hello ", None),
        ("stderr", b"\xff\x00warn\n", None),
        ("stdout", "wörld\n".encode(), None),
        ("exit", b"", 3),
    ]
    assert events[2].text == "wörld\n"


def test_every_chunk_boundary_gives_the_same_events():
    expected = decode([STREAM])
    for cut in range(len(STREAM) + 1):
        assert decode([STREAM[:cut], STREAM[cut:]]) == expected, cut
    assert decode([bytes([b]) for b in STREAM]) == expected


def test_collects_into_a_result():
    collector = ExecCollector()
    for event in decode([STREAM]):
        collector.add(event)
    result = collector.result()
    assert result.stdout == "hello wörld\n"
    assert result.stderr_bytes == b"\xff\x00warn\n"
    assert result.stderr == "�\x00warn\n"
    assert result.exit_code == 3 and not result.ok


def test_exit_without_trailing_newline_and_blank_lines():
    events = decode([b"\n" + line(type="stdout", data=b"x") + b'\n{"type":"exit","code":0}'])
    assert [e.type for e in events] == ["stdout", "exit"]


def test_signal_exit_code_and_unknown_events():
    events = decode([line(type="heartbeat") + line(type="exit", code=-1)])
    assert [(e.type, e.exit_code) for e in events] == [("exit", -1)]


def test_nothing_is_decoded_after_exit():
    decoder = ExecStreamDecoder()
    events = decoder.feed(line(type="exit", code=0) + line(type="stdout", data=b"late"))
    assert [e.type for e in events] == ["exit"] and decoder.finished


def test_error_event_raises():
    decoder = ExecStreamDecoder()
    assert len(decoder.feed(line(type="stdout", data=b"partial"))) == 1
    with pytest.raises(ExecError, match="fork/exec") as info:
        decoder.feed(line(type="error", message="fork/exec /nope: no such file"))
    assert not isinstance(info.value, CommandTimeoutError)


def test_timeout_error_event_raises_command_timeout():
    # The reason is what says it was a timeout; the message is free text.
    with pytest.raises(CommandTimeoutError, match="killed after 1s"):
        ExecStreamDecoder().feed(line(type="error", message="killed after 1s", reason="timeout"))


def test_timeout_from_an_agent_without_reason_is_recognised_by_its_message():
    with pytest.raises(CommandTimeoutError):
        ExecStreamDecoder().feed(line(type="error", message="command timed out"))


def test_another_reason_is_not_a_timeout_whatever_the_message_says():
    with pytest.raises(ExecError) as info:
        ExecStreamDecoder().feed(
            line(type="error", message="command timed out", reason="start_failed")
        )
    assert not isinstance(info.value, CommandTimeoutError)


def test_stream_ending_without_exit_raises():
    decoder = ExecStreamDecoder()
    decoder.feed(line(type="stdout", data=b"x"))
    with pytest.raises(ExecError, match="without an exit event"):
        decoder.close()


@pytest.mark.parametrize("bad", [b"not json\n", b"[1]\n", b'{"type":"stdout","data":"!!"}\n'])
def test_malformed_lines_raise(bad):
    with pytest.raises(ExecError, match="bad exec event"):
        ExecStreamDecoder().feed(bad)


def test_exec_request_body():
    request = exec_request("echo hi", cwd="/w", env={"A": "b"}, stdin="in", timeout="1m")
    assert request.to_json() == {
        "cmd": ["sh", "-c", "echo hi"],
        "cwd": "/w",
        "env": {"A": "b"},
        "stdin": base64.b64encode(b"in").decode(),
        "timeout_seconds": 60,
    }
    assert request.read_timeout() == 90.0
    bare = exec_request(["ls", "-l"], cwd=None, env=None, stdin=None, timeout=None)
    assert bare.to_json() == {"cmd": ["ls", "-l"]}
    assert bare.read_timeout() is None
    # Sub-second timeouts round up: zero would mean "no limit" to the agent.
    assert exec_request("x", cwd=None, env=None, stdin=None, timeout=0.2).timeout_seconds == 1
    with pytest.raises(ValueError):
        exec_request([], cwd=None, env=None, stdin=None, timeout=None)
