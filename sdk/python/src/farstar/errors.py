"""Exceptions raised by the Farstar SDK. Everything derives from FarstarError."""

from __future__ import annotations

from typing import TYPE_CHECKING, Optional

if TYPE_CHECKING:
    from .types import ExecResult

__all__ = [
    "APIError",
    "APIKeyRequiredError",
    "AuthenticationError",
    "CommandError",
    "CommandTimeoutError",
    "ExecError",
    "FarstarError",
    "NotFoundError",
    "PermissionDeniedError",
    "SandboxNotConnectedError",
    "TerminalError",
    "TokenExpiredError",
    "TransportError",
    "WaitTimeoutError",
]


class FarstarError(Exception):
    """Base class of every error the SDK raises."""


class TransportError(FarstarError):
    """The request never got a response: DNS, connection, TLS or timeout."""


class APIError(FarstarError):
    """The control plane or the relay answered with an error.

    ``code`` is the Connect error code in snake case, such as ``not_found`` or
    ``failed_precondition``. Relay errors are mapped onto the same codes.
    """

    def __init__(self, message: str, *, code: str, status: int) -> None:
        super().__init__(message)
        self.message = message
        self.code = code
        self.status = status

    def __str__(self) -> str:
        return f"{self.code}: {self.message}" if self.message else self.code


class AuthenticationError(APIError):
    """The API key or sandbox token is missing, invalid or expired."""


class TokenExpiredError(AuthenticationError):
    """The sandbox token expired and there is no API key to mint a new one.

    Raised for sandboxes attached with ``Sandbox.connect``. Attach again with
    a fresh token, or use ``Farstar(api_key=...).sandboxes.get(id)`` to get
    tokens refreshed automatically.
    """

    def __init__(self, message: str = "the sandbox token has expired") -> None:
        super().__init__(message, code="unauthenticated", status=401)


class PermissionDeniedError(APIError):
    """The credentials are valid but do not allow this, such as a missing scope."""


class NotFoundError(APIError):
    """The sandbox, file or other resource does not exist."""


class SandboxNotConnectedError(APIError):
    """The sandbox's agent is not connected to the relay (stopped or still starting)."""


class APIKeyRequiredError(FarstarError):
    """The operation needs the control plane, but this object has no API key."""


class ExecError(FarstarError):
    """A command could not be run, or its output stream broke."""


class CommandTimeoutError(ExecError):
    """The command ran longer than its timeout and was killed."""


class CommandError(FarstarError):
    """A command exited non-zero and ``check=True`` was passed."""

    def __init__(self, result: ExecResult) -> None:
        super().__init__(f"command exited with code {result.exit_code}")
        self.result = result


class WaitTimeoutError(FarstarError):
    """The sandbox did not reach the RUNNING state in time."""


class TerminalError(FarstarError):
    """The terminal WebSocket could not be opened or broke."""


_CONNECT_CODE_FOR_STATUS = {
    400: "invalid_argument",
    401: "unauthenticated",
    403: "permission_denied",
    404: "not_found",
    409: "aborted",
    412: "failed_precondition",
    429: "resource_exhausted",
    499: "canceled",
    501: "unimplemented",
    502: "unavailable",
    503: "unavailable",
    504: "deadline_exceeded",
}


def code_for_status(status: int) -> str:
    """The Connect code that best describes a bare HTTP status."""
    return _CONNECT_CODE_FOR_STATUS.get(status, "unknown")


def api_error(message: str, *, code: str, status: int) -> APIError:
    """Builds the most specific APIError subclass for a Connect error code."""
    cls: type[APIError] = APIError
    if code == "unauthenticated":
        cls = AuthenticationError
    elif code == "permission_denied":
        cls = PermissionDeniedError
    elif code == "not_found":
        cls = NotFoundError
    return cls(message, code=code, status=status)


def relay_error(message: str, *, status: int, token_expired: Optional[bool] = None) -> APIError:
    """Builds the error for a non-2xx relay response."""
    if status == 401 and token_expired:
        return TokenExpiredError()
    if status == 503:
        return SandboxNotConnectedError(message, code="unavailable", status=status)
    return api_error(message, code=code_for_status(status), status=status)
