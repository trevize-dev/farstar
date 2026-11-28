import { type Timestamp, timestampDate } from "@bufbuild/protobuf/wkt";

import { type Duration, fromProtoDuration } from "./duration.js";
import {
  type Capabilities as PbCapabilities,
  type ConnectionUsage as PbConnectionUsage,
  type GetUsageResponse as PbGetUsageResponse,
  type Connection as PbConnection,
  ConnectionHealth as PbConnectionHealth,
  type PlacementAttempt as PbPlacementAttempt,
  type Pool as PbPool,
  type ProbeStep as PbProbeStep,
  type PublicPort as PbPublicPort,
  type Provider as PbProvider,
  type Resources as PbResources,
  type Sandbox as PbSandbox,
  SandboxState as PbSandboxState,
  HeaderFormat as PbHeaderFormat,
  type Secret as PbSecret,
  type SecretStore as PbSecretStore,
  type SecretVersion as PbSecretVersion,
  type Snapshot as PbSnapshot,
} from "./gen/farstar/v1/farstar_pb.js";

export type SandboxState =
  | "unspecified"
  /** Accepted; no provider sandbox exists yet. */
  | "pending"
  /** The provider sandbox exists and the agent is being installed. */
  | "provisioning"
  /** The agent is connected to the relay. */
  | "running"
  | "stopped"
  /** Creation failed on every placement candidate, or the sandbox was lost. */
  | "failed"
  | "deleted";

export interface Resources {
  /** CPU cores; fractional values are allowed where the provider supports it. */
  cpu?: number;
  memoryMb?: number;
  diskGb?: number;
  /** GPU type; only honoured on connections with the gpu capability. */
  gpu?: string;
}

/** One attempt to place a sandbox on a connection. */
export interface PlacementAttempt {
  connectionId: string;
  provider: string;
  /** Empty when the attempt succeeded. */
  error: string;
  /** The provider error kind, such as "capacity" or "rate_limited". */
  errorKind: string;
  durationSeconds: number | undefined;
}

/** The scheme preview URLs are served on. */
export type PreviewScheme = "https" | "http";

/** What the control plane knows about a sandbox. */
export interface SandboxInfo {
  id: string;
  state: SandboxState;
  /** The connection the sandbox was placed on. A sandbox never moves. */
  connectionId: string;
  provider: string;
  providerSandboxId: string;
  image: string;
  region: string;
  resources: Resources | undefined;
  labels: { [name: string]: string };
  createdAt: Date | undefined;
  /** When the sandbox is deleted automatically; undefined means never. */
  expiresAt: Date | undefined;
  relayUrl: string;
  /** Host suffix for previews: port P is at <previewScheme>://P-<id>.<previewDomain>. */
  previewDomain: string;
  /** "https", or "http" on an installation that serves previews without TLS. */
  previewScheme: PreviewScheme;
  /** Why the sandbox is failed. */
  error: string;
  /** Every placement attempt made while creating, in order. */
  attempts: PlacementAttempt[];
  /** Name of the warm pool this sandbox came from, if any. */
  pool: string;
  /** Hosts the sandbox may reach through the egress proxy without a secret. */
  allowedHosts: string[];
}

export interface Snapshot {
  id: string;
  name: string;
  sandboxId: string;
  /** A snapshot can only be restored on the connection it was taken on. */
  connectionId: string;
  provider: string;
  /** True when the snapshot includes process memory, not only disk. */
  includesMemory: boolean;
  createdAt: Date | undefined;
}

export interface Capabilities {
  customImage: boolean;
  stop: boolean;
  snapshot: boolean;
  memorySnapshot: boolean;
  fork: boolean;
  nativeEgressPolicy: boolean;
  gpu: boolean;
  /** Longest sandbox lifetime in seconds; zero means unlimited. */
  maxLifetimeSeconds: number;
  regions: string[];
}

export interface Provider {
  name: string;
  /** Credential keys the provider reads, such as "api_key". */
  credentialKeys: string[];
}

export type ConnectionHealth =
  | "unspecified"
  | "healthy"
  | "unhealthy"
  | "needs_sign_in";

/** One account at one sandbox provider. */
export interface Connection {
  id: string;
  /** Unique per tenant; usable wherever a connection ID is accepted. */
  name: string;
  provider: string;
  /** Lower numbers are tried first during placement. */
  priority: number;
  capabilities: Capabilities | undefined;
  health: ConnectionHealth;
  createdAt: Date | undefined;
}

export interface ProbeStep {
  name: string;
  ok: boolean;
  error: string;
  durationSeconds: number | undefined;
}

export interface ConnectionTestResult {
  ok: boolean;
  steps: ProbeStep[];
}

/** Where a header rule puts a secret: `Bearer <secret>`, `Basic <secret>` or the whole value. */
export type HeaderFormat = "bearer" | "basic" | "raw";

/** A value kept in an external secret store, read when a sandbox needs it. */
export interface SecretReference {
  /** Name of a secret store. */
  store: string;
  /** Path of the secret in the store, such as "app/github". */
  path: string;
  /** Field of the secret holding the value. */
  key: string;
  /** Pins a version of the store's secret; 0 or unset follows the latest. */
  version?: number;
}

export interface Secret {
  name: string;
  /** Hosts the secret may be sent to, such as "api.github.com" or "*.example.com". */
  hosts: string[];
  /** Environment variable set in the sandbox to the placeholder value. */
  env: string;
  /** The placeholder the sandbox sees in place of the value. */
  placeholder: string;
  updatedAt: Date | undefined;
  description: string;
  /** Header rule: the placeholder is only replaced in this header, in this form. */
  header: { name: string; format: HeaderFormat } | undefined;
  /** Current version of an inline value; 0 for a reference. */
  version: number;
  /** Set when the value lives in a secret store. */
  reference: SecretReference | undefined;
}

export interface SecretVersion {
  version: number;
  createdAt: Date | undefined;
  current: boolean;
}

export interface SecretStore {
  name: string;
  /** "vault". */
  kind: string;
  vault:
    | { address: string; mount: string; namespace: string; caCert: string; authMethod: string; approleMount: string }
    | undefined;
  /** How long a value is cached in memory; undefined means the server default (60 s). */
  cacheTtlSeconds: number | undefined;
  createdAt: Date | undefined;
  updatedAt: Date | undefined;
}

export interface Pool {
  name: string;
  connectionId: string;
  image: string;
  resources: Resources | undefined;
  region: string;
  /** How many ready sandboxes to keep. */
  size: number;
  /** How many are ready now. */
  ready: number;
  /** Pooled sandboxes older than this are replaced; zero uses a provider-aware default. */
  maxAgeSeconds: number;
}

/** Sandbox time used on one connection within a period. */
export interface ConnectionUsage {
  connectionId: string;
  provider: string;
  /** Seconds sandboxes on this connection spent started within the period. */
  sandboxSeconds: number;
  /** Sandboxes that were started at any point within the period. */
  sandboxes: number;
}

/** Sandbox time used within a period, in total and per connection. */
export interface Usage {
  /** Start of the period, inclusive. */
  start: Date | undefined;
  /** End of the period, exclusive. */
  end: Date | undefined;
  /** Seconds sandboxes spent started within the period. */
  sandboxSeconds: number;
  /** Sandboxes that were started at any point within the period. */
  sandboxes: number;
  connections: ConnectionUsage[];
}

/** The relay's view of a sandbox's agent connection. */
export interface SandboxStatus {
  connected: boolean;
  /** The tunnel classes that are up: "control" and "data". */
  classes: string[];
}

/** The in-sandbox agent's description of itself. */
export interface AgentInfo {
  version: string;
  hostname: string;
  os: string;
  arch: string;
}

/**
 * A port published on a public hostname, reachable without a Farstar token;
 * see docs/public-ports.md.
 */
export interface PublicPort {
  sandboxId: string;
  port: number;
  /** The hostname's first label. */
  label: string;
  /**
   * Where the port is reachable. Use it as given: it is not built from
   * `label`, and the route behind it may change.
   */
  url: string;
  createdAt: Date | undefined;
}

/** A sandbox token scope. */
export type TokenScope = "exec" | "files" | "ports";

export type { Duration };

// --- Conversions from the generated protobuf types -------------------------

const sandboxStates: { [K in PbSandboxState]: SandboxState } = {
  [PbSandboxState.UNSPECIFIED]: "unspecified",
  [PbSandboxState.PENDING]: "pending",
  [PbSandboxState.PROVISIONING]: "provisioning",
  [PbSandboxState.RUNNING]: "running",
  [PbSandboxState.STOPPED]: "stopped",
  [PbSandboxState.FAILED]: "failed",
  [PbSandboxState.DELETED]: "deleted",
};

const connectionHealths: { [K in PbConnectionHealth]: ConnectionHealth } = {
  [PbConnectionHealth.UNSPECIFIED]: "unspecified",
  [PbConnectionHealth.HEALTHY]: "healthy",
  [PbConnectionHealth.UNHEALTHY]: "unhealthy",
  [PbConnectionHealth.NEEDS_SIGN_IN]: "needs_sign_in",
};

export function toDate(ts: Timestamp | undefined): Date | undefined {
  return ts === undefined ? undefined : timestampDate(ts);
}

function toResources(r: PbResources | undefined): Resources | undefined {
  if (r === undefined) return undefined;
  const out: Resources = {};
  if (r.cpu !== 0) out.cpu = r.cpu;
  if (r.memoryMb !== 0) out.memoryMb = r.memoryMb;
  if (r.diskGb !== 0) out.diskGb = r.diskGb;
  if (r.gpu !== "") out.gpu = r.gpu;
  return out;
}

/** Servers older than the field leave it empty; they serve previews on https. */
export function toPreviewScheme(scheme: string): PreviewScheme {
  return scheme === "http" ? "http" : "https";
}

function toAttempt(a: PbPlacementAttempt): PlacementAttempt {
  return {
    connectionId: a.connectionId,
    provider: a.provider,
    error: a.error,
    errorKind: a.errorKind,
    durationSeconds: fromProtoDuration(a.duration),
  };
}

export function toSandboxInfo(s: PbSandbox): SandboxInfo {
  return {
    id: s.id,
    // A state added by a newer server reads as "unspecified".
    state: sandboxStates[s.state] ?? "unspecified",
    connectionId: s.connectionId,
    provider: s.provider,
    providerSandboxId: s.providerSandboxId,
    image: s.image,
    region: s.region,
    resources: toResources(s.resources),
    labels: { ...s.labels },
    createdAt: toDate(s.createdAt),
    expiresAt: toDate(s.expiresAt),
    relayUrl: s.relayUrl,
    previewDomain: s.previewDomain,
    previewScheme: toPreviewScheme(s.previewScheme),
    error: s.error,
    attempts: s.attempts.map(toAttempt),
    pool: s.pool,
    allowedHosts: [...s.allowedHosts],
  };
}

export function toSnapshot(s: PbSnapshot): Snapshot {
  return {
    id: s.id,
    name: s.name,
    sandboxId: s.sandboxId,
    connectionId: s.connectionId,
    provider: s.provider,
    includesMemory: s.includesMemory,
    createdAt: toDate(s.createdAt),
  };
}

function toCapabilities(c: PbCapabilities | undefined): Capabilities | undefined {
  if (c === undefined) return undefined;
  return {
    customImage: c.customImage,
    stop: c.stop,
    snapshot: c.snapshot,
    memorySnapshot: c.memorySnapshot,
    fork: c.fork,
    nativeEgressPolicy: c.nativeEgressPolicy,
    gpu: c.gpu,
    maxLifetimeSeconds: fromProtoDuration(c.maxLifetime) ?? 0,
    regions: [...c.regions],
  };
}

export function toProvider(p: PbProvider): Provider {
  return { name: p.name, credentialKeys: [...p.credentialKeys] };
}

export function toConnection(c: PbConnection): Connection {
  return {
    id: c.id,
    name: c.name,
    provider: c.provider,
    priority: c.priority,
    capabilities: toCapabilities(c.capabilities),
    health: connectionHealths[c.health] ?? "unspecified",
    createdAt: toDate(c.createdAt),
  };
}

export function toProbeStep(s: PbProbeStep): ProbeStep {
  return { name: s.name, ok: s.ok, error: s.error, durationSeconds: fromProtoDuration(s.duration) };
}

const headerFormats: { readonly [K in HeaderFormat]: PbHeaderFormat } = {
  bearer: PbHeaderFormat.BEARER,
  basic: PbHeaderFormat.BASIC,
  raw: PbHeaderFormat.RAW,
};

export function toPbHeaderFormat(f: HeaderFormat): PbHeaderFormat {
  return headerFormats[f];
}

function fromPbHeaderFormat(f: PbHeaderFormat): HeaderFormat | undefined {
  switch (f) {
    case PbHeaderFormat.BEARER:
      return "bearer";
    case PbHeaderFormat.BASIC:
      return "basic";
    case PbHeaderFormat.RAW:
      return "raw";
    default:
      return undefined;
  }
}

export function toSecret(s: PbSecret): Secret {
  const format = fromPbHeaderFormat(s.headerFormat);
  return {
    name: s.name,
    hosts: [...s.hosts],
    env: s.env,
    placeholder: s.placeholder,
    updatedAt: toDate(s.updatedAt),
    description: s.description,
    header: format === undefined ? undefined : { name: s.headerName, format },
    version: s.version,
    reference:
      s.reference === undefined
        ? undefined
        : { store: s.reference.store, path: s.reference.path, key: s.reference.key, version: s.reference.version },
  };
}

export function toSecretVersion(v: PbSecretVersion): SecretVersion {
  return { version: v.version, createdAt: toDate(v.createdAt), current: v.current };
}

export function toSecretStore(s: PbSecretStore): SecretStore {
  const v = s.config.case === "vault" ? s.config.value : undefined;
  return {
    name: s.name,
    kind: s.kind,
    vault:
      v === undefined
        ? undefined
        : { address: v.address, mount: v.mount, namespace: v.namespace, caCert: v.caCert, authMethod: v.authMethod, approleMount: v.approleMount },
    cacheTtlSeconds: fromProtoDuration(s.cacheTtl),
    createdAt: toDate(s.createdAt),
    updatedAt: toDate(s.updatedAt),
  };
}

export function toPool(p: PbPool): Pool {
  return {
    name: p.name,
    connectionId: p.connectionId,
    image: p.image,
    resources: toResources(p.resources),
    region: p.region,
    size: p.size,
    ready: p.ready,
    maxAgeSeconds: fromProtoDuration(p.maxAge) ?? 0,
  };
}

function toConnectionUsage(u: PbConnectionUsage): ConnectionUsage {
  return {
    connectionId: u.connectionId,
    provider: u.provider,
    sandboxSeconds: Number(u.sandboxSeconds),
    sandboxes: u.sandboxes,
  };
}

export function toUsage(u: PbGetUsageResponse): Usage {
  return {
    start: toDate(u.start),
    end: toDate(u.end),
    sandboxSeconds: Number(u.sandboxSeconds),
    sandboxes: u.sandboxes,
    connections: u.connections.map(toConnectionUsage),
  };
}

export function toPublicPort(p: PbPublicPort): PublicPort {
  return { sandboxId: p.sandboxId, port: p.port, label: p.label, url: p.url, createdAt: toDate(p.createdAt) };
}
