"""End to end against a real relay with a connected agent.

Skipped unless these are set:

    FARSTAR_E2E_RELAY_URL   base URL of the relay
    FARSTAR_E2E_SANDBOX     sandbox ID whose agent is connected to it
    FARSTAR_E2E_TOKEN       sandbox token with the exec and files scopes
"""

import os
import uuid

import pytest

from farstar import AsyncSandbox, CommandTimeoutError, NotFoundError, Sandbox

RELAY_URL = os.environ.get("FARSTAR_E2E_RELAY_URL", "")
SANDBOX = os.environ.get("FARSTAR_E2E_SANDBOX", "")
TOKEN = os.environ.get("FARSTAR_E2E_TOKEN", "")

pytestmark = pytest.mark.skipif(
    not (RELAY_URL and SANDBOX and TOKEN),
    reason="set FARSTAR_E2E_RELAY_URL, FARSTAR_E2E_SANDBOX and FARSTAR_E2E_TOKEN to run",
)

PAYLOAD = bytes(range(256)) * 4096  # 1 MiB of every byte value


def test_exec_and_file_round_trip():
    path = f"/tmp/farstar-e2e-{uuid.uuid4().hex}/nested/data.bin"
    with Sandbox.connect(id=SANDBOX, relay_url=RELAY_URL, token=TOKEN) as sandbox:
        assert sandbox.status().connected
        assert sandbox.agent_info().os

        result = sandbox.exec(
            'echo "out $GREETING"; cat; echo err >&2; exit 3',
            env={"GREETING": "hello"},
            stdin="from stdin\n",
        )
        assert result.stdout == "out hello\nfrom stdin\n"
        assert result.stderr == "err\n"
        assert result.exit_code == 3

        events = list(sandbox.exec_stream(["sh", "-c", "echo early; sleep 0.3; echo late"]))
        assert b"".join(e.data for e in events if e.type == "stdout") == b"early\nlate\n"
        assert (events[-1].type, events[-1].exit_code) == ("exit", 0)

        with pytest.raises(CommandTimeoutError):
            sandbox.exec("sleep 30", timeout=1)

        directory = os.path.dirname(path)
        try:
            sandbox.files.write(path, PAYLOAD, mode=0o600)
            assert sandbox.files.read(path) == PAYLOAD
            (entry,) = sandbox.files.list(directory)
            assert (entry.name, entry.size, entry.mode, entry.is_dir) == (
                "data.bin",
                len(PAYLOAD),
                0o600,
                False,
            )
            assert sandbox.exec(["wc", "-c", path]).stdout.split()[0] == str(len(PAYLOAD))
        finally:
            sandbox.files.remove(os.path.dirname(directory))
        with pytest.raises(NotFoundError):
            sandbox.files.read(path)


async def test_async_exec_and_file_round_trip():
    path = f"/tmp/farstar-e2e-{uuid.uuid4().hex}/data.txt"
    async with AsyncSandbox.connect(id=SANDBOX, relay_url=RELAY_URL, token=TOKEN) as sandbox:
        result = await sandbox.exec("printf async; exit 4")
        assert (result.stdout, result.exit_code) == ("async", 4)
        try:
            await sandbox.files.write(path, "héllo")
            assert await sandbox.files.read_text(path) == "héllo"
            assert (await sandbox.exec(["cat", path])).stdout == "héllo"
        finally:
            await sandbox.files.remove(os.path.dirname(path))


def test_terminal():
    pytest.importorskip("websockets")
    sandbox = Sandbox.connect(id=SANDBOX, relay_url=RELAY_URL, token=TOKEN)
    with sandbox, sandbox.terminal("sh", cols=100, rows=30) as term:
        term.write("stty size; exit 7\n")
        output = b"".join(term)
        assert b"30 100" in output
        assert term.exit_code == 7
