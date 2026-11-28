import { type Duration, durationSeconds } from "./duration.js";
import { base64Decode, base64Encode, concatBytes, isObject, parseJson, toBytes } from "./encoding.js";
import { CommandTimeoutError, FarstarError, isAbortError, messageOf } from "./errors.js";
import type { RelayClient } from "./relay.js";

export interface ExecOptions {
  /** Working directory. Defaults to the agent's own. */
  cwd?: string;
  /** Extra environment variables, added to the sandbox's environment. */
  env?: { [name: string]: string };
  /** Bytes or text fed to the command's standard input. */
  stdin?: string | Uint8Array;
  /** Kill the command after this long and throw a CommandTimeoutError. */
  timeout?: Duration;
  /** Aborting kills the command. */
  signal?: AbortSignal;
}

export interface ExecResult {
  /** Standard output, decoded as UTF-8. */
  stdout: string;
  /** Standard error, decoded as UTF-8. */
  stderr: string;
  /** The command's exit code; -1 means it was killed by a signal. */
  exitCode: number;
}

/** A chunk of output. `text` is `data` decoded as UTF-8, safe across chunk boundaries. */
export interface ExecOutputEvent {
  type: "stdout" | "stderr";
  data: Uint8Array;
  text: string;
}

/** The last event of every successful stream. */
export interface ExecExitEvent {
  type: "exit";
  exitCode: number;
}

export type ExecEvent = ExecOutputEvent | ExecExitEvent;

/** One line of the agent's exec stream, as sent on the wire. */
type WireEvent =
  | { type: "stdout" | "stderr"; data: string }
  | { type: "exit"; code: number }
  | { type: "error"; message: string; reason: string };

function parseWireEvent(line: string): WireEvent {
  const value = parseJson(line);
  if (isObject(value)) {
    const { type, data, code, message, reason } = value;
    if ((type === "stdout" || type === "stderr") && (data === undefined || typeof data === "string")) {
      return { type, data: data ?? "" };
    }
    if (type === "exit" && typeof code === "number") return { type, code };
    if (type === "error") {
      return {
        type,
        message: typeof message === "string" ? message : "",
        reason: typeof reason === "string" ? reason : "",
      };
    }
  }
  throw new FarstarError("command_failed", `Unexpected event in the exec stream: ${line.slice(0, 200)}`);
}

/**
 * Whether an error event means the command ran past its timeout. `reason` is
 * the agent's stable code; agents older than it are recognised by the message.
 */
function timedOut(event: { message: string; reason: string }): boolean {
  if (event.reason !== "") return event.reason === "timeout";
  return event.message === "command timed out";
}

/** Decodes an event's base64 payload; a bad payload is the agent's fault, not the network's. */
function decodeData(data: string): Uint8Array {
  try {
    return base64Decode(data);
  } catch (err) {
    throw new FarstarError("command_failed", "The exec stream carried output that is not valid base64.", { cause: err });
  }
}

/** Splits a byte stream into lines, however the chunks fall. */
export async function* readLines(body: ReadableStream<Uint8Array>): AsyncGenerator<string, void, void> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buffered = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      buffered += done ? decoder.decode() : decoder.decode(value, { stream: true });
      let newline = buffered.indexOf("\n");
      while (newline !== -1) {
        const line = buffered.slice(0, newline);
        buffered = buffered.slice(newline + 1);
        if (line.trim() !== "") yield line;
        newline = buffered.indexOf("\n");
      }
      if (done) break;
    }
    if (buffered.trim() !== "") yield buffered;
  } finally {
    // When the consumer stops early, cancel the body so the connection is
    // released instead of left half-read. Cancelling a finished stream is a
    // no-op.
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

/** The argv for a command: a string runs through `sh -c`, an array runs as given. */
export function commandArgv(command: string | readonly string[]): string[] {
  const argv = typeof command === "string" ? ["sh", "-c", command] : [...command];
  if (argv.length === 0 || argv[0] === "") {
    throw new FarstarError("invalid_argument", "The command is empty.");
  }
  return argv;
}

interface ExecRequestBody {
  cmd: string[];
  cwd?: string;
  env?: { [name: string]: string };
  stdin?: string;
  timeout_seconds?: number;
}

function requestBody(command: string | readonly string[], options: ExecOptions): ExecRequestBody {
  const body: ExecRequestBody = { cmd: commandArgv(command) };
  if (options.cwd !== undefined) body.cwd = options.cwd;
  if (options.env !== undefined) body.env = options.env;
  if (options.stdin !== undefined) body.stdin = base64Encode(toBytes(options.stdin));
  if (options.timeout !== undefined) {
    // The agent takes whole seconds, and zero would mean no limit, so a
    // timeout under a second (including 0) becomes one second, as in the
    // Python SDK.
    body.timeout_seconds = Math.max(1, Math.ceil(durationSeconds(options.timeout)));
  }
  return body;
}

/**
 * Runs a command and yields its output as it arrives, ending with an exit
 * event. Leaving the loop early, or aborting `options.signal`, closes the
 * connection, which kills the command.
 */
export async function* execStream(
  relay: RelayClient,
  command: string | readonly string[],
  options: ExecOptions = {},
): AsyncGenerator<ExecEvent, void, void> {
  const body = JSON.stringify(requestBody(command, options));
  const signal = options.signal;
  signal?.throwIfAborted();

  // One controller covers both ways the stream can stop early: the caller's
  // signal, and the consumer walking away from the iterator.
  const controller = new AbortController();
  const onAbort = (): void => controller.abort(signal?.reason);
  signal?.addEventListener("abort", onAbort, { once: true });

  const decoders = { stdout: new TextDecoder(), stderr: new TextDecoder() };
  try {
    const res = await relay.request("POST", "/agent/v1/exec", {
      body,
      contentType: "application/json",
      signal: controller.signal,
    });
    if (res.body === null) {
      throw new FarstarError("command_failed", "The exec response has no body.");
    }
    for await (const line of readLines(res.body)) {
      const event = parseWireEvent(line);
      switch (event.type) {
        case "stdout":
        case "stderr": {
          const data = decodeData(event.data);
          yield { type: event.type, data, text: decoders[event.type].decode(data, { stream: true }) };
          break;
        }
        case "exit":
          // Flush what the decoders still hold: a codepoint cut off by the
          // end of the output comes out as U+FFFD instead of vanishing.
          for (const type of ["stdout", "stderr"] as const) {
            const rest = decoders[type].decode();
            if (rest !== "") yield { type, data: new Uint8Array(0), text: rest };
          }
          yield { type: "exit", exitCode: event.code };
          return;
        case "error":
          if (timedOut(event)) {
            throw new CommandTimeoutError(
              options.timeout === undefined ? undefined : `The command timed out after ${options.timeout}${typeof options.timeout === "number" ? "s" : ""}.`,
            );
          }
          throw new FarstarError("command_failed", event.message || "The command failed to run.");
      }
    }
    throw new FarstarError("command_failed", "The exec stream ended without an exit event.");
  } catch (err) {
    if (signal?.aborted === true) throw signal.reason;
    if (err instanceof FarstarError || isAbortError(err)) throw err;
    throw new FarstarError("network_error", `The exec stream broke: ${messageOf(err)}`, { cause: err });
  } finally {
    signal?.removeEventListener("abort", onAbort);
    controller.abort();
  }
}

/** Runs a command to completion and collects its output. */
export async function exec(
  relay: RelayClient,
  command: string | readonly string[],
  options: ExecOptions = {},
): Promise<ExecResult> {
  const out: { stdout: Uint8Array[]; stderr: Uint8Array[] } = { stdout: [], stderr: [] };
  let exitCode = 0;
  for await (const event of execStream(relay, command, options)) {
    if (event.type === "exit") exitCode = event.exitCode;
    else out[event.type].push(event.data);
  }
  const decoder = new TextDecoder();
  return {
    stdout: decoder.decode(concatBytes(out.stdout)),
    stderr: decoder.decode(concatBytes(out.stderr)),
    exitCode,
  };
}
