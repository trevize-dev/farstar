export { Farstar } from "./client.js";
export type {
  ConnectOptions,
  Connections,
  CreateConnectionOptions,
  CreateSandboxOptions,
  FarstarOptions,
  GetUsageOptions,
  ListSandboxesOptions,
  Pools,
  PutPoolOptions,
  PutSecretOptions,
  PutVaultStoreOptions,
  Sandboxes,
  SecretStores,
  Secrets,
  Snapshots,
  UpdateConnectionOptions,
  UsageApi,
} from "./client.js";
export { Sandbox } from "./sandbox.js";
export { Environments, Sessions } from "./sessions.js";
export type {
  CreateSessionOptions,
  CreatedSession,
  Environment,
  ListSessionsOptions,
  PutEnvironmentOptions,
  ResumedSession,
  Session,
  SessionActivity,
  SessionSandboxOptions,
  SessionSource,
  SessionState,
  UpdateSessionOptions,
} from "./sessions.js";
export type { CreateTokenOptions, PreviewUrlOptions, WaitUntilRunningOptions } from "./sandbox.js";
export { SandboxFiles } from "./files.js";
export type { FileEntry, FileRequestOptions, WriteFileOptions } from "./files.js";
export { Terminal } from "./terminal.js";
export type { TerminalOptions } from "./terminal.js";
export type { ExecEvent, ExecExitEvent, ExecOptions, ExecOutputEvent, ExecResult } from "./exec.js";
export {
  AuthenticationError,
  CommandTimeoutError,
  FarstarError,
  NotFoundError,
  PermissionDeniedError,
  SandboxNotConnectedError,
  TokenExpiredError,
  WaitTimeoutError,
} from "./errors.js";
export type { FarstarErrorCode } from "./errors.js";
export type { FetchLike, SandboxToken } from "./relay.js";
export type {
  AgentInfo,
  Capabilities,
  Connection,
  ConnectionHealth,
  ConnectionTestResult,
  ConnectionUsage,
  Duration,
  PlacementAttempt,
  Pool,
  PreviewScheme,
  ProbeStep,
  Provider,
  Resources,
  SandboxInfo,
  SandboxState,
  SandboxStatus,
  HeaderFormat,
  Secret,
  SecretReference,
  SecretStore,
  SecretVersion,
  Snapshot,
  TokenScope,
  Usage,
} from "./types.js";

export const version = "0.0.1";
