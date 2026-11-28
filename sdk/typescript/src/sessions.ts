import type { Client } from '@connectrpc/connect'

import {
  type Duration,
  fromProtoDuration,
  toProtoDuration,
} from './duration.js'
import { FarstarError } from './errors.js'
import {
  type EnvironmentService,
  type Environment as PbEnvironment,
  type Session as PbSession,
  SandboxState as PbSandboxState,
  SessionState as PbSessionState,
  type SessionService,
} from './gen/farstar/v1/farstar_pb.js'
import type { SandboxToken } from './relay.js'
import { rpc } from './sandbox.js'
import { type Resources, type SandboxState, toDate } from './types.js'

/**
 * A session is a named, long-lived unit of work in a sandbox: the sandbox,
 * the checkout in it, the tool that runs there and where the work came from.
 * It keeps running when its client goes away. See docs/sessions.md.
 */
export type SessionState =
  | 'unspecified'
  | 'starting'
  | 'running'
  | 'stopped'
  | 'lost'
  | 'ended'

const sessionStates: { [K in PbSessionState]: SessionState } = {
  [PbSessionState.UNSPECIFIED]: 'unspecified',
  [PbSessionState.STARTING]: 'starting',
  [PbSessionState.RUNNING]: 'running',
  [PbSessionState.STOPPED]: 'stopped',
  [PbSessionState.LOST]: 'lost',
  [PbSessionState.ENDED]: 'ended',
}

const sandboxStates: { [K in PbSandboxState]: SandboxState } = {
  [PbSandboxState.UNSPECIFIED]: 'unspecified',
  [PbSandboxState.PENDING]: 'pending',
  [PbSandboxState.PROVISIONING]: 'provisioning',
  [PbSandboxState.RUNNING]: 'running',
  [PbSandboxState.STOPPED]: 'stopped',
  [PbSandboxState.FAILED]: 'failed',
  [PbSandboxState.DELETED]: 'deleted',
}

/** Where a session's work came from. */
export interface SessionSource {
  /**
   * Identity of the repository, the same on every clone: "github.com/acme/app",
   * or "root:<sha>" of its first commit when it has no remote.
   */
  repo: string
  /** Absolute path of the local checkout, on `host`. */
  repoPath: string
  host: string
  baseBranch: string
  baseCommit: string
}

/** What the sandbox's agent last reported about activity. */
export interface SessionActivity {
  busy: boolean
  /** Such as "exec", "terminal", "port-forward", "hold:NAME", "process:NAME". */
  reasons: string[]
  lastActiveAt: Date | undefined
  checkedAt: Date | undefined
}

export interface Session {
  id: string
  name: string
  state: SessionState
  sandboxId: string
  sandboxState: SandboxState
  /** The tool running in the session, such as "opencode" or "t3code". */
  tool: string
  toolConfig: { [key: string]: string }
  source: SessionSource
  directory: string
  branch: string
  /** The environment the session started from, if any. */
  environment: string
  /** Seconds of idle time after which the sandbox is stopped; 0 means never. */
  autoStopAfterSeconds: number
  activity: SessionActivity | undefined
  /** "idle" or "user" while the sandbox is stopped. */
  stopReason: string
  /** False when the provider cannot stop sandboxes: an idle session keeps costing money. */
  canStop: boolean
  connectionId: string
  provider: string
  createdAt: Date | undefined
  updatedAt: Date | undefined
  endedAt: Date | undefined
}

export function toSession(s: PbSession): Session {
  const src = s.source
  const act = s.activity
  return {
    id: s.id,
    name: s.name,
    state: sessionStates[s.state],
    sandboxId: s.sandboxId,
    sandboxState: sandboxStates[s.sandboxState],
    tool: s.tool,
    toolConfig: { ...s.toolConfig },
    source: {
      repo: src?.repo ?? '',
      repoPath: src?.repoPath ?? '',
      host: src?.host ?? '',
      baseBranch: src?.baseBranch ?? '',
      baseCommit: src?.baseCommit ?? '',
    },
    directory: s.directory,
    branch: s.branch,
    environment: s.environment,
    autoStopAfterSeconds: fromProtoDuration(s.autoStopAfter) ?? 0,
    activity:
      act === undefined
        ? undefined
        : {
            busy: act.busy,
            reasons: [...act.reasons],
            lastActiveAt: toDate(act.lastActiveAt),
            checkedAt: toDate(act.checkedAt),
          },
    stopReason: s.stopReason,
    canStop: s.canStop,
    connectionId: s.connectionId,
    provider: s.provider,
    createdAt: toDate(s.createdAt),
    updatedAt: toDate(s.updatedAt),
    endedAt: toDate(s.endedAt),
  }
}

/** The sandbox a new session creates. */
export interface SessionSandboxOptions {
  image?: string
  /** Restore from this snapshot ID. */
  snapshot?: string
  resources?: Resources
  env?: { [name: string]: string }
  labels?: { [name: string]: string }
  connections?: string[]
  region?: string
  lifetime?: Duration
  secrets?: string[]
  allowedHosts?: string[]
}

export interface CreateSessionOptions {
  /** Generated when left out. */
  name?: string
  /** Run the session on this existing sandbox... */
  sandboxId?: string
  /** ...or create its sandbox. Exactly one of the two. */
  sandbox?: SessionSandboxOptions
  tool?: string
  toolConfig?: { [key: string]: string }
  source?: Partial<SessionSource>
  directory?: string
  branch?: string
  environment?: string
  /** Defaults to 30 minutes; 0 means never. */
  autoStopAfter?: Duration
}

export interface CreatedSession {
  session: Session
  /** Set when the call created the sandbox. */
  createdSandboxId: string | undefined
  /** A sandbox token with the exec, files and ports scopes. */
  token: SandboxToken
}

export interface ResumedSession {
  session: Session
  /** True when the call started a stopped sandbox. */
  started: boolean
  token: SandboxToken
}

export interface ListSessionsOptions {
  includeEnded?: boolean
  /** Only sessions of this repository (`source.repo`). */
  repo?: string
  tool?: string
}

export interface UpdateSessionOptions {
  /** Merged into the stored config; an empty value removes the key. */
  toolConfig?: { [key: string]: string }
  branch?: string
  directory?: string
  autoStopAfter?: Duration
  baseCommit?: string
}

function required<T>(value: T | undefined, what: string): T {
  if (value === undefined)
    throw new FarstarError('internal', `The server returned no ${what}.`)
  return value
}

function token(
  value: string,
  expiresAt: Parameters<typeof toDate>[0],
): SandboxToken {
  return { token: value, expiresAt: toDate(expiresAt) }
}

export class Sessions {
  /** @internal */
  constructor(private readonly client: Client<typeof SessionService>) {}

  /** Creates a session, and its sandbox unless `sandboxId` is given. */
  async create(options: CreateSessionOptions): Promise<CreatedSession> {
    const sb = options.sandbox
    const res = await rpc(
      this.client.createSession({
        name: options.name,
        sandboxId: options.sandboxId,
        sandbox:
          sb === undefined
            ? undefined
            : {
                image: sb.image,
                snapshotId: sb.snapshot,
                resources: sb.resources,
                env: sb.env,
                labels: sb.labels,
                connections: sb.connections,
                region: sb.region,
                lifetime:
                  sb.lifetime === undefined
                    ? undefined
                    : toProtoDuration(sb.lifetime),
                secrets: sb.secrets,
                allowedHosts: sb.allowedHosts,
              },
        tool: options.tool,
        toolConfig: options.toolConfig,
        source: options.source,
        directory: options.directory,
        branch: options.branch,
        environment: options.environment,
        autoStopAfter:
          options.autoStopAfter === undefined
            ? undefined
            : toProtoDuration(options.autoStopAfter),
      }),
    )
    return {
      session: toSession(required(res.session, 'session')),
      createdSandboxId: res.createdSandbox?.id,
      token: token(res.token, res.tokenExpiresAt),
    }
  }

  /** By ID, or by the name of a session that has not ended. */
  async get(idOrName: string): Promise<Session> {
    const res = await rpc(this.client.getSession({ id: idOrName }))
    return toSession(required(res.session, 'session'))
  }

  async list(options: ListSessionsOptions = {}): Promise<Session[]> {
    const res = await rpc(this.client.listSessions(options))
    return res.sessions.map(toSession)
  }

  async update(
    idOrName: string,
    options: UpdateSessionOptions,
  ): Promise<Session> {
    const res = await rpc(
      this.client.updateSession({
        id: idOrName,
        toolConfig: options.toolConfig,
        branch: options.branch,
        directory: options.directory,
        baseCommit: options.baseCommit,
        autoStopAfter:
          options.autoStopAfter === undefined
            ? undefined
            : toProtoDuration(options.autoStopAfter),
      }),
    )
    return toSession(required(res.session, 'session'))
  }

  /** Starts the session's sandbox when it is stopped and returns a token for it. */
  async resume(idOrName: string): Promise<ResumedSession> {
    const res = await rpc(this.client.resumeSession({ id: idOrName }))
    return {
      session: toSession(required(res.session, 'session')),
      started: res.started,
      token: token(res.token, res.tokenExpiresAt),
    }
  }

  /** Ends the session and deletes its sandbox unless `keepSandbox` is set. */
  async end(
    idOrName: string,
    options: { keepSandbox?: boolean } = {},
  ): Promise<Session> {
    const res = await rpc(
      this.client.endSession({
        id: idOrName,
        keepSandbox: options.keepSandbox,
      }),
    )
    return toSession(required(res.session, 'session'))
  }
}

/**
 * An environment is a snapshot with a repository's dependencies and tools
 * installed, and the recipe that produced it. It can only be restored on the
 * connection it was built on. See docs/environments.md.
 */
export interface Environment {
  id: string
  name: string
  repo: string
  snapshotId: string
  connectionId: string
  provider: string
  recipe: string
  recipePath: string
  recipeHash: string
  image: string
  baseCommit: string
  tools: { [name: string]: string }
  ports: number[]
  /** 0 means the recipe sets no default. */
  autoStopAfterSeconds: number
  directory: string
  builtAt: Date | undefined
  buildDurationSeconds: number
}

export function toEnvironment(e: PbEnvironment): Environment {
  return {
    id: e.id,
    name: e.name,
    repo: e.repo,
    snapshotId: e.snapshotId,
    connectionId: e.connectionId,
    provider: e.provider,
    recipe: e.recipe,
    recipePath: e.recipePath,
    recipeHash: e.recipeHash,
    image: e.image,
    baseCommit: e.baseCommit,
    tools: { ...e.tools },
    ports: [...e.ports],
    autoStopAfterSeconds: fromProtoDuration(e.autoStopAfter) ?? 0,
    directory: e.directory,
    builtAt: toDate(e.builtAt),
    buildDurationSeconds: fromProtoDuration(e.buildDuration) ?? 0,
  }
}

export interface PutEnvironmentOptions {
  repo?: string
  /** The snapshot of the built sandbox. */
  snapshotId: string
  recipe?: string
  recipePath?: string
  recipeHash?: string
  image?: string
  baseCommit?: string
  tools?: { [name: string]: string }
  ports?: number[]
  autoStopAfter?: Duration
  directory?: string
  buildDuration?: Duration
}

export class Environments {
  /** @internal */
  constructor(private readonly client: Client<typeof EnvironmentService>) {}

  /** Records an environment, replacing one of the same name (and deleting its old snapshot). */
  async put(
    name: string,
    options: PutEnvironmentOptions,
  ): Promise<Environment> {
    const res = await rpc(
      this.client.putEnvironment({
        name,
        repo: options.repo,
        snapshotId: options.snapshotId,
        recipe: options.recipe,
        recipePath: options.recipePath,
        recipeHash: options.recipeHash,
        image: options.image,
        baseCommit: options.baseCommit,
        tools: options.tools,
        ports: options.ports,
        directory: options.directory,
        autoStopAfter:
          options.autoStopAfter === undefined
            ? undefined
            : toProtoDuration(options.autoStopAfter),
        buildDuration:
          options.buildDuration === undefined
            ? undefined
            : toProtoDuration(options.buildDuration),
      }),
    )
    return toEnvironment(required(res.environment, 'environment'))
  }

  async get(name: string): Promise<Environment> {
    const res = await rpc(this.client.getEnvironment({ name }))
    return toEnvironment(required(res.environment, 'environment'))
  }

  /** Lists environments, optionally of one repository. */
  async list(options: { repo?: string } = {}): Promise<Environment[]> {
    const res = await rpc(this.client.listEnvironments({ repo: options.repo }))
    return res.environments.map(toEnvironment)
  }

  /** Deletes the environment and its snapshot. */
  async delete(name: string): Promise<void> {
    await rpc(this.client.deleteEnvironment({ name }))
  }
}
