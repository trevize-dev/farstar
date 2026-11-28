import { base64Decode, isObject, parseJson } from "./encoding.js";
import {
  AuthenticationError,
  FarstarError,
  TokenExpiredError,
  fromRelayStatus,
  isAbortError,
  messageOf,
} from "./errors.js";

/** The subset of `fetch` the SDK uses. Pass your own to add proxies, logging or retries. */
export type FetchLike = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

/** A sandbox token and, when known, the moment it stops working. */
export interface SandboxToken {
  token: string;
  expiresAt?: Date | undefined;
}

/** Returns a fresh sandbox token. */
export type TokenRefresher = () => Promise<SandboxToken>;

/** Refresh this long before the expiry, so a request never starts with a token about to lapse. */
const REFRESH_LEEWAY_MS = 30_000;

/**
 * Reads the expiry out of a sandbox token ("fst1.<payload>.<signature>").
 * Tokens are otherwise opaque to the SDK; an unreadable one just has no known
 * expiry.
 */
export function tokenExpiry(token: string): Date | undefined {
  const payload = token.split(".")[1];
  if (payload === undefined) return undefined;
  try {
    const claims = parseJson(new TextDecoder().decode(base64Decode(payload)));
    if (isObject(claims) && typeof claims.exp === "number" && Number.isFinite(claims.exp) && claims.exp > 0) {
      const date = new Date(claims.exp * 1000);
      // Past the range of a Date the result is Invalid Date; treat it as unknown.
      if (!Number.isNaN(date.getTime())) return date;
    }
  } catch {
    // Not base64: fall through.
  }
  return undefined;
}

export type RelayBody = string | Uint8Array | ArrayBuffer | Blob;

export interface RelayRequest {
  query?: { [name: string]: string } | undefined;
  body?: RelayBody | undefined;
  contentType?: string | undefined;
  signal?: AbortSignal | undefined;
}

export interface RelayClientOptions {
  sandboxId: string;
  relayUrl: string;
  token?: SandboxToken | undefined;
  refresh?: TokenRefresher | undefined;
  fetch: FetchLike;
}

function fetchBody(body: RelayBody): BodyInit {
  // Copying gives fetch a plain ArrayBuffer-backed view, whatever buffer the
  // caller's view was over.
  return body instanceof Uint8Array ? new Uint8Array(body) : body;
}

/** Talks to one sandbox through its relay and keeps the sandbox token fresh. */
export class RelayClient {
  readonly sandboxId: string;
  relayUrl: string;
  private current: SandboxToken | undefined;
  private refreshing: Promise<SandboxToken> | undefined;
  private readonly refresh: TokenRefresher | undefined;
  private readonly fetch: FetchLike;

  constructor(options: RelayClientOptions) {
    if (options.sandboxId === "") throw new FarstarError("invalid_argument", "The sandbox ID is empty.");
    if (options.token !== undefined && options.token.token === "") {
      throw new FarstarError("invalid_argument", "The sandbox token is empty.");
    }
    this.sandboxId = options.sandboxId;
    this.relayUrl = options.relayUrl;
    this.refresh = options.refresh;
    this.fetch = options.fetch;
    this.current = options.token && withExpiry(options.token);
  }

  /** Base URL of this sandbox on the relay, with the given scheme pair. */
  baseUrl(): string {
    const relay = this.relayUrl.replace(/\/+$/, "");
    if (relay === "") {
      throw new FarstarError(
        "failed_precondition",
        `Sandbox ${this.sandboxId} has no relay URL yet. It is probably not running: call waitUntilRunning().`,
      );
    }
    return `${relay}/v1/sandboxes/${encodeURIComponent(this.sandboxId)}`;
  }

  /** Whether this client can mint a new token when the current one is refused. */
  get canRefresh(): boolean {
    return this.refresh !== undefined;
  }

  /**
   * Returns a usable sandbox token, minting a new one first when needed and
   * possible. Pass the token the relay just refused as `rejected` to force a
   * new one; when another request already replaced it, the replacement is
   * returned without minting again, so concurrent 401s refresh only once.
   */
  async token(rejected?: string): Promise<string> {
    const cur = this.current;
    if (rejected !== undefined && cur !== undefined && cur.token !== rejected) return cur.token;
    if (rejected !== undefined && this.refreshing !== undefined) return (await this.refreshing).token;
    const force = rejected !== undefined;
    const now = Date.now();
    const expiry = cur?.expiresAt?.getTime();
    if (!force && cur !== undefined && (expiry === undefined || expiry - now > REFRESH_LEEWAY_MS)) {
      return cur.token;
    }
    if (this.refresh === undefined) {
      // Nothing to refresh with: use the token while it lasts.
      if (!force && cur !== undefined && expiry !== undefined && expiry > now) return cur.token;
      throw new TokenExpiredError();
    }
    const refresh = this.refresh;
    this.refreshing ??= refresh()
      .then((next) => {
        if (next.token === "") throw new FarstarError("unauthenticated", "The token refresher returned an empty token.");
        this.current = withExpiry(next);
        return next;
      })
      .finally(() => {
        this.refreshing = undefined;
      });
    return (await this.refreshing).token;
  }

  /** Sends a request to the sandbox and returns the 2xx response, or throws a FarstarError. */
  async request(method: string, path: string, req: RelayRequest = {}): Promise<Response> {
    let url = this.baseUrl() + path;
    if (req.query !== undefined) url += `?${new URLSearchParams(req.query).toString()}`;

    let rejected: string | undefined;
    for (let attempt = 0; ; attempt++) {
      const token = await this.token(rejected);
      const headers = new Headers({ Authorization: `Bearer ${token}` });
      if (req.contentType !== undefined) headers.set("Content-Type", req.contentType);
      const init: RequestInit = { method, headers };
      if (req.body !== undefined) init.body = fetchBody(req.body);
      if (req.signal !== undefined) init.signal = req.signal;

      let res: Response;
      try {
        res = await this.fetch(url, init);
      } catch (err) {
        if (isAbortError(err) || req.signal?.aborted === true) throw err;
        throw new FarstarError("network_error", `Could not reach the relay at ${this.relayUrl}: ${messageOf(err)}`, {
          cause: err,
        });
      }
      if (res.ok) return res;

      const message = await errorMessage(res);
      if (res.status === 401) {
        // The relay rejects expired tokens with 401. Mint a new one and try
        // once more; without a refresher, say what actually happened.
        if (this.refresh !== undefined && attempt === 0) {
          rejected = token;
          continue;
        }
        const expiry = this.current?.expiresAt?.getTime();
        if (this.refresh === undefined && expiry !== undefined && expiry <= Date.now()) {
          throw new TokenExpiredError(undefined, { status: 401 });
        }
        throw new AuthenticationError(message, { status: 401 });
      }
      throw fromRelayStatus(res.status, message);
    }
  }

  async json(path: string, req: RelayRequest = {}): Promise<unknown> {
    const res = await this.request("GET", path, req);
    return parseJson(await res.text());
  }
}

function withExpiry(token: SandboxToken): SandboxToken {
  return { token: token.token, expiresAt: token.expiresAt ?? tokenExpiry(token.token) };
}

/** Extracts the message from an error response: `{"error": "..."}` or plain text. */
async function errorMessage(res: Response): Promise<string> {
  let text = "";
  try {
    text = (await res.text()).trim();
  } catch {
    // The body is a courtesy; the status alone still maps to an error.
  }
  const body = parseJson(text);
  if (isObject(body) && typeof body.error === "string" && body.error !== "") return body.error;
  return text === "" ? `${res.status} ${res.statusText}`.trim() : text.slice(0, 500);
}
