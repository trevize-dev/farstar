import type { Client } from "@connectrpc/connect";

import { type Duration, durationSeconds, toProtoDuration } from "./duration.js";
import { isArray, isObject } from "./encoding.js";
import { FarstarError, WaitTimeoutError, fromConnectError } from "./errors.js";
import { type ExecEvent, type ExecOptions, type ExecResult, exec, execStream } from "./exec.js";
import { SandboxFiles } from "./files.js";
import type { Sandbox as PbSandbox, SandboxService } from "./gen/farstar/v1/farstar_pb.js";
import { type FetchLike, RelayClient, type SandboxToken } from "./relay.js";
import { type Terminal, type TerminalOptions, openTerminal } from "./terminal.js";
import {
  type AgentInfo,
  type PreviewScheme,
  type SandboxInfo,
  type SandboxState,
  type SandboxStatus,
  type Snapshot,
  type TokenScope,
  toDate,
  toSandboxInfo,
  toSnapshot,
} from "./types.js";

/** @internal */
export type SandboxServiceClient = Client<typeof SandboxService>;

const ALL_SCOPES: TokenScope[] = ["exec", "files", "ports"];

/** Runs a control-plane call and converts whatever it throws into a FarstarError. */
export async function rpc<T>(call: Promise<T>): Promise<T> {
  try {
    return await call;
  } catch (err) {
    throw fromConnectError(err);
  }
}

/** @internal */
export async function mintToken(
  control: SandboxServiceClient,
  sandboxId: string,
  scopes: readonly TokenScope[],
  ttl?: Duration,
): Promise<SandboxToken> {
  const res = await rpc(
    control.createSandboxToken({
      sandboxId,
      scopes: [...scopes],
      ...(ttl === undefined ? {} : { ttl: toProtoDuration(ttl) }),
    }),
  );
  return { token: res.token, expiresAt: toDate(res.expiresAt) };
}

export interface CreateTokenOptions {
  /** Defaults to all of "exec", "files" and "ports". */
  scopes?: TokenScope[];
  /** How long the token lasts. Defaults to one hour; capped by the server. */
  ttl?: Duration;
}

export interface PreviewUrlOptions {
  /**
   * Mint a ports-only token and put it in the link, so the link works in any
   * browser without other credentials. Needs an API key.
   */
  token?: boolean;
  /** How long the link's token lasts. Defaults to one hour; capped by the server. */
  ttl?: Duration;
}

export interface WaitUntilRunningOptions {
  /** Give up after this long and throw a WaitTimeoutError. Defaults to 5 minutes. */
  timeout?: Duration;
  /** How long to wait between checks. Defaults to 1 second. */
  interval?: Duration;
  /** Aborting stops the wait. The sandbox is not touched. */
  signal?: AbortSignal;
}

/** Resolves after `ms`, or rejects with the signal's reason when it aborts first. */
function sleep(ms: number, signal: AbortSignal | undefined): Promise<void> {
  return new Promise((resolve, reject) => {
    const onAbort = (): void => {
      clearTimeout(timer);
      reject(signal?.reason);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/** @internal */
export interface SandboxInit {
  id: string;
  relayUrl: string;
  previewDomain: string;
  previewScheme: PreviewScheme;
  fetch: FetchLike;
  control?: SandboxServiceClient | undefined;
  info?: SandboxInfo | undefined;
  token?: SandboxToken | undefined;
  refreshToken?: (() => Promise<SandboxToken>) | undefined;
}

/**
 * A sandbox: run commands, move files, open terminals and reach ports.
 *
 * Created by `farstar.sandboxes.create`/`get`/`list`, or by `Farstar.connect`
 * from just a sandbox token. Lifecycle methods (stop, start, snapshot,
 * delete, refresh, createToken) need an API key and throw a FarstarError with
 * code "api_key_required" on a token-only sandbox.
 */
export class Sandbox {
  readonly id: string;
  /** Files inside the sandbox. */
  readonly files: SandboxFiles;
  private readonly relay: RelayClient;
  private readonly control: SandboxServiceClient | undefined;
  private details: SandboxInfo | undefined;
  private domain: string;
  private scheme: PreviewScheme;

  /** @internal */
  constructor(init: SandboxInit) {
    this.id = init.id;
    this.control = init.control;
    this.details = init.info;
    this.domain = init.previewDomain;
    this.scheme = init.previewScheme;
    const control = init.control;
    this.relay = new RelayClient({
      sandboxId: init.id,
      relayUrl: init.relayUrl,
      token: init.token,
      refresh: init.refreshToken ?? (control && (() => mintToken(control, init.id, ALL_SCOPES))),
      fetch: init.fetch,
    });
    this.files = new SandboxFiles(this.relay);
  }

  /**
   * What the control plane last reported about this sandbox. Undefined on a
   * sandbox attached with `Farstar.connect`. Call `refresh()` to update it.
   */
  get info(): SandboxInfo | undefined {
    return this.details;
  }

  /** The last known state; undefined on a sandbox attached with `Farstar.connect`. */
  get state(): SandboxState | undefined {
    return this.details?.state;
  }

  /** Base URL of the relay serving this sandbox. */
  get relayUrl(): string {
    return this.relay.relayUrl;
  }

  /** Host suffix of preview URLs; empty when previews are not available. */
  get previewDomain(): string {
    return this.domain;
  }

  // --- Commands -----------------------------------------------------------

  /**
   * Runs a command and waits for it to finish. A string runs through
   * `sh -c`; an array is run as given, without a shell. A non-zero exit code
   * is returned, not thrown.
   */
  exec(command: string | readonly string[], options?: ExecOptions): Promise<ExecResult> {
    return exec(this.relay, command, options);
  }

  /**
   * Runs a command and yields output as it arrives, ending with an
   * `{ type: "exit" }` event. Breaking out of the loop or aborting
   * `options.signal` kills the command.
   */
  execStream(command: string | readonly string[], options?: ExecOptions): AsyncGenerator<ExecEvent, void, void> {
    return execStream(this.relay, command, options);
  }

  /** Opens an interactive terminal. */
  terminal(options?: TerminalOptions): Promise<Terminal> {
    return openTerminal(this.relay, options);
  }

  // --- Ports --------------------------------------------------------------

  /**
   * The URL where a port of the sandbox is served, on the scheme the
   * installation serves previews on: https unless the sandbox reports http.
   * Requests need a sandbox token with the ports scope, as
   * `Authorization: Bearer`. With
   * `{ token: true }` the SDK mints a ports-only token and returns a link
   * that carries it, for opening in a browser or sharing.
   */
  previewUrl(port: number, options?: { token?: false }): string;
  previewUrl(port: number, options: PreviewUrlOptions & { token: true }): Promise<string>;
  previewUrl(port: number, options?: PreviewUrlOptions): string | Promise<string>;
  previewUrl(port: number, options: PreviewUrlOptions = {}): string | Promise<string> {
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      throw new FarstarError("invalid_argument", `Invalid port: ${port}. Use a number from 1 to 65535.`);
    }
    if (this.domain === "") {
      throw new FarstarError(
        "failed_precondition",
        "This sandbox has no preview domain. Pass previewDomain to Farstar.connect, or check that the relay serves previews.",
      );
    }
    // A scheme written into the preview domain itself wins over the sandbox's.
    const scheme = /^https?:\/\//.exec(this.domain)?.[0] ?? `${this.scheme}://`;
    const host = this.domain.replace(/^https?:\/\//, "").replace(/^\.+|[./]+$/g, "");
    const url = `${scheme}${port}-${this.id}.${host}`;
    if (options.token !== true) return url;
    return this.createToken({ scopes: ["ports"], ttl: options.ttl }).then(
      ({ token }) => `${url}/?${new URLSearchParams({ farstar_token: token }).toString()}`,
    );
  }

  // --- Agent --------------------------------------------------------------

  /** Whether the sandbox's agent is connected to the relay. */
  async status(): Promise<SandboxStatus> {
    const body = await this.relay.json("/status");
    if (!isObject(body)) throw new FarstarError("internal", "The relay returned an unexpected status.");
    const classes = isArray(body.classes) ? body.classes.filter((c) => typeof c === "string") : [];
    return { connected: body.connected === true, classes };
  }

  /** The agent's version and the sandbox's hostname, OS and architecture. */
  async agentInfo(): Promise<AgentInfo> {
    const body = await this.relay.json("/agent/v1/info");
    if (!isObject(body)) throw new FarstarError("internal", "The agent returned unexpected info.");
    const text = (value: unknown): string => (typeof value === "string" ? value : "");
    return { version: text(body.version), hostname: text(body.hostname), os: text(body.os), arch: text(body.arch) };
  }

  // --- Lifecycle (needs an API key) ---------------------------------------

  /** Mints a sandbox token, for example to hand to a browser for `Farstar.connect`. */
  async createToken(options: CreateTokenOptions = {}): Promise<{ token: string; expiresAt: Date | undefined }> {
    const { token, expiresAt } = await mintToken(
      this.controlPlane("createToken"),
      this.id,
      options.scopes ?? ALL_SCOPES,
      options.ttl,
    );
    return { token, expiresAt };
  }

  /** Fetches the sandbox again and updates `info`. */
  async refresh(): Promise<SandboxInfo> {
    const res = await rpc(this.controlPlane("refresh").getSandbox({ id: this.id }));
    return this.update(res.sandbox);
  }

  /**
   * Polls until the sandbox is running, for sandboxes created with
   * `wait: false`, and returns its info. Throws a FarstarError with code
   * "failed_precondition" when the sandbox failed or was deleted, and a
   * WaitTimeoutError when it is still not running after `timeout`.
   */
  async waitUntilRunning(options: WaitUntilRunningOptions = {}): Promise<SandboxInfo> {
    const timeout = options.timeout ?? 300;
    const timeoutMs = durationSeconds(timeout) * 1000;
    const intervalMs = durationSeconds(options.interval ?? 1) * 1000;
    const control = this.controlPlane("waitUntilRunning");
    const signal = options.signal;
    const deadline = performance.now() + timeoutMs;
    for (;;) {
      signal?.throwIfAborted();
      const res = await rpc(control.getSandbox({ id: this.id }, { signal }));
      const info = this.update(res.sandbox);
      if (info.state === "running") return info;
      if (info.state === "failed" || info.state === "deleted") {
        const detail = info.error === "" ? "" : `: ${info.error}`;
        throw new FarstarError("failed_precondition", `Sandbox ${this.id} is ${info.state}${detail}`);
      }
      if (performance.now() + intervalMs > deadline) {
        const unit = typeof timeout === "number" ? "s" : "";
        throw new WaitTimeoutError(`Sandbox ${this.id} is still ${info.state} after ${timeout}${unit}.`);
      }
      await sleep(intervalMs, signal);
    }
  }

  /** Stops the sandbox, keeping its disk. Fails when the provider cannot stop sandboxes. */
  async stop(): Promise<void> {
    const res = await rpc(this.controlPlane("stop").stopSandbox({ id: this.id }));
    this.update(res.sandbox);
  }

  /** Starts a stopped sandbox. */
  async start(): Promise<void> {
    const res = await rpc(this.controlPlane("start").startSandbox({ id: this.id }));
    this.update(res.sandbox);
  }

  /** Snapshots the sandbox. Restore with `farstar.sandboxes.create({ snapshot: snapshot.id })`. */
  async snapshot(name?: string): Promise<Snapshot> {
    const res = await rpc(this.controlPlane("snapshot").createSnapshot({ sandboxId: this.id, name: name ?? "" }));
    if (res.snapshot === undefined) throw new FarstarError("internal", "The server returned no snapshot.");
    return toSnapshot(res.snapshot);
  }

  /** Deletes the sandbox at the provider. Deleting twice is not an error. */
  async delete(): Promise<void> {
    await rpc(this.controlPlane("delete").deleteSandbox({ id: this.id }));
    if (this.details !== undefined) this.details = { ...this.details, state: "deleted" };
  }

  private controlPlane(method: string): SandboxServiceClient {
    if (this.control === undefined) {
      throw new FarstarError(
        "api_key_required",
        `sandbox.${method}() needs the control plane, but this sandbox was attached with only a sandbox token. Use new Farstar({ apiKey }) instead.`,
      );
    }
    return this.control;
  }

  private update(pb: PbSandbox | undefined): SandboxInfo {
    if (pb === undefined) throw new FarstarError("internal", "The server returned no sandbox.");
    const info = toSandboxInfo(pb);
    this.details = info;
    if (info.relayUrl !== "") this.relay.relayUrl = info.relayUrl;
    if (info.previewDomain !== "") {
      this.domain = info.previewDomain;
      this.scheme = info.previewScheme;
    }
    return info;
  }
}
