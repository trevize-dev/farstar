import { isObject, parseJson, toBytes } from "./encoding.js";
import { FarstarError } from "./errors.js";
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
  private exitCode: number | null = null;
  private ended = false;
  /** Keeps messages in arrival order when a runtime delivers binary frames as Blobs. */
  private queue: Promise<void> = Promise.resolve();

  /** @internal */
  constructor(private readonly socket: WebSocket) {
    socket.addEventListener("message", (event: MessageEvent<unknown>) => {
      const data = event.data;
      this.queue = this.queue.then(async () => {
        if (typeof data === "string") this.control(data);
        else if (data instanceof ArrayBuffer) this.emit(new Uint8Array(data));
        else if (data instanceof Blob) this.emit(new Uint8Array(await data.arrayBuffer()));
      });
    });
    socket.addEventListener("close", () => {
      this.queue = this.queue.then(() => this.end());
    });
  }

  /** Sends input to the terminal. */
  write(data: string | Uint8Array): void {
    if (this.socket.readyState !== WebSocket.OPEN) {
      throw new FarstarError("failed_precondition", "The terminal is closed.");
    }
    // Text frames are control messages, so input always goes as binary.
    this.socket.send(new Uint8Array(toBytes(data)));
  }

  /** Tells the terminal its new size. */
  resize(cols: number, rows: number): void {
    if (this.socket.readyState !== WebSocket.OPEN) return;
    this.socket.send(JSON.stringify({ resize: { cols, rows } }));
  }

  /** Calls `listener` with terminal output. Returns a function that removes it. */
  onData(listener: DataListener): () => void {
    this.dataListeners.add(listener);
    const backlog = this.backlog;
    this.backlog = [];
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
      this.backlog.push(chunk);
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

/** Opens a terminal: connects, sends the start message, and resolves once the socket is open. */
export async function openTerminal(relay: RelayClient, options: TerminalOptions = {}): Promise<Terminal> {
  if (typeof WebSocket === "undefined") {
    throw new FarstarError(
      "unimplemented",
      "This runtime has no global WebSocket. Terminals need Node.js 22 or newer, Bun, Deno or a browser.",
    );
  }
  // Browsers cannot set headers on a WebSocket, so the token goes in the query.
  const token = await relay.token();
  const url = `${relay.baseUrl().replace(/^http/, "ws")}/agent/v1/pty?${new URLSearchParams({ token }).toString()}`;
  const socket = new WebSocket(url);
  socket.binaryType = "arraybuffer";
  const terminal = new Terminal(socket);

  await new Promise<void>((resolve, reject) => {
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
      resolve();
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

  const start: TerminalOptions = {};
  if (options.cmd !== undefined) start.cmd = options.cmd;
  if (options.cwd !== undefined) start.cwd = options.cwd;
  if (options.env !== undefined) start.env = options.env;
  if (options.cols !== undefined) start.cols = options.cols;
  if (options.rows !== undefined) start.rows = options.rows;
  socket.send(JSON.stringify(start));
  return terminal;
}
