import { Code, ConnectError } from "@connectrpc/connect";

/**
 * Machine-readable reason for a {@link FarstarError}. Control-plane errors use
 * the Connect code names; the rest are raised by the SDK or the relay.
 */
export type FarstarErrorCode =
  | "canceled"
  | "unknown"
  | "invalid_argument"
  | "deadline_exceeded"
  | "not_found"
  | "already_exists"
  | "permission_denied"
  | "resource_exhausted"
  | "failed_precondition"
  | "aborted"
  | "out_of_range"
  | "unimplemented"
  | "internal"
  | "unavailable"
  | "data_loss"
  | "unauthenticated"
  /** The sandbox's agent is not connected to the relay. */
  | "sandbox_not_connected"
  /** The command ran longer than its `timeout`. */
  | "command_timeout"
  /** The command could not be started or its output stream broke. */
  | "command_failed"
  /** `waitUntilRunning` gave up before the sandbox was running. */
  | "wait_timeout"
  /** The sandbox token expired and the SDK has no way to get a new one. */
  | "token_expired"
  /** The call needs the control plane, but the client has no API key. */
  | "api_key_required"
  /** The server could not be reached. */
  | "network_error";

export interface FarstarErrorOptions {
  /** HTTP status of the response that carried the error, when there was one. */
  status?: number;
  cause?: unknown;
}

/** Base class of every error the SDK throws on purpose. */
export class FarstarError extends Error {
  readonly code: FarstarErrorCode;
  readonly status: number | undefined;

  constructor(code: FarstarErrorCode, message: string, options: FarstarErrorOptions = {}) {
    super(message, options.cause === undefined ? undefined : { cause: options.cause });
    this.name = new.target.name;
    this.code = code;
    this.status = options.status;
  }
}

/** The API key or sandbox token is missing, invalid or expired. */
export class AuthenticationError extends FarstarError {
  constructor(message: string, options: FarstarErrorOptions = {}, code: "unauthenticated" | "token_expired" = "unauthenticated") {
    super(code, message, { status: 401, ...options });
  }
}

/**
 * The sandbox token expired and cannot be refreshed, because the sandbox was
 * attached with `Farstar.connect` and no `refreshToken` callback was given.
 */
export class TokenExpiredError extends AuthenticationError {
  constructor(message = "The sandbox token has expired. Mint a new one with CreateSandboxToken and reconnect, or pass refreshToken to Farstar.connect.", options: FarstarErrorOptions = {}) {
    super(message, options, "token_expired");
  }
}

/** The credential is valid but may not do this, such as a token without the needed scope. */
export class PermissionDeniedError extends FarstarError {
  constructor(message: string, options: FarstarErrorOptions = {}) {
    super("permission_denied", message, { status: 403, ...options });
  }
}

/** The sandbox, file or other resource does not exist. */
export class NotFoundError extends FarstarError {
  constructor(message: string, options: FarstarErrorOptions = {}) {
    super("not_found", message, { status: 404, ...options });
  }
}

/** The sandbox's agent is not connected to the relay: it is stopped, still starting, or gone. */
export class SandboxNotConnectedError extends FarstarError {
  constructor(message = "The sandbox agent is not connected to the relay.", options: FarstarErrorOptions = {}) {
    super("sandbox_not_connected", message, { status: 503, ...options });
  }
}

/** The command was killed because it ran longer than its `timeout`. */
export class CommandTimeoutError extends FarstarError {
  constructor(message = "The command timed out.", options: FarstarErrorOptions = {}) {
    super("command_timeout", message, options);
  }
}

/** The sandbox did not reach the running state within the `timeout` of `waitUntilRunning`. */
export class WaitTimeoutError extends FarstarError {
  constructor(message = "The sandbox is not running yet.", options: FarstarErrorOptions = {}) {
    super("wait_timeout", message, options);
  }
}

const connectCodes: { [K in Code]: { code: FarstarErrorCode; status: number } } = {
  [Code.Canceled]: { code: "canceled", status: 499 },
  [Code.Unknown]: { code: "unknown", status: 500 },
  [Code.InvalidArgument]: { code: "invalid_argument", status: 400 },
  [Code.DeadlineExceeded]: { code: "deadline_exceeded", status: 504 },
  [Code.NotFound]: { code: "not_found", status: 404 },
  [Code.AlreadyExists]: { code: "already_exists", status: 409 },
  [Code.PermissionDenied]: { code: "permission_denied", status: 403 },
  [Code.ResourceExhausted]: { code: "resource_exhausted", status: 429 },
  [Code.FailedPrecondition]: { code: "failed_precondition", status: 400 },
  [Code.Aborted]: { code: "aborted", status: 409 },
  [Code.OutOfRange]: { code: "out_of_range", status: 400 },
  [Code.Unimplemented]: { code: "unimplemented", status: 501 },
  [Code.Internal]: { code: "internal", status: 500 },
  [Code.Unavailable]: { code: "unavailable", status: 503 },
  [Code.DataLoss]: { code: "data_loss", status: 500 },
  [Code.Unauthenticated]: { code: "unauthenticated", status: 401 },
};

/** True for the error fetch and AbortSignal raise when a caller cancels. */
export function isAbortError(err: unknown): boolean {
  return err instanceof Error && (err.name === "AbortError" || err.name === "TimeoutError");
}

/** Turns anything thrown by a control-plane call into a FarstarError. */
export function fromConnectError(err: unknown): unknown {
  if (err instanceof FarstarError) return err;
  if (!(err instanceof ConnectError)) {
    if (isAbortError(err)) return err;
    return new FarstarError("network_error", messageOf(err), { cause: err });
  }
  // A caller's own AbortSignal surfaces as Canceled; hand back the original.
  if (err.code === Code.Canceled && isAbortError(err.cause)) return err.cause;
  const { code, status } = connectCodes[err.code];
  const message = err.rawMessage || err.message;
  const options = { status, cause: err };
  switch (code) {
    case "unauthenticated":
      return new AuthenticationError(message, options);
    case "permission_denied":
      return new PermissionDeniedError(message, options);
    case "not_found":
      return new NotFoundError(message, options);
    default:
      return new FarstarError(code, message, options);
  }
}

/** Builds the error for a non-2xx relay or preview response. */
export function fromRelayStatus(status: number, message: string): FarstarError {
  const options = { status };
  switch (status) {
    case 400:
      return new FarstarError("invalid_argument", message, options);
    case 401:
      return new AuthenticationError(message, options);
    case 403:
      return new PermissionDeniedError(message, options);
    case 404:
      return new NotFoundError(message, options);
    case 503:
      return new SandboxNotConnectedError(message, options);
    case 502:
    case 504:
      return new FarstarError("unavailable", message, options);
    default:
      return new FarstarError(status >= 500 ? "internal" : "unknown", message, options);
  }
}

export function messageOf(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
