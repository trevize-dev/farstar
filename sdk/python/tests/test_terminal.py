"""Terminals against a local WebSocket server that speaks the agent's PTY protocol."""

import http
import json
import threading
import time
from typing import Any, Dict, Iterator, List

import pytest
from websockets.sync.server import ServerConnection, serve

from farstar import AuthenticationError, PermissionDeniedError, TerminalError, TokenExpiredError

from .conftest import SANDBOX_ID, Harness


class PTYServer:
    """Echoes input back; "exit N\\n" ends the session with that exit code."""

    def __init__(self) -> None:
        self.valid_tokens = {"tok-create"}
        self.auth: List[str] = []
        self.starts: List[Dict[str, Any]] = []
        self.resizes: List[Dict[str, int]] = []
        self.paths: List[str] = []
        self._server = serve(self._handle, "127.0.0.1", 0, process_request=self._authorize)
        self.url = f"http://127.0.0.1:{self._server.socket.getsockname()[1]}"
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    def _authorize(self, conn: ServerConnection, request: Any) -> Any:
        self.paths.append(request.path)
        token = request.headers.get("Authorization", "").replace("Bearer ", "")
        self.auth.append(token)
        if token == "no-scope":
            return conn.respond(
                http.HTTPStatus.FORBIDDEN, '{"error":"token lacks the exec scope"}\n'
            )
        if token not in self.valid_tokens:
            return conn.respond(
                http.HTTPStatus.UNAUTHORIZED, '{"error":"a valid sandbox token is required"}\n'
            )
        return None

    def _handle(self, conn: ServerConnection) -> None:
        start = conn.recv()
        assert isinstance(start, str), "the first message must be a JSON text message"
        self.starts.append(json.loads(start))
        for message in conn:
            if isinstance(message, str):
                self.resizes.append(json.loads(message)["resize"])
                conn.send(b"resized")
            elif message.startswith(b"exit "):
                conn.send(json.dumps({"exit": int(message.split()[1])}))
                return
            elif message == b"vanish\n":
                return  # close without reporting an exit code
            elif message == b"flood\n":
                # Output that never stops, until the client goes away.
                try:
                    while True:
                        conn.send(b"x" * 1024)
                        time.sleep(0.001)
                except Exception:
                    return
            else:
                conn.send(b"echo:" + message)

    def close(self) -> None:
        self._server.shutdown()
        self._thread.join(timeout=5)


@pytest.fixture
def pty() -> Iterator[PTYServer]:
    server = PTYServer()
    yield server
    server.close()


def run_session(h: Harness, sandbox: Any, **kwargs: Any) -> Dict[str, Any]:
    """Opens a terminal, resizes, echoes, exits 7; the same steps sync and async."""
    if h.is_async:

        async def session() -> Dict[str, Any]:
            async with await sandbox.terminal(**kwargs) as term:
                assert term.exit_code is None and not term.closed
                await term.resize(100, 30)
                first = await term.read(timeout=5)
                await term.write("héllo\n")
                second = await term.read(timeout=5)
                with pytest.raises(TimeoutError):
                    await term.read(timeout=0.05)
                await term.write(b"exit 7\n")
                rest = [chunk async for chunk in term]
                return {"out": [first, second, *rest], "exit": term.exit_code, "term": term}

        return h.run(session())  # type: ignore[no-any-return]
    with sandbox.terminal(**kwargs) as term:
        assert term.exit_code is None and not term.closed
        term.resize(100, 30)
        first = term.read(timeout=5)
        term.write("héllo\n")
        second = term.read(timeout=5)
        with pytest.raises(TimeoutError):
            term.read(timeout=0.05)
        term.write(b"exit 7\n")
        rest = list(term)
        return {"out": [first, second, *rest], "exit": term.exit_code, "term": term}


def test_terminal_session(h, pty):
    sandbox = h.connect(relay_url=pty.url)
    result = run_session(
        h, sandbox, cmd=["bash", "-l"], cwd="/work", env={"A": "b"}, cols=120, rows=40
    )
    assert pty.paths == [f"/v1/sandboxes/{SANDBOX_ID}/agent/v1/pty"]  # token not in the URL
    assert pty.auth == ["tok-create"]
    assert pty.starts == [
        {"cmd": ["bash", "-l"], "cwd": "/work", "env": {"A": "b"}, "cols": 120, "rows": 40}
    ]
    assert pty.resizes == [{"cols": 100, "rows": 30}]
    assert result["out"] == [b"resized", "echo:héllo\n".encode()]
    assert result["exit"] == 7
    term = result["term"]
    assert term.closed
    assert h.run(term.read()) is None
    with pytest.raises(TerminalError):
        h.run(term.write("more"))


def test_terminal_defaults_and_wait(h, pty):
    sandbox = h.connect(relay_url=pty.url)
    term = h.run(sandbox.terminal())
    h.run(term.write("ignored output\n"))
    h.run(term.write("exit 3\n"))
    assert h.run(term.wait(timeout=5)) == 3
    h.run(term.close())
    assert pty.starts == [{"cols": 80, "rows": 24}]

    shell = h.run(sandbox.terminal("htop"))
    h.run(shell.write("vanish\n"))
    with pytest.raises(TerminalError, match="without reporting an exit code"):
        h.run(shell.wait(timeout=5))
    h.run(shell.close())
    assert pty.starts[1]["cmd"] == ["sh", "-c", "htop"]
    with pytest.raises(ValueError):
        h.run(sandbox.terminal(cols=0))


def test_terminal_handshake_errors(h, pty):
    with pytest.raises(AuthenticationError) as info:
        h.run(h.connect("rejected", relay_url=pty.url).terminal())
    assert type(info.value) is AuthenticationError
    assert info.value.message == "a valid sandbox token is required"
    with pytest.raises(PermissionDeniedError, match="lacks the exec scope"):
        h.run(h.connect("no-scope", relay_url=pty.url).terminal())
    from .conftest import signed_token

    with pytest.raises(TokenExpiredError):
        h.run(h.connect(signed_token(1), relay_url=pty.url).terminal())
    with pytest.raises(TerminalError, match="could not open"):
        h.run(h.connect(relay_url="http://127.0.0.1:1").terminal())


def test_terminal_refreshes_a_rejected_token(h, pty):
    from .conftest import sandbox_json

    sandbox = h.created(sandbox=sandbox_json(relayUrl=pty.url))
    pty.valid_tokens = {"tok-1"}  # the token from create no longer works
    term = h.run(sandbox.terminal())
    h.run(term.write("exit 0\n"))
    assert h.run(term.wait(timeout=5)) == 0
    h.run(term.close())
    assert pty.auth == ["tok-create", "tok-1"]
    assert len(h.fake.minted) == 1


def test_wait_times_out_while_output_keeps_arriving(h, pty):
    sandbox = h.connect(relay_url=pty.url)
    term = h.run(sandbox.terminal())
    h.run(term.write("flood\n"))
    started = time.monotonic()
    with pytest.raises(TimeoutError):
        h.run(term.wait(timeout=0.2))
    assert time.monotonic() - started < 3
    h.run(term.close())
