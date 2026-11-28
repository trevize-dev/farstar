import { isArray, isObject, parseJson } from './encoding.js'
import { FarstarError } from './errors.js'
import type { RelayClient } from './relay.js'

/** How the agent finds out whether a supervised process is working. */
export interface ProcessActivityProbe {
  /** "opencode" asks an opencode 2.4 server for running sessions; "http" expects `{"busy": true|false}`. */
  kind: 'opencode' | 'http'
  url: string
  /** Sent as HTTP Basic credentials. */
  username?: string
  password?: string
}

/** A long-running process the sandbox agent supervises; see docs/sessions.md. */
export interface ProcessSpec {
  /** Program and arguments; not run through a shell. */
  cmd: string[]
  cwd?: string
  /** Added to the agent's environment and stored in the sandbox: no secret values. */
  env?: { [name: string]: string }
  /** Defaults to "always". */
  restart?: 'always' | 'on-failure' | 'never'
  /** Count the sandbox as busy whenever the process runs. */
  keepAwake?: boolean
  /** Count the sandbox as busy while this probe says the process is busy. */
  activity?: ProcessActivityProbe
}

export interface ProcessStatus {
  name: string
  /** "running", "backoff", "exited", "failed" or "stopped". */
  state: string
  pid: number | undefined
  cmd: string[]
  cwd: string
  restart: string
  /** Names of the environment variables; values are never returned. */
  envKeys: string[]
  restarts: number
  exitCode: number | undefined
  busy: boolean | undefined
  /** The most recent failure to start. */
  error: string
  /** Path of the process's log file in the sandbox. */
  log: string
}

/** What the agent reports about activity in the sandbox. */
export interface AgentActivity {
  busy: boolean
  /** Such as "exec", "terminal", "port-forward", "hold:NAME", "process:NAME". */
  reasons: string[]
  lastActiveAt: Date | undefined
  idleSeconds: number
}

const PROCESS_NAME = /^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$/

function checkName(kind: string, name: string): string {
  if (!PROCESS_NAME.test(name)) {
    throw new FarstarError(
      'invalid_argument',
      `Invalid ${kind} name: "${name}". Use 1-63 characters of A-Z, a-z, 0-9, ".", "_" or "-".`,
    )
  }
  return encodeURIComponent(name)
}

function strings(value: unknown): string[] {
  return isArray(value)
    ? value.filter((v): v is string => typeof v === 'string')
    : []
}

function toProcessStatus(value: unknown): ProcessStatus {
  if (!isObject(value))
    throw new FarstarError(
      'internal',
      'The agent returned an unexpected process status.',
    )
  const text = (v: unknown): string => (typeof v === 'string' ? v : '')
  return {
    name: text(value.name),
    state: text(value.state),
    pid: typeof value.pid === 'number' ? value.pid : undefined,
    cmd: strings(value.cmd),
    cwd: text(value.cwd),
    restart: text(value.restart),
    envKeys: strings(value.env_keys),
    restarts: typeof value.restarts === 'number' ? value.restarts : 0,
    exitCode: typeof value.exit_code === 'number' ? value.exit_code : undefined,
    busy: typeof value.busy === 'boolean' ? value.busy : undefined,
    error: text(value.error),
    log: text(value.log),
  }
}

function specBody(spec: ProcessSpec): string {
  return JSON.stringify({
    cmd: spec.cmd,
    cwd: spec.cwd,
    env: spec.env,
    restart: spec.restart,
    keep_awake: spec.keepAwake,
    activity: spec.activity,
  })
}

/** Supervised processes in a sandbox. Needs the exec scope. */
export class SandboxProcesses {
  /** @internal */
  constructor(private readonly relay: RelayClient) {}

  /** Starts a process. The same spec again returns the running process; a different one replaces it. */
  async put(
    name: string,
    spec: ProcessSpec,
    options: { signal?: AbortSignal } = {},
  ): Promise<ProcessStatus> {
    const res = await this.relay.request(
      'PUT',
      `/agent/v1/processes/${checkName('process', name)}`,
      {
        body: specBody(spec),
        contentType: 'application/json',
        signal: options.signal,
      },
    )
    return toProcessStatus(parseJson(await res.text()))
  }

  async get(
    name: string,
    options: { signal?: AbortSignal } = {},
  ): Promise<ProcessStatus> {
    return toProcessStatus(
      await this.relay.json(
        `/agent/v1/processes/${checkName('process', name)}`,
        { signal: options.signal },
      ),
    )
  }

  async list(options: { signal?: AbortSignal } = {}): Promise<ProcessStatus[]> {
    const body = await this.relay.json('/agent/v1/processes', {
      signal: options.signal,
    })
    return isArray(body) ? body.map(toProcessStatus) : []
  }

  async restart(
    name: string,
    options: { signal?: AbortSignal } = {},
  ): Promise<ProcessStatus> {
    const res = await this.relay.request(
      'POST',
      `/agent/v1/processes/${checkName('process', name)}/restart`,
      {
        signal: options.signal,
      },
    )
    return toProcessStatus(parseJson(await res.text()))
  }

  /** The last `tail` lines of the process's log. */
  async logs(
    name: string,
    options: { tail?: number; signal?: AbortSignal } = {},
  ): Promise<string> {
    const res = await this.relay.request(
      'GET',
      `/agent/v1/processes/${checkName('process', name)}/logs`,
      {
        query:
          options.tail === undefined
            ? undefined
            : { tail: String(options.tail) },
        signal: options.signal,
      },
    )
    return res.text()
  }

  /** Stops the process and forgets it. */
  async remove(
    name: string,
    options: { signal?: AbortSignal } = {},
  ): Promise<void> {
    await this.relay.request(
      'DELETE',
      `/agent/v1/processes/${checkName('process', name)}`,
      { signal: options.signal },
    )
  }
}

/** What keeps a sandbox busy, and keep-alive holds. */
export class SandboxActivity {
  /** @internal */
  constructor(private readonly relay: RelayClient) {}

  async get(options: { signal?: AbortSignal } = {}): Promise<AgentActivity> {
    const body = await this.relay.json('/agent/v1/activity', {
      signal: options.signal,
    })
    if (!isObject(body))
      throw new FarstarError(
        'internal',
        'The agent returned unexpected activity.',
      )
    const last =
      typeof body.last_active_at === 'string'
        ? new Date(body.last_active_at)
        : undefined
    return {
      busy: body.busy === true,
      reasons: strings(body.reasons),
      lastActiveAt:
        last !== undefined && !Number.isNaN(last.getTime()) ? last : undefined,
      idleSeconds:
        typeof body.idle_seconds === 'number' ? body.idle_seconds : 0,
    }
  }

  /** Keeps the sandbox busy for `ttlSeconds` (at most a day) or until released. Holding again renews it. Needs exec. */
  async hold(
    name: string,
    ttlSeconds: number,
    options: { signal?: AbortSignal } = {},
  ): Promise<void> {
    if (!Number.isInteger(ttlSeconds) || ttlSeconds < 1) {
      throw new FarstarError(
        'invalid_argument',
        `Invalid hold time: ${ttlSeconds}. Use a whole number of seconds.`,
      )
    }
    await this.relay.request(
      'PUT',
      `/agent/v1/activity/holds/${checkName('hold', name)}`,
      {
        body: JSON.stringify({ ttl_seconds: ttlSeconds }),
        contentType: 'application/json',
        signal: options.signal,
      },
    )
  }

  async release(
    name: string,
    options: { signal?: AbortSignal } = {},
  ): Promise<void> {
    await this.relay.request(
      'DELETE',
      `/agent/v1/activity/holds/${checkName('hold', name)}`,
      {
        signal: options.signal,
      },
    )
  }
}
