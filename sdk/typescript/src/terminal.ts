import { isObject, parseJson, toBytes } from "./encoding.js";
import { FarstarError, messageOf } from "./errors.js";
import type { RelayClient } from "./relay.js";

export interface TerminalOptions {
  /** Program and arguments to run. Defaults to the user's shell. */
  cmd?: string[];
  cwd?: string;
  env?: { [name: string]: string };
  /** Defaults to 80. */
  cols?: number;
  /** Defaults to 24. */
  rows?: number;
}

type DataListener = (data: Uint8Array) => void;
type ExitListener = (exitCode: number | null) => void;

/** Input is split so no WebSocket message exceeds the agent's 1 MiB frame limit. */
export const WRITE_CHUNK = 256 * 1024;

/** Output kept for a late `onData` listener; older output is dropped beyond this. */
export const MAX_BACKLOG = 1024 * 1024;

/** Checks a terminal size: the agent takes 16-bit columns and rows. */
function checkSize(name: string, value: number): void {
  if (!Number.isInteger(value) || value < 1 || value > 65535) {
    throw new FarstarError("invalid_argument", `Invalid ${name}: ${value}. Use a whole number from 1 to 65535.`);
  }
}

/**
 * An interactive terminal in a sandbox, over a WebSocket.
 *
 * Output that arrives before the first `onData` listener is attached is kept
 * and delivered to that listener, so nothing is lost between `terminal()`
 * resolving and the listener being added.
 */
export class Terminal {
  private readonly dataListeners = new Set<DataListener>();
  private readonly exitListeners = new Set<ExitListener>();
  private backlog: Uint8Array[] = [];
  private backlogBytes = 0;
  private exitCode: number | null = null;
  private ended = false;
  /** Keeps messages in arrival order when a runtime delivers binary frames as Blobs. */
  private queue: Promise<void> = Promise.resolve();

  /** @internal */
  constructor(private readonly socket: WebSocket) {
    socket.addEventListener("message", (event: MessageEvent<unknown>) => {
      const data = event.data;
      this.queue = this.queue
        .then(async () => {
          if (typeof data === "string") this.control(data);
          else if (data instanceof ArrayBuffer) this.emit(new Uint8Array(data));
          else if (data instanceof Blob) this.emit(new Uint8Array(await data.arrayBuffer()));
        })
        // A Blob that cannot be read or a listener that throws must not
        // break the chain: every later message, and the exit, still runs.
        .catch(reportListenerError);
    });
    socket.addEventListener("close", () => {
      this.queue = this.queue.then(() => this.end()).catch(reportListenerError);
    });
  }

  /** Sends input to the terminal. */
  write(data: string | Uint8Array): void {
    if (this.socket.readyState !== WebSocket.OPEN) {
      throw new FarstarError("failed_precondition", "The terminal is closed.");
    }
    // Text frames are control messages, so input always goes as binary,
    // split so no frame exceeds the agent's limit.
    const bytes = toBytes(data);
    for (let i = 0; i < bytes.length; i += WRITE_CHUNK) {
      this.socket.send(bytes.slice(i, i + WRITE_CHUNK));
    }
  }

  /** Tells the terminal its new size. */
  resize(cols: number, rows: number): void {
    checkSize("cols", cols);
    checkSize("rows", rows);
    if (this.socket.readyState !== WebSocket.OPEN) return;
    this.socket.send(JSON.stringify({ resize: { cols, rows } }));
  }

  /** Calls `listener` with terminal output. Returns a function that removes it. */
  onData(listener: DataListener): () => void {
    this.dataListeners.add(listener);
    const backlog = this.backlog;
    this.backlog = [];
    this.backlogBytes = 0;
    for (const chunk of backlog) listener(chunk);
    return () => {
      this.dataListeners.delete(listener);
    };
  }

  /**
   * Calls `listener` once when the session ends, with the program's exit code,
   * or null when the connection closed before the agent reported one. Returns
   * a function that removes it.
   */
  onExit(listener: ExitListener): () => void {
    if (this.ended) {
      const code = this.exitCode;
      queueMicrotask(() => listener(code));
      return () => {};
    }
    this.exitListeners.add(listener);
    return () => {
      this.exitListeners.delete(listener);
    };
  }

  /** Resolves when the session ends; see {@link Terminal.onExit}. */
  wait(): Promise<number | null> {
    return new Promise((resolve) => {
      this.onExit(resolve);
    });
  }

  /** Closes the connection, which kills the program. */
  close(): void {
    if (this.socket.readyState === WebSocket.CONNECTING || this.socket.readyState === WebSocket.OPEN) {
      this.socket.close(1000);
    }
  }

  private emit(chunk: Uint8Array): void {
    if (this.dataListeners.size === 0) {
      // Keep only the newest output, so a terminal nobody listens to
      // cannot grow without bound.
      this.backlog.push(chunk);
      this.backlogBytes += chunk.length;
      while (this.backlogBytes > MAX_BACKLOG && this.backlog.length > 1) {
        this.backlogBytes -= this.backlog.shift()?.length ?? 0;
      }
      return;
    }
    for (const listener of this.dataListeners) listener(chunk);
  }

  private control(text: string): void {
    const message = parseJson(text);
    if (isObject(message) && typeof message.exit === "number") this.exitCode = message.exit;
  }

  private end(): void {
    if (this.ended) return;
    this.ended = true;
    for (const listener of this.exitListeners) listener(this.exitCode);
    this.exitListeners.clear();
  }
}

/** Reports an error thrown by a listener without letting it break the terminal. */
function reportListenerError(err: unknown): void {
  queueMicrotask(() => {
    throw err;
  });
}

/** Connects the socket and resolves once it is open; rejects when it fails or closes first. */
function connect(url: string): Promise<WebSocket> {
  let socket: WebSocket;
  try {
    socket = new WebSocket(url);
  } catch (err) {
    return Promise.reject(
      new FarstarError("invalid_argument", `Invalid terminal URL for this sandbox: ${messageOf(err)}`, { cause: err }),
    );
  }
  socket.binaryType = "arraybuffer";
  return new Promise<WebSocket>((resolve, reject) => {
    const fail = (): void => {
      cleanup();
      reject(
        new FarstarError(
          "unavailable",
          "Could not open the terminal. The sandbox token may lack the exec scope or be expired, or the sandbox is not connected.",
        ),
      );
    };
    const open = (): void => {
      cleanup();
      resolve(socket);
    };
    const cleanup = (): void => {
      socket.removeEventListener("open", open);
      socket.removeEventListener("error", fail);
      socket.removeEventListener("close", fail);
    };
    socket.addEventListener("open", open);
    socket.addEventListener("error", fail);
    socket.addEventListener("close", fail);
  });
}

/** Opens a terminal: connects, sends the start message, and resolves once the socket is open. */
export async function openTerminal(relay: RelayClient, options: TerminalOptions = {}): Promise<Terminal> {
  if (typeof WebSocket === "undefined") {
    throw new FarstarError(
      "unimplemented",
      "This runtime has no global WebSocket. Terminals need Node.js 22 or newer, Bun, Deno or a browser.",
    );
  }
  if (options.cols !== undefined) checkSize("cols", options.cols);
  if (options.rows !== undefined) checkSize("rows", options.rows);

  // Browsers cannot set headers on a WebSocket, so the token goes in the
  // query; the relay strips it before the request reaches the sandbox.
  const urlFor = (token: string): string =>
    `${relay.baseUrl().replace(/^http/, "ws")}/agent/v1/pty?${new URLSearchParams({ token }).toString()}`;
  const token = await relay.token();
  let socket: WebSocket;
  try {
    socket = await connect(urlFor(token));
  } catch (err) {
    // A WebSocket does not expose the HTTP status of a refused upgrade, so
    // an expired or revoked token looks like any other failure. Retry once
    // with a fresh token when the client can mint one.
    if (!(err instanceof FarstarError) || err.code !== "unavailable" || !relay.canRefresh) throw err;
    socket = await connect(urlFor(await relay.token(token)));
  }
  const terminal = new Terminal(socket);

  const start: TerminalOptions = {};
  if (options.cmd !== undefined) start.cmd = options.cmd;
  if (options.cwd !== undefined) start.cwd = options.cwd;
  if (options.env !== undefined) start.env = options.env;
  if (options.cols !== undefined) start.cols = options.cols;
  if (options.rows !== undefined) start.rows = options.rows;
  try {
    socket.send(JSON.stringify(start));
  } catch (err) {
    socket.close();
    throw new FarstarError("unavailable", `Could not start the terminal: ${messageOf(err)}`, { cause: err });
  }
  return terminal;
}
