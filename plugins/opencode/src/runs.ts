import type { OpenCodeClient } from '@opencode/client'
import { Farstar, type Sandbox, type Session } from 'farstar'
// Runs: one Farstar session (one sandbox) with one opencode session on the sandbox's own opencode server. A run is
// created once per key (a tool call, a command, a Desktop pick), recorded in opencode's plugin storage at every step,
// and found again after a retry or a restart, so a retried call never starts a second sandbox or sends the task twice.
//
// The remote session is a real opencode session: the user opens it in OpenCode Desktop (a server entry) or from a
// second terminal, and talks to the remote agent directly. The plugin only sends the task, follows the remote agent
// until it finishes or waits for the user, and keeps the record up to date for status, notifications and the server
// list.
//
// The rule for ending: a run whose work finished keeps its session, and the sandbox stops by itself after the idle
// time (`autoStopMinutes`, default 30). `bring-back` fetches the work and keeps the session; `end` fetches the work,
// ends the session and deletes the sandbox; `stop` only stops the sandbox.
import { chmod, mkdir, writeFile } from 'node:fs/promises'
import { homedir, hostname } from 'node:os'
import { join } from 'node:path'

import { Problem, explain, notSignedIn } from './errors.ts'
import { modelRef } from './models.ts'
import { type Forward, startForward } from './forward.ts'
import {
  type LocalRepo,
  branchLabel,
  defaultSessionName,
  openRepo,
  repoIdentity,
  sessionNameCandidate,
} from './git.ts'
import {
  FREE_HOSTS,
  FREE_PROVIDER,
  type ProviderEntry,
  SUBSCRIPTION_HOSTS,
} from './providers.ts'
import {
  type Outcome,
  type RemoteLogin,
  awaitOutcome,
  ensureRemoteLogin,
  waitRemoteLogin,
  lastAnswer,
  newMessageID,
  pairToken,
  promptOnce,
  remoteClient,
  remoteClockOffset,
} from './remote.ts'
import {
  type Pulled,
  type SandboxFacts,
  type Say,
  bringBack,
  changes,
  ensureOpencode,
  probe,
  sendRepo,
  serverPassword,
  startServer,
  waitForServer,
} from './sandbox.ts'
import {
  OPENCODE_PORT,
  OPENCODE_PROCESS,
  OPENCODE_RELEASE_HOSTS,
  OPENCODE_VERSION,
  TOOL_OPENCODE,
} from './scripts.ts'

export type RunStatus =
  | 'starting'
  | 'running'
  | 'needs_input'
  | 'idle'
  | 'failed'
  | 'stopped'
  | 'ended'
export const RUN_STATUSES: readonly RunStatus[] = [
  'starting',
  'running',
  'needs_input',
  'idle',
  'failed',
  'stopped',
  'ended',
]
/** Who started the run: the `farstar_delegate` tool, the `/farstar <task>` command, or a Desktop server entry. */
export type RunOrigin = 'tool' | 'command' | 'desktop'
/** How the sandbox reaches the model: an opencode free model, an API key, or the ChatGPT subscription. */
export type RunAccess = 'free' | 'key' | 'subscription'

/** What the plugin keeps about a run in its storage. Plain JSON. */
export type RunRecord = {
  /** The Farstar session's name: what the user types in `/farstar stop NAME`. */
  name: string
  sessionId: string
  sandboxId: string
  title: string
  /** The task sent to the remote agent; empty for a Desktop sandbox, where the user types the first prompt. */
  task: string
  status: RunStatus
  origin: RunOrigin
  /** Checkout directory in the sandbox: the local repository's path. */
  directory: string
  repoRoot: string
  head: string
  /** `provider/model` the sandbox's opencode uses. */
  model: string
  access: RunAccess
  bin: string
  /** The local session that delegated the task; reports go there. */
  localSessionID: string
  remoteSessionID: string
  /** Message ID of the task prompt on the remote, chosen once and recorded before it is sent. */
  promptID: string
  /** What the remote agent waits for, in one line, while `needs_input`. */
  pending: string
  /** The remote agent's final answer, once it finished. */
  result: string
  /** Summary of what changed in the sandbox checkout, once it finished. */
  changes: string
  /** The final answer reached the local session (as the tool's result or a message). */
  reported: boolean
  error: string
  branch: string
  /** Removed from the Desktop server list by the user; still listed by `/farstar status`. */
  hidden: boolean
  createdAt: number
  updatedAt: number
}

export interface Model {
  readonly providerID: string
  readonly id: string
  /** opencode's model variant, such as `high`; the model's default when unset. */
  readonly variant?: string
}

export interface Storage {
  get(key: string): Promise<unknown>
  set(key: string, value: RunRecord | string): Promise<void>
  remove(key: string): Promise<void>
  keys(prefix: string): Promise<string[]>
}

/** What the run manager needs for runs on the ChatGPT subscription; index.ts provides it. */
export interface SubscriptionHooks {
  /**
   * Re-reads the local ChatGPT login, replaces the Farstar secret when the access token changed, and returns what the
   * sandbox's opencode needs. Fails with a problem the user can read when the login is gone or dead.
   */
  readonly login: () => Promise<RemoteLogin>
  /** The message for a failed remote turn of a subscription run when the token was refused, else undefined. */
  readonly explain: (failure: string) => Promise<string | undefined>
}

export interface RunManagerOptions {
  readonly apiUrl: string
  /** The API key from the plugin option, FARSTAR_API_KEY, or the stored sign-in; undefined when not signed in. */
  readonly apiKey: () => Promise<string | undefined>
  readonly storage: Storage
  /** Local repository directory (the opencode project). */
  readonly directory: string
  readonly autoStopMinutes: number
  readonly image?: string
  readonly connections?: readonly string[]
  readonly allowHosts: readonly string[]
  /** Merged into the sandbox opencode's config (OPENCODE_CONFIG_CONTENT). */
  readonly remoteConfig: { readonly [key: string]: unknown }
  readonly log: (...parts: unknown[]) => void
  readonly onUpdate: (run: RunRecord) => void
  /** Makes the opencode client for a forwarded URL; tests replace it. */
  readonly client?: (url: string, password: string) => OpenCodeClient
  /** Where `attach` writes the session token for a second terminal; default the user cache directory. */
  readonly tokenDir?: string
  readonly subscription?: SubscriptionHooks
}

interface Live {
  sandbox: Sandbox
  facts: SandboxFacts
  forward: Forward
  password: string
  remote: OpenCodeClient
  clockOffset: number
  /** A pairing session token for the apps, minted once per connection. */
  token?: string
}

/** What waiting for a run ended with: the remote outcome, or still running when the wait ran out. */
export type Waited = Outcome | { readonly kind: 'running' }

function str(value: unknown, fallback = ''): string {
  return typeof value === 'string' ? value : fallback
}

function statusOf(value: unknown): RunStatus | undefined {
  return RUN_STATUSES.find((s) => s === value)
}

function accessOf(value: unknown, model: string): RunAccess {
  if (value === 'free' || value === 'key' || value === 'subscription')
    return value
  // Runs of plugin 0.2 and earlier: a free model or an API key.
  return model.startsWith(`${FREE_PROVIDER.id}/`) ? 'free' : 'key'
}

function originOf(value: unknown): RunOrigin {
  // Runs of plugin 0.1.0 were "subagent" (the removed cloud subagent): treat them like tool runs.
  return value === 'command' || value === 'desktop' ? value : 'tool'
}

/** Reads a stored run, also one written by plugin 0.1.0 (child sessions, turns), or undefined when it is not one. */
export function readRunRecord(value: unknown): RunRecord | undefined {
  if (typeof value !== 'object' || value === null) return undefined
  const get = (key: string): unknown => Reflect.get(value, key)
  const name = str(get('name'))
  const sessionId = str(get('sessionId'))
  const status = statusOf(get('status'))
  if (!name || !sessionId || !status) return undefined
  const num = (key: string): number => {
    const v = get(key)
    return typeof v === 'number' && Number.isFinite(v) ? v : 0
  }
  const pending = get('pending')
  return {
    name,
    sessionId,
    sandboxId: str(get('sandboxId')),
    title: str(get('title'), name),
    task: str(get('task')),
    status,
    origin: originOf(get('origin')),
    directory: str(get('directory')),
    repoRoot: str(get('repoRoot')),
    head: str(get('head')),
    model: str(get('model')),
    access: accessOf(get('access'), str(get('model'))),
    bin: str(get('bin')),
    localSessionID: str(get('localSessionID')) || str(get('parentSessionID')),
    remoteSessionID: str(get('remoteSessionID')),
    promptID: str(get('promptID')) || str(get('lastPrompt')),
    pending: typeof pending === 'string' ? pending : '',
    result: str(get('result')),
    changes: str(get('changes')),
    reported: get('reported') === true,
    error: str(get('error')),
    branch: str(get('branch')),
    hidden: get('hidden') === true,
    createdAt: num('createdAt') || Date.now(),
    updatedAt: num('updatedAt'),
  }
}

/** What a run's status is again once its stopped sandbox runs: what the remote agent last did. */
export function settledStatus(run: Pick<RunRecord, 'pending' | 'error'>): RunStatus {
  if (run.pending) return 'needs_input'
  return run.error ? 'failed' : 'idle'
}

/**
 * A local Farstar (`farstar local`) on macOS gives sandboxes `host.docker.internal` as the relay, a name only
 * containers resolve. Like the CLI, dial it on loopback when the API itself is on loopback.
 */
export function localRelayUrl(url: string, apiUrl: string): string {
  try {
    const api = new URL(apiUrl)
    const target = new URL(url)
    if (
      target.hostname === 'host.docker.internal' &&
      (api.hostname === '127.0.0.1' || api.hostname === 'localhost')
    ) {
      target.hostname = '127.0.0.1'
      return target.toString().replace(/\/$/, '')
    }
  } catch {
    // Not a URL: leave it.
  }
  return url
}

/** A Farstar session name from what the user asked for, or undefined when nothing usable is left of it. */
export function sessionNameFrom(
  wanted: string | undefined,
): string | undefined {
  if (!wanted) return undefined
  let name = wanted
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, '-')
    .replace(/^[-._]+|[-._]+$/g, '')
  if (name.length > 50) name = name.slice(0, 50).replace(/[-._]+$/, '')
  return /^[a-z0-9][a-z0-9._-]{0,62}$/.test(name) ? name : undefined
}

const HOLD_TTL = 180
const HOLD_RENEW_MS = 60_000

function holdName(): string {
  const host =
    hostname()
      .replace(/[^A-Za-z0-9._-]+/g, '-')
      .replace(/^[-._]+|[-._]+$/g, '')
      .slice(0, 40) || 'client'
  return `opencode-plugin-${host}`
}

function defaultTokenDir(): string {
  const base =
    process.env.XDG_CACHE_HOME ||
    (process.platform === 'darwin'
      ? join(homedir(), 'Library', 'Caches')
      : join(homedir(), '.cache'))
  return join(base, 'farstar', 'opencode-plugin')
}

export interface CreateInput {
  /** Idempotency key: the same key always gets the same run. */
  readonly key: string
  readonly title: string
  readonly task: string
  /** The Farstar session name the user asked for. */
  readonly name?: string
  readonly origin: RunOrigin
  readonly localSessionID?: string
  readonly provider: ProviderEntry
  readonly model: Model
  readonly access: RunAccess
  /** The Farstar secret the sandbox gets; none for a free model. */
  readonly secret?: string
  readonly say: Say
  readonly signal?: AbortSignal
  /** Repository directory; default the plugin's location. */
  readonly directory?: string
}

export class RunManager {
  readonly #o: RunManagerOptions
  readonly #live = new Map<string, Live>()
  readonly #connecting = new Map<string, Promise<Live>>()
  readonly #creating = new Map<string, Promise<RunRecord>>()
  readonly #following = new Map<string, Promise<Outcome>>()
  readonly #waiters = new Map<string, Set<(outcome: Outcome) => void>>()
  readonly #progress = new Map<string, Set<(line: string) => void>>()
  #client: { key: string; farstar: Farstar } | undefined
  #closed = false
  readonly #stop = new AbortController()

  constructor(options: RunManagerOptions) {
    this.#o = options
  }

  /** The Farstar client, or a "not signed in" problem. */
  async farstar(): Promise<Farstar> {
    const key = await this.#o.apiKey()
    if (!key) throw notSignedIn()
    if (this.#client?.key !== key)
      this.#client = {
        key,
        farstar: new Farstar({
          apiKey: key,
          baseUrl: this.#o.apiUrl,
          fetch: (input, init) => {
            const url =
              typeof input === 'string'
                ? input
                : input instanceof URL
                  ? input.toString()
                  : input.url
            const local = localRelayUrl(url, this.#o.apiUrl)
            if (local === url) return fetch(input, init)
            return fetch(
              input instanceof Request ? new Request(local, input) : local,
              init,
            )
          },
        }),
      }
    return this.#client.farstar
  }

  // ---- records ---------------------------------------------------------------------------------------------------

  async get(name: string): Promise<RunRecord | undefined> {
    return readRunRecord(await this.#o.storage.get(`runs/${name}`))
  }

  async byKey(key: string): Promise<RunRecord | undefined> {
    const name = await this.#o.storage.get(`key/${key}`)
    return typeof name === 'string' ? this.get(name) : undefined
  }

  async list(): Promise<RunRecord[]> {
    const out: RunRecord[] = []
    for (const key of await this.#o.storage.keys('runs/')) {
      const run = await this.get(key.slice('runs/'.length))
      if (run) out.push(run)
    }
    return out.sort((a, b) => b.createdAt - a.createdAt)
  }

  async save(run: RunRecord, notify = true): Promise<void> {
    run.updatedAt = Date.now()
    await this.#o.storage.set(`runs/${run.name}`, run)
    if (notify) this.#o.onUpdate({ ...run })
  }

  // ---- creating --------------------------------------------------------------------------------------------------

  /**
   * Creates the run: a Farstar session with the repository, opencode's server and one remote opencode session. At
   * most once per `key`: concurrent and repeated calls with the same key get the same run.
   */
  create(input: CreateInput): Promise<RunRecord> {
    const running = this.#creating.get(input.key)
    if (running) return running
    const promise = this.#create(input).finally(() =>
      this.#creating.delete(input.key),
    )
    this.#creating.set(input.key, promise)
    return promise
  }

  async #create(input: CreateInput): Promise<RunRecord> {
    const farstar = await this.farstar()
    const repo = await openRepo(input.directory ?? this.#o.directory)
    let run = await this.byKey(input.key)
    if (run?.status === 'ended') run = undefined
    if (run?.remoteSessionID) {
      await this.connect(run, {
        resume: true,
        say: input.say,
        signal: input.signal,
      })
      return run
    }
    // A plugin that restarted between creating the session and recording it finds the session by its tag.
    if (!run) run = await this.#adopt(farstar, input, repo)
    if (!run) {
      input.say('creating a sandbox')
      const created = await this.#createSession(
        farstar,
        repo,
        await repoIdentity(repo),
        input,
      )
      run = this.#record(created.session, input, repo)
      await this.#o.storage.set(`key/${input.key}`, run.name)
      await this.save(run)
    }
    try {
      const sandbox = await farstar.sandboxes.get(run.sandboxId)
      if (sandbox.state === 'stopped')
        await farstar.sessions.resume(run.sessionId)
      input.say('waiting for the sandbox')
      await this.#waitConnected(sandbox, input.signal)
      const facts = await probe(sandbox, input.signal)
      const sent = await sendRepo(
        sandbox,
        facts,
        repo,
        run.directory,
        input.say,
        input.signal,
      )
      input.say(sent.summary)
      run.bin = await ensureOpencode(sandbox, facts, input.say, input.signal)
      await this.save(run, false)
      input.say('starting opencode in the sandbox')
      const live =
        this.#live.get(run.name) ??
        (await this.#startLive(run, sandbox, facts, input.signal))
      const remoteSession = await live.remote.session.create({
        title: input.title,
        location: { directory: run.directory },
        model: {
          providerID: input.model.providerID,
          id: input.model.id,
          ...(input.model.variant ? { variant: input.model.variant } : {}),
        },
        metadata: {
          farstarSession: run.name,
          ...(input.localSessionID
            ? { localSession: input.localSessionID }
            : {}),
        },
      })
      run.remoteSessionID = remoteSession.id
      run.status = run.task ? 'running' : 'idle'
      await farstar.sessions
        .update(run.sessionId, {
          toolConfig: { remote_session: remoteSession.id },
        })
        .catch(() => undefined)
      await this.save(run)
      return run
    } catch (error) {
      run.status = 'failed'
      run.error = explain(error, this.#o.apiUrl).message
      await this.save(run)
      // A session that never got its server running holds no work: do not leave it behind (as the CLI does).
      // Not after a dropped call or a plugin reload: the retry adopts the session.
      if (!run.remoteSessionID && !input.signal?.aborted && !this.#closed)
        await this.#endQuietly(run)
      throw error
    }
  }

  #record(session: Session, input: CreateInput, repo: LocalRepo): RunRecord {
    return {
      name: session.name,
      sessionId: session.id,
      sandboxId: session.sandboxId,
      title: input.title,
      task: input.task,
      status: 'starting',
      origin: input.origin,
      directory: session.directory || repo.root,
      repoRoot: repo.root,
      head: repo.head,
      model: modelRef(input.model),
      access: input.access,
      bin: '',
      localSessionID: input.localSessionID ?? '',
      remoteSessionID: session.toolConfig.remote_session ?? '',
      promptID: '',
      pending: '',
      result: '',
      changes: '',
      reported: false,
      error: '',
      branch: '',
      hidden: false,
      createdAt: session.createdAt?.getTime() ?? Date.now(),
      updatedAt: Date.now(),
    }
  }

  async #adopt(
    farstar: Farstar,
    input: CreateInput,
    repo: LocalRepo,
  ): Promise<RunRecord | undefined> {
    const sessions = await farstar.sessions.list({ tool: TOOL_OPENCODE })
    const found = sessions.find(
      (s) =>
        s.toolConfig.plugin_key === input.key &&
        s.state !== 'ended' &&
        s.state !== 'lost',
    )
    if (!found) return undefined
    const run = this.#record(found, input, repo)
    this.#o.log('adopted session', run.name)
    await this.#o.storage.set(`key/${input.key}`, run.name)
    await this.save(run)
    return run
  }

  async #createSession(
    farstar: Farstar,
    repo: LocalRepo,
    identity: string,
    input: CreateInput,
  ) {
    const base = sessionNameFrom(input.name) ?? defaultSessionName(repo)
    let lastError: unknown
    for (let n = 1; n < 100; n++) {
      const name = sessionNameCandidate(base, n)
      try {
        return await farstar.sessions.create({
          name,
          tool: TOOL_OPENCODE,
          toolConfig: {
            port: String(OPENCODE_PORT),
            process: OPENCODE_PROCESS,
            version: OPENCODE_VERSION,
            client: 'opencode-plugin',
            task: input.title.slice(0, 200),
            plugin_key: input.key.slice(0, 200),
            ...(input.localSessionID
              ? { local_session: input.localSessionID }
              : {}),
          },
          source: {
            repo: identity,
            repoPath: repo.root,
            host: hostname(),
            baseBranch: branchLabel(repo),
            baseCommit: repo.head,
          },
          directory: repo.root,
          branch: branchLabel(repo),
          autoStopAfter: this.#o.autoStopMinutes * 60,
          sandbox: {
            ...(this.#o.image ? { image: this.#o.image } : {}),
            ...(this.#o.connections?.length
              ? { connections: [...this.#o.connections] }
              : {}),
            secrets: input.secret ? [input.secret] : [],
            allowedHosts: [
              ...OPENCODE_RELEASE_HOSTS,
              ...(input.access === 'free' ? FREE_HOSTS : []),
              ...(input.access === 'subscription' ? SUBSCRIPTION_HOSTS : []),
              ...this.#o.allowHosts,
            ],
            labels: { 'farstar.app': 'opencode', 'farstar.session': name },
          },
        })
      } catch (error) {
        lastError = error
        if (
          error instanceof Error &&
          'code' in error &&
          error.code === 'already_exists'
        )
          continue
        throw error
      }
    }
    throw (
      lastError ??
      new Problem('other', `No free session name based on ${base}.`)
    )
  }

  async #waitConnected(sandbox: Sandbox, signal?: AbortSignal): Promise<void> {
    const deadline = Date.now() + 120_000
    for (;;) {
      signal?.throwIfAborted()
      const st = await sandbox.status().catch(() => undefined)
      if (st?.connected) return
      if (Date.now() > deadline)
        throw new Problem(
          'sandbox',
          `Sandbox ${sandbox.id} did not connect to its relay within two minutes.`,
        )
      await new Promise((resolve) => setTimeout(resolve, 500))
    }
  }

  #remoteEnv(run: RunRecord, provider: string): { [name: string]: string } {
    // A free model runs in a sandbox only when the user picked one. For every other provider opencode's signed-out
    // free models stay off, so a key that did not arrive can never turn into a silent run on another model.
    const free = provider === FREE_PROVIDER.id
    const config = {
      ...this.#o.remoteConfig,
      ...(run.access === 'subscription'
        ? { providers: subscriptionProviders(this.#o.remoteConfig.providers) }
        : {}),
      policies: [
        ...(free
          ? []
          : [{ action: 'provider.use', resource: 'opencode', effect: 'deny' }]),
        ...(Array.isArray(this.#o.remoteConfig.policies)
          ? this.#o.remoteConfig.policies
          : []),
      ],
      autoupdate: false,
    }
    return {
      FARSTAR_SANDBOX: '1',
      ...(free ? {} : { OPENCODE_DISABLE_FREE_MODELS: '1' }),
      OPENCODE_DISABLE_AUTOUPDATE: '1',
      OPENCODE_CONFIG_CONTENT: JSON.stringify(config),
      FARSTAR_SESSION: run.name,
      FARSTAR_PROVIDER: provider,
    }
  }

  async #startLive(
    run: RunRecord,
    sandbox: Sandbox,
    facts: SandboxFacts,
    signal?: AbortSignal,
  ): Promise<Live> {
    const password = await serverPassword(sandbox, facts, signal)
    const provider = run.model.split('/')[0] ?? ''
    await startServer(
      sandbox,
      { bin: run.bin, dir: run.directory, env: this.#remoteEnv(run, provider) },
      password,
      signal,
    )
    const forward = await startForward({
      relayUrl: localRelayUrl(sandbox.relayUrl, this.#o.apiUrl),
      sandboxId: sandbox.id,
      port: OPENCODE_PORT,
      token: () => sandbox.relayToken(),
      log: this.#o.log,
    })
    let remote: OpenCodeClient
    try {
      await waitForServer(sandbox, forward.url, password, 90_000, signal)
      remote = (this.#o.client ?? remoteClient)(forward.url, password)
      if (run.access === 'subscription') await this.#signIn(run, remote)
    } catch (error) {
      await forward.close()
      throw error
    }
    const live: Live = {
      sandbox,
      facts,
      forward,
      password,
      remote,
      clockOffset: await remoteClockOffset(forward.url, password),
    }
    this.#live.set(run.name, live)
    return live
  }

  /**
   * Signs the sandbox's opencode in to OpenAI with the ChatGPT login's placeholder, after the token behind it was
   * brought up to date. Runs every time the server is (re)started or reconnected: when a run starts, and when a
   * stopped run resumes.
   */
  async #signIn(run: RunRecord, remote: OpenCodeClient): Promise<void> {
    const hooks = this.#o.subscription
    if (!hooks)
      throw new Problem(
        'other',
        `Farstar session ${run.name} uses the ChatGPT subscription, which this plugin cannot serve.`,
      )
    const login = await hooks.login()
    const done = await ensureRemoteLogin(remote, login)
    const ready = await waitRemoteLogin(remote, run.directory, login.host)
    this.#o.log('remote login', { run: run.name, done, ready })
    if (!ready)
      throw new Problem(
        'sandbox',
        `The sandbox's opencode did not take the ChatGPT login within 20 seconds. Try again; if it persists, end the session with /farstar end ${run.name}.`,
      )
  }

  /**
   * Makes sure the run's server answers through a local forward. A stopped sandbox is started only with `resume`
   * (the user asked for the session); otherwise this fails with a "stopped" problem, so that following a run or a
   * reconnecting app never keeps a sandbox from its idle stop.
   */
  connect(
    run: RunRecord,
    options: { resume: boolean; say?: Say; signal?: AbortSignal },
  ): Promise<Live> {
    const live = this.#live.get(run.name)
    if (live) return Promise.resolve(live)
    const pending = this.#connecting.get(run.name)
    if (pending) return pending
    const promise = this.#connect(run, options).finally(() =>
      this.#connecting.delete(run.name),
    )
    this.#connecting.set(run.name, promise)
    return promise
  }

  async #connect(
    run: RunRecord,
    options: { resume: boolean; say?: Say; signal?: AbortSignal },
  ): Promise<Live> {
    const say = options.say ?? (() => {})
    const farstar = await this.farstar()
    const session = await farstar.sessions.get(run.sessionId)
    if (session.state === 'ended') {
      await this.#markEnded(run)
      throw new Problem('not_found', `Farstar session ${run.name} has ended.`)
    }
    if (session.state === 'lost')
      throw new Problem(
        'sandbox',
        `The sandbox of Farstar session ${run.name} is gone. End it with /farstar end ${run.name}.`,
      )
    if (session.state === 'stopped' || session.sandboxState === 'stopped') {
      if (!options.resume) {
        if (run.status !== 'stopped') {
          run.status = 'stopped'
          await this.save(run)
        }
        throw new Problem(
          'stopped',
          `The sandbox of Farstar session ${run.name} is stopped. Open the session to start it again.`,
        )
      }
      say('starting the stopped sandbox')
    }
    await farstar.sessions.resume(run.sessionId)
    const sandbox = await farstar.sandboxes.get(run.sandboxId)
    await this.#waitConnected(sandbox, options.signal)
    const facts = await probe(sandbox, options.signal)
    if (!run.bin) {
      run.bin = await ensureOpencode(sandbox, facts, say, options.signal)
      await this.save(run, false)
    }
    const live = await this.#startLive(run, sandbox, facts, options.signal)
    if (run.status === 'stopped') {
      run.status = settledStatus(run)
      await this.save(run)
    }
    return live
  }

  /** The local URL of the run's server and a session token for it, for the Desktop server list. */
  async endpoint(
    run: RunRecord,
    options: { resume: boolean; say?: Say },
  ): Promise<{ url: string; token: string }> {
    const live = await this.connect(run, options)
    live.token ??= await pairToken(live.forward.url, live.password)
    return { url: live.forward.url, token: live.token }
  }

  /**
   * What a second terminal needs to open the run's session: the local URL, and a file (mode 0600) holding a session
   * token for it, so the token never shows on screen.
   */
  async attach(
    run: RunRecord,
    say?: Say,
  ): Promise<{ url: string; tokenFile: string; sessionID: string }> {
    const { url, token } = await this.endpoint(run, {
      resume: true,
      ...(say ? { say } : {}),
    })
    const dir = this.#o.tokenDir ?? defaultTokenDir()
    await mkdir(dir, { recursive: true, mode: 0o700 })
    const tokenFile = join(dir, `${run.name}.token`)
    await writeFile(tokenFile, `${token}\n`, { mode: 0o600 })
    await chmod(tokenFile, 0o600)
    return { url, tokenFile, sessionID: run.remoteSessionID }
  }

  // ---- the task and its outcome ----------------------------------------------------------------------------------

  /** Sends the run's task to the remote session, once however often this is called. */
  async send(
    run: RunRecord,
    signal?: AbortSignal,
  ): Promise<'sent' | 'already'> {
    if (!run.task)
      throw new Problem(
        'other',
        `Farstar session ${run.name} has no task to send.`,
      )
    const live = await this.connect(run, {
      resume: true,
      ...(signal ? { signal } : {}),
    })
    if (!run.promptID) {
      run.promptID = newMessageID(Date.now() + live.clockOffset)
      // Recorded before it is sent: a retry after a crash finds it and does not send a second one.
      await this.save(run, false)
    }
    const sent = await promptOnce(
      live.remote,
      run.remoteSessionID,
      run.promptID,
      run.task,
    )
    this.#o.log('task', { run: run.name, sent })
    run.status = 'running'
    run.pending = ''
    run.error = ''
    await this.save(run)
    return sent
  }

  /**
   * Follows the remote agent in the background until it finishes: once per run, however many callers wait. On the
   * way it records "needs input" (the user answers in the remote session) and, at the end, the answer and a summary
   * of the changes.
   */
  follow(run: RunRecord): Promise<Outcome> {
    const running = this.#following.get(run.name)
    if (running) return running
    const promise = this.#follow(run).finally(() =>
      this.#following.delete(run.name),
    )
    this.#following.set(run.name, promise)
    promise.catch((error: unknown) =>
      this.#o.log('follow ended', run.name, String(error)),
    )
    return promise
  }

  following(name: string): boolean {
    return this.#following.has(name)
  }

  async #follow(start: RunRecord): Promise<Outcome> {
    const name = start.name
    const skip = new Set<string>()
    for (let attempt = 0; ; attempt++) {
      if (this.#closed) throw new Problem('other', 'The plugin is unloading.')
      const run = (await this.get(name)) ?? start
      if (!run.promptID || !run.remoteSessionID)
        throw new Problem(
          'other',
          `Farstar session ${name} has no task to follow.`,
        )
      const live = await this.connect(run, {
        resume: false,
        signal: this.#stop.signal,
      })
      const release = this.#hold(live.sandbox)
      let outcome: Outcome
      try {
        outcome = await awaitOutcome(
          live.remote,
          run.remoteSessionID,
          run.promptID,
          {
            signal: this.#stop.signal,
            emit: (line) => {
              for (const fn of this.#progress.get(name) ?? []) fn(line)
            },
            log: this.#o.log,
            skip,
          },
        )
      } catch (error) {
        release()
        if (this.#closed) throw error
        // The forward or the sandbox went away (an idle stop, a network change): look at the session, then retry.
        await this.#drop(name)
        this.#o.log('follow failed', name, String(error))
        if (attempt >= 5) throw error
        await new Promise((resolve) =>
          setTimeout(resolve, Math.min(30_000, 1000 * 2 ** attempt)),
        )
        continue
      } finally {
        release()
      }
      const latest = (await this.get(name)) ?? run
      if (latest.status === 'ended') return outcome
      if (outcome.kind === 'input') {
        skip.add(outcome.pending.id)
        latest.status = 'needs_input'
        latest.pending = outcome.pending.text
        await this.save(latest)
        this.#notifyWaiters(name, outcome)
        continue
      }
      if (outcome.kind === 'failed' && latest.access === 'subscription') {
        const explained = await this.#o.subscription
          ?.explain(outcome.text)
          .catch(() => undefined)
        if (explained) {
          outcome = { kind: 'failed', text: explained }
          // Say it in the remote session too, where the user sees opencode's own error.
          await live.remote.session
            .synthetic({
              sessionID: latest.remoteSessionID,
              text: explained,
              description: 'Farstar',
              delivery: 'queue',
              resume: false,
            })
            .catch((error: unknown) =>
              this.#o.log('remote note failed', String(error)),
            )
        }
      }
      latest.status = outcome.kind === 'done' ? 'idle' : 'failed'
      latest.pending = ''
      latest.result = outcome.text
      latest.error = outcome.kind === 'failed' ? outcome.text : ''
      latest.changes = await changes(live.sandbox, latest.directory).catch(
        (error: unknown) => {
          this.#o.log('changes failed', String(error))
          return ''
        },
      )
      await this.save(latest)
      this.#notifyWaiters(name, outcome)
      return outcome
    }
  }

  #notifyWaiters(name: string, outcome: Outcome): void {
    for (const fn of this.#waiters.get(name) ?? []) fn(outcome)
  }

  /**
   * Waits up to `ms` for the remote agent to finish or to stop on a prompt for the user. Returns `running` when the
   * time is up (the agent keeps working) or when `signal` aborts (the caller stopped waiting).
   */
  async wait(
    run: RunRecord,
    ms: number,
    options: { signal?: AbortSignal; progress?: (line: string) => void } = {},
  ): Promise<Waited> {
    const current = (await this.get(run.name)) ?? run
    if (
      current.status === 'needs_input' &&
      current.pending &&
      !this.following(run.name)
    )
      return {
        kind: 'input',
        pending: { kind: 'permission', id: '', text: current.pending },
      }
    if (
      (current.status === 'idle' || current.status === 'failed') &&
      current.result &&
      !this.following(run.name)
    )
      return current.status === 'idle'
        ? { kind: 'done', text: current.result }
        : { kind: 'failed', text: current.result }
    const followed = this.follow(current)
    const waiters =
      this.#waiters.get(run.name) ?? new Set<(outcome: Outcome) => void>()
    this.#waiters.set(run.name, waiters)
    const listeners =
      this.#progress.get(run.name) ?? new Set<(line: string) => void>()
    this.#progress.set(run.name, listeners)
    const progress = options.progress
    if (progress) listeners.add(progress)
    let waiter: ((outcome: Outcome) => void) | undefined
    let timer: ReturnType<typeof setTimeout> | undefined
    let onAbort: (() => void) | undefined
    try {
      return await new Promise<Waited>((resolve, reject) => {
        waiter = (outcome) => resolve(outcome)
        waiters.add(waiter)
        followed.then(resolve, reject)
        timer = setTimeout(() => resolve({ kind: 'running' }), ms)
        onAbort = () => resolve({ kind: 'running' })
        if (options.signal?.aborted) onAbort()
        options.signal?.addEventListener('abort', onAbort, { once: true })
      })
    } finally {
      if (waiter) waiters.delete(waiter)
      if (progress) listeners.delete(progress)
      if (timer) clearTimeout(timer)
      if (onAbort) options.signal?.removeEventListener('abort', onAbort)
    }
  }

  /** The final answer and changes of a run: read fresh when its sandbox runs, else what was recorded. */
  async result(
    run: RunRecord,
  ): Promise<{ text: string; changes: string; fresh: boolean }> {
    const live = this.#live.get(run.name)
    if (live && run.remoteSessionID) {
      try {
        const text =
          (await lastAnswer(live.remote, run.remoteSessionID)) || run.result
        const summary = await changes(live.sandbox, run.directory)
        return { text, changes: summary, fresh: true }
      } catch (error) {
        this.#o.log('fresh result failed', String(error))
      }
    }
    return { text: run.result, changes: run.changes, fresh: false }
  }

  /** Keeps the sandbox awake while the remote agent is followed; the hold lapses on its own if this process dies. */
  #hold(sandbox: Sandbox): () => void {
    const name = holdName()
    const renew = () =>
      void sandbox.activity.hold(name, HOLD_TTL).catch(() => undefined)
    renew()
    const timer = setInterval(renew, HOLD_RENEW_MS)
    let released = false
    return () => {
      if (released) return
      released = true
      clearInterval(timer)
      void sandbox.activity.release(name).catch(() => undefined)
    }
  }

  // ---- keeping records in step with the server ------------------------------------------------------------------

  /**
   * Reads the tenant's sessions once and brings the records of `runs` up to date: stopped sandboxes, sessions ended
   * elsewhere (`farstar end`), sandboxes started again. Starts following runs whose agent was working and whose
   * sandbox runs (after a restart of opencode). Returns the runs that changed.
   */
  async refresh(
    runs: readonly RunRecord[],
    options: { follow?: (run: RunRecord) => boolean } = {},
  ): Promise<RunRecord[]> {
    const open = runs.filter((r) => r.status !== 'ended')
    if (open.length === 0) return []
    const farstar = await this.farstar()
    const sessions = await farstar.sessions.list({ tool: TOOL_OPENCODE })
    const changed: RunRecord[] = []
    for (const run of open) {
      const session = sessions.find((s) => s.id === run.sessionId)
      if (!session || session.state === 'ended') {
        await this.#markEnded(run)
        changed.push(run)
        continue
      }
      const stopped =
        session.state === 'stopped' || session.sandboxState === 'stopped'
      if (stopped && run.status !== 'stopped' && run.status !== 'starting') {
        await this.#drop(run.name)
        run.status = 'stopped'
        await this.save(run)
        changed.push(run)
      } else if (!stopped && run.status === 'stopped') {
        run.status = settledStatus(run)
        await this.save(run)
        changed.push(run)
      }
      if (
        !stopped &&
        session.state === 'running' &&
        (run.status === 'running' || run.status === 'needs_input') &&
        run.promptID &&
        !this.following(run.name) &&
        (options.follow?.(run) ?? false)
      )
        void this.follow(run).catch(() => undefined)
    }
    return changed
  }

  async #markEnded(run: RunRecord): Promise<void> {
    await this.#drop(run.name)
    run.status = 'ended'
    await this.save(run)
  }

  // ---- bring back, stop, end -------------------------------------------------------------------------------------

  async bringBack(run: RunRecord, say: Say = () => {}): Promise<Pulled> {
    const repo = await openRepo(run.repoRoot || this.#o.directory)
    const live = await this.connect(run, { resume: true, say })
    const pulled = await bringBack(
      live.sandbox,
      live.facts,
      repo,
      run.directory,
      `farstar/${run.name}`,
    )
    if (pulled.branch) {
      run.branch = pulled.branch
      await this.save(run)
    }
    return pulled
  }

  async stop(run: RunRecord): Promise<void> {
    await this.#drop(run.name)
    const farstar = await this.farstar()
    const sandbox = await farstar.sandboxes.get(run.sandboxId)
    await sandbox.stop()
    run.status = 'stopped'
    await this.save(run)
  }

  /** Brings the work back, then ends the session and deletes its sandbox. Nothing is ended when the pull fails. */
  async end(
    run: RunRecord,
    options: { discard?: boolean } = {},
  ): Promise<Pulled | undefined> {
    let pulled: Pulled | undefined
    if (!options.discard && run.remoteSessionID)
      pulled = await this.bringBack(run)
    await this.#drop(run.name)
    const farstar = await this.farstar()
    await farstar.sessions.end(run.sessionId)
    await this.#markEnded(run)
    return pulled
  }

  async #endQuietly(run: RunRecord): Promise<void> {
    try {
      await this.#drop(run.name)
      await (await this.farstar()).sessions.end(run.sessionId)
      run.status = 'ended'
      await this.save(run)
    } catch (error) {
      this.#o.log('could not end session', run.name, String(error))
    }
  }

  async #drop(name: string): Promise<void> {
    const live = this.#live.get(name)
    this.#live.delete(name)
    if (live) await live.forward.close()
  }

  /** The tenant's open opencode sessions, for `/farstar status`. */
  async sessions(): Promise<Session[]> {
    const farstar = await this.farstar()
    return farstar.sessions.list({ tool: TOOL_OPENCODE })
  }

  async close(): Promise<void> {
    this.#closed = true
    this.#stop.abort()
    for (const name of [...this.#live.keys()]) await this.#drop(name)
  }
}

/**
 * The sandbox's `providers` config for a ChatGPT subscription run: opencode's OpenAI requests over HTTP. opencode
 * 2.4.1 sends the Codex logins' requests over a WebSocket by default (`transport: "websocket"`, read in the 2.4.1
 * bundle) unless the config sets one; plain HTTPS requests are what the egress proxy rewrites and scrubs one by one.
 * A transport the user set in `remoteConfig` wins.
 */
export function subscriptionProviders(configured: unknown): {
  [id: string]: unknown
} {
  const providers = plainObject(configured)
  const openai = plainObject(providers.openai)
  const settings = plainObject(openai.settings)
  return {
    ...providers,
    openai: {
      ...openai,
      settings: { transport: 'http', ...settings },
    },
  }
}

function plainObject(value: unknown): { [key: string]: unknown } {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
    ? { ...value }
    : {}
}
