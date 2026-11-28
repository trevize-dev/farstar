"""Interactive terminals (PTYs) over the relay's WebSocket endpoint.

Needs the ``websockets`` package: ``pip install "farstar[terminal]"``.
"""

from __future__ import annotations

import asyncio
import time
from types import TracebackType
from typing import TYPE_CHECKING, AsyncIterator, Dict, Iterator, Optional, Type, Union

from ._relay import PTYStart, pty_chunks, pty_exit_code, pty_resize, response_error
from ._transport import USER_AGENT
from ._wire import dumps
from .errors import FarstarError, TerminalError

if TYPE_CHECKING:
    from websockets.asyncio.client import ClientConnection as AsyncConnection
    from websockets.sync.client import ClientConnection

__all__ = ["AsyncTerminal", "Terminal"]

_OPEN_TIMEOUT = 30.0
_MISSING = (
    "terminals need the 'websockets' package; install it with: pip install \"farstar[terminal]\""
)


def _headers(token: str) -> Dict[str, str]:
    return {"Authorization": f"Bearer {token}"}


def _handshake_error(exc: Exception) -> FarstarError:
    """Maps a failed WebSocket handshake onto the SDK's errors."""
    from websockets.exceptions import InvalidStatus

    if isinstance(exc, InvalidStatus):
        return response_error(exc.response.status_code, exc.response.body or b"")
    return TerminalError(f"could not open the terminal: {exc}")


def open_terminal(url: str, token: str, start: PTYStart) -> Terminal:
    try:
        from websockets.exceptions import WebSocketException
        from websockets.sync.client import connect
    except ImportError as exc:
        raise TerminalError(_MISSING) from exc
    try:
        conn = connect(
            url,
            additional_headers=_headers(token),
            user_agent_header=USER_AGENT,
            open_timeout=_OPEN_TIMEOUT,
        )
    except (WebSocketException, OSError, TimeoutError) as exc:
        raise _handshake_error(exc) from exc
    # websockets >= 17.1 wants the connection entered as a context manager;
    # Terminal owns its lifetime instead and closes it in close().
    conn.__enter__()
    terminal = Terminal(conn)
    try:
        conn.send(dumps(start.to_json()).decode())
    except (WebSocketException, OSError) as exc:
        terminal.close()
        raise TerminalError(f"could not start the terminal: {exc}") from exc
    return terminal


async def open_async_terminal(url: str, token: str, start: PTYStart) -> AsyncTerminal:
    try:
        from websockets.asyncio.client import connect
        from websockets.exceptions import WebSocketException
    except ImportError as exc:
        raise TerminalError(_MISSING) from exc
    try:
        conn = await connect(
            url,
            additional_headers=_headers(token),
            user_agent_header=USER_AGENT,
            open_timeout=_OPEN_TIMEOUT,
        )
    except (WebSocketException, OSError, asyncio.TimeoutError) as exc:
        raise _handshake_error(exc) from exc
    terminal = AsyncTerminal(conn)
    try:
        await conn.send(dumps(start.to_json()).decode())
    except (WebSocketException, OSError) as exc:
        await terminal.close()
        raise TerminalError(f"could not start the terminal: {exc}") from exc
    return terminal


class Terminal:
    """A terminal session in a sandbox.

    Use it as a context manager, or call ``close()``; closing kills the
    command if it is still running::

        with sandbox.terminal(cols=120, rows=40) as term:
            term.write("ls -la\\nexit\\n")
            for chunk in term:
                sys.stdout.buffer.write(chunk)
            print(term.exit_code)
    """

    def __init__(self, conn: ClientConnection) -> None:
        self._conn = conn
        self._exit_code: Optional[int] = None
        self._done = False

    @property
    def exit_code(self) -> Optional[int]:
        """The command's exit code once it has exited (-1: killed by a signal)."""
        return self._exit_code

    @property
    def closed(self) -> bool:
        """True once the command exited or the connection ended."""
        return self._done

    def write(self, data: Union[str, bytes]) -> None:
        """Sends input to the terminal, as if typed."""
        from websockets.exceptions import ConnectionClosed

        try:
            for chunk in pty_chunks(data):
                self._conn.send(chunk)
        except ConnectionClosed as exc:
            self._done = True
            raise TerminalError("the terminal is closed") from exc

    def resize(self, cols: int, rows: int) -> None:
        from websockets.exceptions import ConnectionClosed

        try:
            self._conn.send(pty_resize(cols, rows))
        except ConnectionClosed as exc:
            self._done = True
            raise TerminalError("the terminal is closed") from exc

    def read(self, timeout: Optional[float] = None) -> Optional[bytes]:
        """Returns the next chunk of output, or None once the terminal ended.

        Blocks until output arrives. With ``timeout`` (seconds), raises the
        built-in ``TimeoutError`` if nothing arrives in time.
        """
        from websockets.exceptions import ConnectionClosed

        deadline = None if timeout is None else time.monotonic() + timeout
        while not self._done:
            remaining = None if deadline is None else max(0.0, deadline - time.monotonic())
            try:
                message = self._conn.recv(timeout=remaining)
            except ConnectionClosed:
                self._done = True
                break
            if isinstance(message, bytes):
                return message
            code = pty_exit_code(message)
            if code is not None:
                # The agent drains all output before it reports the exit.
                self._exit_code = code
                self._done = True
        return None

    def __iter__(self) -> Iterator[bytes]:
        while True:
            chunk = self.read()
            if chunk is None:
                return
            yield chunk

    def wait(self, timeout: Optional[float] = None) -> int:
        """Discards output until the command exits and returns its exit code."""
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            remaining = None if deadline is None else max(0.0, deadline - time.monotonic())
            if self.read(timeout=remaining) is None:
                break
        if self._exit_code is None:
            raise TerminalError("the terminal closed without reporting an exit code")
        return self._exit_code

    def close(self) -> None:
        self._done = True
        self._conn.close()

    def __enter__(self) -> Terminal:
        return self

    def __exit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        self.close()


class AsyncTerminal:
    """Async twin of Terminal: ``async with``, ``await term.write()``, ``async for``."""

    def __init__(self, conn: AsyncConnection) -> None:
        self._conn = conn
        self._exit_code: Optional[int] = None
        self._done = False

    @property
    def exit_code(self) -> Optional[int]:
        """The command's exit code once it has exited (-1: killed by a signal)."""
        return self._exit_code

    @property
    def closed(self) -> bool:
        """True once the command exited or the connection ended."""
        return self._done

    async def write(self, data: Union[str, bytes]) -> None:
        """Sends input to the terminal, as if typed."""
        from websockets.exceptions import ConnectionClosed

        try:
            for chunk in pty_chunks(data):
                await self._conn.send(chunk)
        except ConnectionClosed as exc:
            self._done = True
            raise TerminalError("the terminal is closed") from exc

    async def resize(self, cols: int, rows: int) -> None:
        from websockets.exceptions import ConnectionClosed

        try:
            await self._conn.send(pty_resize(cols, rows))
        except ConnectionClosed as exc:
            self._done = True
            raise TerminalError("the terminal is closed") from exc

    async def read(self, timeout: Optional[float] = None) -> Optional[bytes]:
        """Returns the next chunk of output, or None once the terminal ended.

        With ``timeout`` (seconds), raises the built-in ``TimeoutError`` if
        nothing arrives in time.
        """
        from websockets.exceptions import ConnectionClosed

        loop = asyncio.get_running_loop()
        deadline = None if timeout is None else loop.time() + timeout
        while not self._done:
            remaining = None if deadline is None else max(0.0, deadline - loop.time())
            try:
                message = await asyncio.wait_for(self._conn.recv(), remaining)
            except ConnectionClosed:
                self._done = True
                break
            except asyncio.TimeoutError as exc:
                raise TimeoutError("timed out waiting for terminal output") from exc
            if isinstance(message, bytes):
                return message
            code = pty_exit_code(message)
            if code is not None:
                self._exit_code = code
                self._done = True
        return None

    async def __aiter__(self) -> AsyncIterator[bytes]:
        while True:
            chunk = await self.read()
            if chunk is None:
                return
            yield chunk

    async def wait(self, timeout: Optional[float] = None) -> int:
        """Discards output until the command exits and returns its exit code."""
        loop = asyncio.get_running_loop()
        deadline = None if timeout is None else loop.time() + timeout
        while True:
            remaining = None if deadline is None else max(0.0, deadline - loop.time())
            if await self.read(timeout=remaining) is None:
                break
        if self._exit_code is None:
            raise TerminalError("the terminal closed without reporting an exit code")
        return self._exit_code

    async def close(self) -> None:
        self._done = True
        await self._conn.close()

    async def __aenter__(self) -> AsyncTerminal:
        return self

    async def __aexit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        await self.close()
