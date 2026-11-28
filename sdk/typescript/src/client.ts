import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { type Client, type Interceptor, createClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";

import { type Duration, durationSeconds, toProtoDuration } from "./duration.js";
import { AuthenticationError, FarstarError } from "./errors.js";
import {
  ConnectionService,
  EnvironmentService,
  PoolService,
  PublicPortService,
  type Sandbox as PbSandbox,
  SandboxService,
  SecretService,
  SecretStoreService,
  SessionService,
  UsageService,
} from "./gen/farstar/v1/farstar_pb.js";
import type { FetchLike, SandboxToken } from "./relay.js";
import { Sandbox, type SandboxServiceClient, rpc } from "./sandbox.js";
import { Environments, Sessions } from "./sessions.js";
import {
  type Connection,
  type ConnectionTestResult,
  type Pool,
  type PreviewScheme,
  type Provider,
  type PublicPort,
  type Resources,
  type HeaderFormat,
  type Secret,
  type SecretReference,
  type SecretStore,
  type SecretVersion,
  type Snapshot,
  type Usage,
  toConnection,
  toDate,
  toPool,
  toProbeStep,
  toProvider,
  toPublicPort,
  toSandboxInfo,
  toPbHeaderFormat,
  toSecret,
  toSecretStore,
  toSecretVersion,
  toSnapshot,
  toUsage,
} from "./types.js";

const DEFAULT_BASE_URL = "https://api.farstar.sh";

/** Default limit for one control-plane call; snapshots may take up to 10 minutes. */
const DEFAULT_TIMEOUT_SECONDS = 15 * 60;

// The SDK runs in runtimes without `process`, so it is looked up, not assumed.
declare const process: { env?: { [name: string]: string | undefined } } | undefined;

function env(name: string): string | undefined {
  const value = typeof process === "undefined" ? undefined : process?.env?.[name];
  return value === undefined || value === "" ? undefined : value;
}

const defaultFetch: FetchLike = (input, init) => globalThis.fetch(input, init);

export interface FarstarOptions {
  /** Defaults to the FARSTAR_API_KEY environment variable. */
  apiKey?: string;
  /** Defaults to the FARSTAR_API_URL environment variable, then https://api.farstar.sh. */
  baseUrl?: string;
  /** A custom fetch, for proxies, logging or tests. */
  fetch?: FetchLike;
  /**
   * How long one control-plane call may take before it fails with
   * "deadline_exceeded". Defaults to 15 minutes. Relay calls (exec, files,
   * terminals) have no default limit: use their `timeout` or `signal`.
   */
  timeout?: Duration;
}

export interface ConnectOptions {
  /** The sandbox ID. */
  id: string;
  /** Base URL of the relay serving the sandbox. */
  relayUrl: string;
  /** A sandbox token, minted by your backend with `sandbox.createToken()`. */
  token: string;
  /** Host suffix of preview URLs, needed only for `previewUrl`. */
  previewDomain?: string;
  /** The scheme of preview URLs, from `sandbox.info.previewScheme`. Defaults to "https". */
  previewScheme?: PreviewScheme;
  /**
   * Called when the token is about to expire or was rejected, to get a new
   * one, typically from your backend. Without it, calls made after the token
   * expires throw a TokenExpiredError.
   */
  refreshToken?: () => Promise<string | SandboxToken>;
  /** A custom fetch, for proxies, logging or tests. */
  fetch?: FetchLike;
}

export interface CreateSandboxOptions {
  /** OCI image, or a provider template name on providers without custom images. */
  image?: string;
  /** Restore from this snapshot ID instead of starting from an image. */
  snapshot?: string;
  resources?: Resources;
  env?: { [name: string]: string };
  labels?: { [name: string]: string };
  /**
   * Connections to try, in order, by ID or name. Defaults to every connection
   * ordered by priority. Creation fails over to the next one on capacity,
   * rate-limit, availability and credential errors.
   */
  connections?: string[];
  region?: string;
  /** Makes the call safe to retry: the same key returns the same sandbox. */
  idempotencyKey?: string;
  /** Delete the sandbox this long after creation. Defaults to no expiry. */
  lifetime?: Duration;
  /** Ask the provider to stop the sandbox after this much idle time. */
  autoStopAfter?: Duration;
  /** Names of secrets the sandbox may use through the egress proxy. */
  secrets?: string[];
  /**
   * Extra hosts the sandbox may reach through the egress proxy without any
   * secret being sent to them, such as "registry.npmjs.org" or
   * "*.example.com". Only meaningful together with `secrets`: a sandbox with
   * secrets can otherwise reach only its secrets' hosts over HTTPS.
   */
  allowedHosts?: string[];
  /** Take a pre-warmed sandbox from this pool when one is ready. */
  pool?: string;
  /**
   * Set to false to return as soon as the sandbox is accepted instead of when
   * it is running. Call `sandbox.waitUntilRunning()` before using it.
   */
  wait?: boolean;
  /** Cancels the call. The sandbox may still be created; use `idempotencyKey` to find it again. */
  signal?: AbortSignal;
}

export interface ListSandboxesOptions {
  /** Only sandboxes carrying all of these labels. */
  labels?: { [name: string]: string };
  /** Include deleted and failed sandboxes. */
  includeTerminated?: boolean;
  /** Stop after this many sandboxes. Defaults to all of them. */
  limit?: number;
}

function required<T>(value: T | undefined, what: string): T {
  if (value === undefined) throw new FarstarError("internal", `The server returned no ${what}.`);
  return value;
}

class Sandboxes {
  /** @internal */
  constructor(
    private readonly client: SandboxServiceClient,
    private readonly fetch: FetchLike,
  ) {}

  /** Creates a sandbox on the first provider connection that accepts it. */
  async create(options: CreateSandboxOptions = {}): Promise<Sandbox> {
    const res = await rpc(
      this.client.createSandbox(
        {
          image: options.image,
          snapshotId: options.snapshot,
          resources: options.resources,
          env: options.env,
          labels: options.labels,
          connections: options.connections,
          region: options.region,
          idempotencyKey: options.idempotencyKey,
          lifetime: options.lifetime === undefined ? undefined : toProtoDuration(options.lifetime),
          autoStopAfter: options.autoStopAfter === undefined ? undefined : toProtoDuration(options.autoStopAfter),
          secrets: options.secrets,
          allowedHosts: options.allowedHosts,
          pool: options.pool,
          noWait: options.wait === false,
        },
        { signal: options.signal },
      ),
    );
    const token = res.token === "" ? undefined : { token: res.token, expiresAt: toDate(res.tokenExpiresAt) };
    return this.wrap(required(res.sandbox, "sandbox"), token);
  }

  async get(id: string): Promise<Sandbox> {
    const res = await rpc(this.client.getSandbox({ id }));
    return this.wrap(required(res.sandbox, "sandbox"));
  }

  /** Lists sandboxes, following pages until `limit` or the end. */
  async list(options: ListSandboxesOptions = {}): Promise<Sandbox[]> {
    if (options.limit !== undefined && (!Number.isInteger(options.limit) || options.limit < 0)) {
      throw new FarstarError("invalid_argument", `Invalid limit: ${options.limit}. Use a whole number of 0 or more.`);
    }
    const limit = options.limit ?? Number.POSITIVE_INFINITY;
    const out: Sandbox[] = [];
    if (limit === 0) return out;
    let pageToken = "";
    const seen = new Set<string>([pageToken]);
    do {
      const res = await rpc(
        this.client.listSandboxes({
          labels: options.labels,
          includeTerminated: options.includeTerminated,
          pageSize: Number.isFinite(limit) ? Math.min(limit - out.length, 1000) : 0,
          pageToken,
        }),
      );
      for (const pb of res.sandboxes) {
        if (out.length < limit) out.push(this.wrap(pb));
      }
      pageToken = res.nextPageToken;
      // A server that hands back a token it gave before would loop forever:
      // stop there, as the Python SDK does.
      if (seen.has(pageToken)) break;
      seen.add(pageToken);
    } while (pageToken !== "" && out.length < limit);
    return out;
  }

  /** Deletes a sandbox by ID. Deleting twice is not an error. */
  async delete(id: string): Promise<void> {
    await rpc(this.client.deleteSandbox({ id }));
  }

  private wrap(pb: PbSandbox, token?: SandboxToken): Sandbox {
    const info = toSandboxInfo(pb);
    return new Sandbox({
      id: info.id,
      relayUrl: info.relayUrl,
      previewDomain: info.previewDomain,
      previewScheme: info.previewScheme,
      fetch: this.fetch,
      control: this.client,
      info,
      token,
    });
  }
}

class Snapshots {
  /** @internal */
  constructor(private readonly client: SandboxServiceClient) {}

  async list(): Promise<Snapshot[]> {
    const res = await rpc(this.client.listSnapshots({}));
    return res.snapshots.map(toSnapshot);
  }

  async delete(id: string): Promise<void> {
    await rpc(this.client.deleteSnapshot({ id }));
  }
}

export interface CreateConnectionOptions {
  /** Unique per tenant; usable wherever a connection ID is accepted. */
  name: string;
  /** A provider name from `connections.providers()`, such as "e2b" or "daytona". */
  provider: string;
  /**
   * Stored encrypted and never returned. Leave out for a provider that reads
   * no credentials, such as "docker".
   */
  credentials?: { [key: string]: string };
  /** Lower numbers are tried first during placement. */
  priority?: number;
}

export interface UpdateConnectionOptions {
  priority?: number;
  /** Replaces the stored credentials. */
  credentials?: { [key: string]: string };
}

class Connections {
  /** @internal */
  constructor(private readonly client: Client<typeof ConnectionService>) {}

  /** The providers this server supports and the credential keys each reads. */
  async providers(): Promise<Provider[]> {
    const res = await rpc(this.client.listProviders({}));
    return res.providers.map(toProvider);
  }

  async create(options: CreateConnectionOptions): Promise<Connection> {
    const res = await rpc(this.client.createConnection(options));
    return toConnection(required(res.connection, "connection"));
  }

  async list(): Promise<Connection[]> {
    const res = await rpc(this.client.listConnections({}));
    return res.connections.map(toConnection);
  }

  /** Changes a connection's priority or credentials; fields left out stay as they are. */
  async update(id: string, options: UpdateConnectionOptions): Promise<Connection> {
    const res = await rpc(this.client.updateConnection({ id, ...options }));
    return toConnection(required(res.connection, "connection"));
  }

  async delete(id: string): Promise<void> {
    await rpc(this.client.deleteConnection({ id }));
  }

  /** Runs the conformance probe: create, exec, file round trip, agent connect, delete. */
  async test(id: string, options: { image?: string } = {}): Promise<ConnectionTestResult> {
    const res = await rpc(this.client.testConnection({ id, image: options.image }));
    return { ok: res.ok, steps: res.steps.map(toProbeStep) };
  }
}

export interface ListPublicPortsOptions {
  /** Only this sandbox's ports. Defaults to all of the tenant's. */
  sandboxId?: string;
}

function checkPort(port: number): void {
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new FarstarError("invalid_argument", `Invalid port: ${port}. Use a number from 1 to 65535.`);
  }
}

class PublicPorts {
  /** @internal */
  constructor(private readonly client: Client<typeof PublicPortService>) {}

  /**
   * Publishes a port of a sandbox on a public hostname, reachable without a
   * Farstar token. Anyone with the URL reaches the port, so only publish a
   * port whose application authenticates its users itself. Publishing a port
   * that is already public returns its existing hostname.
   */
  async publish(sandboxId: string, port: number): Promise<PublicPort> {
    checkPort(port);
    const res = await rpc(this.client.publishPort({ sandboxId, port }));
    return toPublicPort(required(res.publicPort, "public port"));
  }

  async list(options: ListPublicPortsOptions = {}): Promise<PublicPort[]> {
    const res = await rpc(this.client.listPublicPorts({ sandboxId: options.sandboxId ?? "" }));
    return res.publicPorts.map(toPublicPort);
  }

  /** Revokes the hostname and closes connections open through it. */
  async unpublish(sandboxId: string, port: number): Promise<void> {
    checkPort(port);
    await rpc(this.client.unpublishPort({ sandboxId, port }));
  }
}

export interface PutSecretOptions {
  /**
   * Stored encrypted and never returned. A new value becomes a new version;
   * the placeholder stays the same. Give either `value` or `reference`.
   */
  value?: string;
  /** Read the value from a secret store instead; it is never stored by Farstar. */
  reference?: SecretReference;
  /** Hosts the secret may be sent to (at most 20), such as "api.github.com" or "*.example.com". */
  hosts: string[];
  /** Environment variable set in the sandbox to the placeholder value. */
  env?: string;
  description?: string;
  /**
   * Header rule: the placeholder is only replaced in this header (default
   * "Authorization"), in this form, and refused anywhere else.
   */
  header?: { name?: string; format: HeaderFormat };
}

class Secrets {
  /** @internal */
  constructor(private readonly client: Client<typeof SecretService>) {}

  /** Creates or replaces a secret. */
  async put(name: string, options: PutSecretOptions): Promise<Secret> {
    const { header, reference, ...rest } = options;
    const res = await rpc(
      this.client.putSecret({
        name,
        ...rest,
        ...(reference === undefined ? {} : { reference: { ...reference, version: reference.version ?? 0 } }),
        ...(header === undefined ? {} : { headerName: header.name ?? "", headerFormat: toPbHeaderFormat(header.format) }),
      }),
    );
    return toSecret(required(res.secret, "secret"));
  }

  /** Lists the retained versions of an inline secret, newest first. Values are never returned. */
  async versions(name: string): Promise<SecretVersion[]> {
    const res = await rpc(this.client.listSecretVersions({ name }));
    return res.versions.map(toSecretVersion);
  }

  /** Makes the value of an earlier version current again, as a new version. */
  async rollback(name: string, version: number): Promise<Secret> {
    const res = await rpc(this.client.rollbackSecret({ name, version }));
    return toSecret(required(res.secret, "secret"));
  }

  /** Deletes one retained version; the current version cannot be deleted. */
  async deleteVersion(name: string, version: number): Promise<void> {
    await rpc(this.client.deleteSecretVersion({ name, version }));
  }

  async list(): Promise<Secret[]> {
    const res = await rpc(this.client.listSecrets({}));
    return res.secrets.map(toSecret);
  }

  async delete(name: string): Promise<void> {
    await rpc(this.client.deleteSecret({ name }));
  }
}

export interface PutPoolOptions {
  /** The connection, by ID or name, the pool's sandboxes are created on. */
  connection: string;
  image: string;
  resources?: Resources;
  region?: string;
  /** How many ready sandboxes to keep. */
  size: number;
  /** Replace pooled sandboxes older than this. Defaults to a provider-aware value. */
  maxAge?: Duration;
}

class Pools {
  /** @internal */
  constructor(private readonly client: Client<typeof PoolService>) {}

  /** Creates or replaces a warm pool. */
  async put(name: string, options: PutPoolOptions): Promise<Pool> {
    const res = await rpc(
      this.client.putPool({
        name,
        connection: options.connection,
        image: options.image,
        resources: options.resources,
        region: options.region,
        size: options.size,
        maxAge: options.maxAge === undefined ? undefined : toProtoDuration(options.maxAge),
      }),
    );
    return toPool(required(res.pool, "pool"));
  }

  async list(): Promise<Pool[]> {
    const res = await rpc(this.client.listPools({}));
    return res.pools.map(toPool);
  }

  async delete(name: string): Promise<void> {
    await rpc(this.client.deletePool({ name }));
  }
}

export interface GetUsageOptions {
  /** Start of the period, inclusive. Defaults to 30 days before `end`. */
  start?: Date;
  /** End of the period, exclusive. Defaults to now. */
  end?: Date;
}

class UsageApi {
  /** @internal */
  constructor(private readonly client: Client<typeof UsageService>) {}

  /**
   * How much sandbox time was used within a period, in total and per
   * connection. Without options, the last 30 days.
   */
  async get(options: GetUsageOptions = {}): Promise<Usage> {
    const res = await rpc(
      this.client.getUsage({
        start: options.start === undefined ? undefined : timestampFromDate(options.start),
        end: options.end === undefined ? undefined : timestampFromDate(options.end),
      }),
    );
    return toUsage(res);
  }
}

export interface PutVaultStoreOptions {
  /** Such as "https://vault.example.com:8200". */
  address: string;
  /** KV v2 mount path; "secret" when unset. */
  mount?: string;
  namespace?: string;
  /** PEM bundle trusted for Vault's certificate, besides the system roots. */
  caCert?: string;
  /** AppRole auth mount; "approle" when unset. */
  approleMount?: string;
  /**
   * Stored encrypted and never returned. Required when creating a store;
   * leave it out when replacing one to keep the stored credentials.
   */
  auth?: { token: string } | { roleId: string; secretId: string };
  /** Which auth method the store uses, when `auth` is left out on a replace. */
  authMethod?: "token" | "approle";
  /** How long a value read from the store is cached in memory (default 60 s). */
  cacheTtl?: Duration;
}

class SecretStores {
  /** @internal */
  constructor(private readonly client: Client<typeof SecretStoreService>) {}

  /** Creates or replaces a HashiCorp Vault (KV v2) store. */
  async putVault(name: string, options: PutVaultStoreOptions): Promise<SecretStore> {
    const auth = options.auth;
    const authMethod = auth === undefined ? (options.authMethod ?? "token") : "token" in auth ? "token" : "approle";
    const res = await rpc(
      this.client.putSecretStore({
        name,
        config: {
          case: "vault",
          value: {
            address: options.address,
            mount: options.mount ?? "",
            namespace: options.namespace ?? "",
            caCert: options.caCert ?? "",
            authMethod,
            approleMount: options.approleMount ?? "",
          },
        },
        credentials:
          auth === undefined
            ? { case: undefined }
            : {
                case: "vaultCredentials",
                value: "token" in auth ? { token: auth.token } : { roleId: auth.roleId, secretId: auth.secretId },
              },
        ...(options.cacheTtl === undefined ? {} : { cacheTtl: toProtoDuration(options.cacheTtl) }),
      }),
    );
    return toSecretStore(required(res.store, "store"));
  }

  async list(): Promise<SecretStore[]> {
    const res = await rpc(this.client.listSecretStores({}));
    return res.stores.map(toSecretStore);
  }

  /** Fails while secrets still refer to the store. */
  async delete(name: string): Promise<void> {
    await rpc(this.client.deleteSecretStore({ name }));
  }

  /**
   * Checks that the store is reachable and accepts the credentials, and
   * with `path` and `key` that the value can be read. No value is returned.
   */
  async test(name: string, options: { path?: string; key?: string } = {}): Promise<{ ok: boolean; error: string }> {
    const res = await rpc(this.client.testSecretStore({ name, path: options.path ?? "", key: options.key ?? "" }));
    return { ok: res.ok, error: res.error };
  }
}

export type { Connections, Pools, PublicPorts, Sandboxes, SecretStores, Secrets, Snapshots, UsageApi };

/** The Farstar client. */
export class Farstar {
  readonly sandboxes: Sandboxes;
  readonly snapshots: Snapshots;
  /** Provider connections: your accounts at sandbox providers. */
  readonly connections: Connections;
  /** Secrets injected by the egress proxy; their values never enter a sandbox. */
  readonly secrets: Secrets;
  /** External secret stores (HashiCorp Vault) that secrets can refer to. */
  readonly secretStores: SecretStores;
  /** Warm pools of pre-created sandboxes. */
  readonly pools: Pools;
  /** Ports published on public hostnames, reachable without a token; see docs/public-ports.md. */
  readonly publicPorts: PublicPorts;
  /** How much sandbox time was used. */
  readonly usage: UsageApi;
  /** Named, long-lived units of work in sandboxes; see docs/sessions.md. */
  readonly sessions: Sessions;
  /** Snapshots with a repository's dependencies; see docs/environments.md. */
  readonly environments: Environments;

  constructor(options: FarstarOptions = {}) {
    const apiKey = options.apiKey ?? env("FARSTAR_API_KEY");
    if (apiKey === undefined || apiKey === "") {
      throw new AuthenticationError(
        "No API key. Pass new Farstar({ apiKey }) or set the FARSTAR_API_KEY environment variable.",
      );
    }
    const baseUrl = (options.baseUrl ?? env("FARSTAR_API_URL") ?? DEFAULT_BASE_URL).trim().replace(/\/+$/, "");
    if (!/^https?:\/\/[^/?#]+/i.test(baseUrl)) {
      throw new FarstarError(
        "invalid_argument",
        `Invalid API URL: "${baseUrl}". Use an http:// or https:// URL, such as ${DEFAULT_BASE_URL}.`,
      );
    }
    const timeoutSeconds = durationSeconds(options.timeout ?? DEFAULT_TIMEOUT_SECONDS);
    if (timeoutSeconds <= 0) throw new FarstarError("invalid_argument", "The timeout must be longer than zero.");
    const fetch = options.fetch ?? defaultFetch;
    const auth: Interceptor = (next) => (req) => {
      req.header.set("Authorization", `Bearer ${apiKey}`);
      return next(req);
    };
    const transport = createConnectTransport({
      baseUrl,
      fetch,
      interceptors: [auth],
      defaultTimeoutMs: Math.ceil(timeoutSeconds * 1000),
    });
    const sandboxes = createClient(SandboxService, transport);
    this.sandboxes = new Sandboxes(sandboxes, fetch);
    this.snapshots = new Snapshots(sandboxes);
    this.connections = new Connections(createClient(ConnectionService, transport));
    this.secrets = new Secrets(createClient(SecretService, transport));
    this.secretStores = new SecretStores(createClient(SecretStoreService, transport));
    this.pools = new Pools(createClient(PoolService, transport));
    this.publicPorts = new PublicPorts(createClient(PublicPortService, transport));
    this.usage = new UsageApi(createClient(UsageService, transport));
    this.sessions = new Sessions(createClient(SessionService, transport));
    this.environments = new Environments(createClient(EnvironmentService, transport));
  }

  /**
   * Attaches to a running sandbox with only a sandbox token and no API key.
   * This is the way to use a sandbox from a browser: your backend creates the
   * sandbox and hands the page its ID, relay URL and a token.
   */
  static connect(options: ConnectOptions): Sandbox {
    if (options.id === "") throw new FarstarError("invalid_argument", "The sandbox ID is empty.");
    if (options.token === "") throw new FarstarError("invalid_argument", "The sandbox token is empty.");
    const refresh = options.refreshToken;
    return new Sandbox({
      id: options.id,
      relayUrl: options.relayUrl,
      previewDomain: options.previewDomain ?? "",
      previewScheme: options.previewScheme ?? "https",
      fetch: options.fetch ?? defaultFetch,
      token: { token: options.token },
      refreshToken:
        refresh &&
        (async () => {
          const next = await refresh();
          return typeof next === "string" ? { token: next } : next;
        }),
    });
  }
}
