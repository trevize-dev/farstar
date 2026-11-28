import type { OpenCodeClient } from '@opencode/client'
import { Farstar, type Sandbox, type Session } from 'farstar'
// Runs: one Farstar session (one sandbox) per local `cloud` child session or `/farstar` task. A run is created once
// per child, recorded in opencode's plugin storage at every step, and found again after a retry or a restart, so a
// retried "model call" never starts a second sandbox or sends a prompt twice.
//
// The rule for ending: a run whose turn finished keeps its session, and the sandbox stops by itself after the idle
// time (`autoStopMinutes`, default 30). `/farstar bring-back` fetches the work and keeps the session; `/farstar end`
// fetches the work, ends the session and deletes the sandbox; `/farstar stop` only stops the sandbox.
import { hostname } from 'node:os'

import { Problem, explain, notSignedIn } from './errors.ts'
import { type Forward, startForward } from './forward.ts'
import {
  type LocalRepo,
  branchLabel,
  defaultSessionName,
  openRepo,
  repoIdentity,
  sessionNameCandidate,
} from './git.ts'
import { type ProviderEntry, secretName } from './providers.ts'
import {
  type Outcome,
  type Pending,
  answerPending,
  awaitOutcome,
  newMessageID,
  promptOnce,
  remoteClient,
  remoteClockOffset,
} from './remote.ts'
import {
  type Pulled,
  type SandboxFacts,
  type Say,
  bringBack,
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
export type RunOrigin = 'subagent' | 'command' | 'desktop'

/** What the plugin keeps about a run in its storage. Plain JSON. */
export type RunRecord = {
  /** The Farstar session's name: what the user types in `/farstar stop NAME`. */
  name: string
  sessionId: string
  sandboxId: string
  title: string
  status: RunStatus
  origin: RunOrigin
  /** Checkout directory in the sandbox: the local repository's path. */
  directory: string
  repoRoot: string
  head: string
  /** `provider/model` the sandbox's opencode uses. */
  model: string
  bin: string
  childSessionID: string
  parentSessionID: string
  remoteSessionID: string
  /** Local turn key -> remote prompt message ID. */
  turns: { [key: string]: string }
  /** The last remote prompt, whose outcome a retry waits for. */
  lastPrompt: string
  pending: Pending | null
  error: string
  branch: string
  createdAt: number
  updatedAt: number
}

export interface Model {
  readonly providerID: string
  readonly id: string
}

export interface Storage {
  get(key: string): Promise<unknown>
  set(key: string, value: RunRecord | string): Promise<void>
  remove(key: string): Promise<void>
  keys(prefix: string): Promise<string[]>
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
}

interface Live {
  sandbox: Sandbox
  facts: SandboxFacts
  forward: Forward
  password: string
  remote: OpenCodeClient
  clockOffset: number
}

export function isRunRecord(value: unknown): value is RunRecord {
  if (typeof value !== 'object' || value === null) return false
  return (
    typeof Reflect.get(value, 'name') === 'string' &&
    typeof Reflect.get(value, 'sessionId') === 'string' &&
    typeof Reflect.get(value, 'status') === 'string' &&
    typeof Reflect.get(value, 'turns') === 'object'
  )
}

/**
 * A local Farstar (`farstar local`) on macOS gives sandboxes `host.docker.internal` as the relay, a name only
 * containers resolve. Like the CLI, dial it on loopback when the API itself is on loopback.
 */
export function localRelayUrl(url: string, apiUrl: string): string {
  try {
    const api = new URL(apiUrl)
    const target = new URL(url)
    if (target.hostname === 'host.docker.internal' && (api.hostname === '127.0.0.1' || api.hostname === 'localhost')) {
      target.hostname = '127.0.0.1'
      return target.toString().replace(/\/$/, '')
    }
  } catch {
    // Not a URL: leave it.
  }
  return url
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

export class RunManager {
  readonly #o: RunManagerOptions
  readonly #live = new Map<string, Live>()
  readonly #connecting = new Map<string, Promise<Live>>()
  readonly #creating = new Map<string, Promise<RunRecord>>()
  #client: { key: string; farstar: Farstar } | undefined
  #closed = false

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
            const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
            const local = localRelayUrl(url, this.#o.apiUrl)
            if (local === url) return fetch(input, init)
            return fetch(input instanceof Request ? new Request(local, input) : local, init)
          },
        }),
      }
    return this.#client.farstar
  }

  // ---- records ---------------------------------------------------------------------------------------------------

  async get(name: string): Promise<RunRecord | undefined> {
    const value = await this.#o.storage.get(`runs/${name}`)
    return isRunRecord(value) ? value : undefined
  }

  async forChild(childSessionID: string): Promise<RunRecord | undefined> {
    const name = await this.#o.storage.get(`child/${childSessionID}`)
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
    if (run.childSessionID)
      await this.#o.storage.set(`child/${run.childSessionID}`, run.name)
    if (notify) this.#o.onUpdate({ ...run })
  }

  // ---- creating --------------------------------------------------------------------------------------------------

  /**
   * Creates the run for a child session (or a command), at most once per `key`: concurrent and repeated calls with
   * the same key get the same run.
   */
  create(input: {
    key: string
    title: string
    childSessionID?: string
    parentSessionID?: string
    origin: RunOrigin
    provider: ProviderEntry
    model: Model
    say: Say
    signal?: AbortSignal
  }): Promise<RunRecord> {
    const running = this.#creating.get(input.key)
    if (running) return running
    const promise = this.#create(input).finally(() =>
      this.#creating.delete(input.key),
    )
    this.#creating.set(input.key, promise)
    return promise
  }

  async #create(input: {
    key: string
    title: string
    childSessionID?: string
    parentSessionID?: string
    origin: RunOrigin
    provider: ProviderEntry
    model: Model
    say: Say
    signal?: AbortSignal
  }): Promise<RunRecord> {
    const farstar = await this.farstar()
    const repo = await openRepo(this.#o.directory)
    let run = input.childSessionID ? await this.forChild(input.childSessionID) : undefined
    if (run?.status === 'ended') run = undefined
    if (run?.remoteSessionID) {
      await this.connect(run, input.say, input.signal)
      return run
    }
    // A plugin that restarted between creating the session and recording it finds the session by its tag.
    if (!run && input.childSessionID) run = await this.#adopt(farstar, input.childSessionID, input)
    if (!run) {
      input.say('creating a sandbox')
      const created = await this.#createSession(farstar, repo, await repoIdentity(repo), input.provider, input.title, input.childSessionID ?? '')
      run = this.#record(created.session, input, repo)
      await this.save(run)
    }
    try {
      const sandbox = await farstar.sandboxes.get(run.sandboxId)
      if (sandbox.state === 'stopped') await farstar.sessions.resume(run.sessionId)
      await this.#waitConnected(sandbox, input.signal)
      const facts = await probe(sandbox, input.signal)
      const sent = await sendRepo(sandbox, facts, repo, run.directory, input.say, input.signal)
      input.say(sent.summary)
      run.bin = await ensureOpencode(sandbox, facts, input.say, input.signal)
      await this.save(run, false)
      input.say('starting opencode in the sandbox')
      const live = this.#live.get(run.name) ?? (await this.#startLive(run, sandbox, facts, input.signal))
      const remoteSession = await live.remote.session.create({
        title: `☁ ${input.title}`,
        location: { directory: run.directory },
        model: { providerID: input.model.providerID, id: input.model.id },
        metadata: { farstarSession: run.name, ...(run.childSessionID ? { localSession: run.childSessionID } : {}) },
      })
      run.remoteSessionID = remoteSession.id
      run.status = 'running'
      await farstar.sessions.update(run.sessionId, { toolConfig: { remote_session: remoteSession.id } }).catch(() => undefined)
      await this.save(run)
      return run
    } catch (error) {
      run.status = 'failed'
      run.error = explain(error, this.#o.apiUrl).message
      await this.save(run)
      // A session that never got its server running holds no work: do not leave it behind (as the CLI does).
      // Not after a dropped call or a plugin reload: the retry adopts the session.
      if (!run.remoteSessionID && !input.signal?.aborted && !this.#closed) await this.#endQuietly(run)
      throw error
    }
  }

  #record(session: Session, input: { title: string; childSessionID?: string; parentSessionID?: string; origin: RunOrigin; model: Model }, repo: LocalRepo): RunRecord {
    return {
      name: session.name,
      sessionId: session.id,
      sandboxId: session.sandboxId,
      title: input.title,
      status: 'starting',
      origin: input.origin,
      directory: session.directory || repo.root,
      repoRoot: repo.root,
      head: repo.head,
      model: `${input.model.providerID}/${input.model.id}`,
      bin: '',
      childSessionID: input.childSessionID ?? '',
      parentSessionID: input.parentSessionID ?? '',
      remoteSessionID: session.toolConfig.remote_session ?? '',
      turns: {},
      lastPrompt: '',
      pending: null,
      error: '',
      branch: '',
      createdAt: session.createdAt?.getTime() ?? Date.now(),
      updatedAt: Date.now(),
    }
  }

  async #adopt(
    farstar: Farstar,
    childSessionID: string,
    input: { title: string; childSessionID?: string; parentSessionID?: string; origin: RunOrigin; model: Model },
  ): Promise<RunRecord | undefined> {
    const sessions = await farstar.sessions.list({ tool: TOOL_OPENCODE })
    const found = sessions.find((s) => s.toolConfig.local_session === childSessionID && s.state !== 'ended' && s.state !== 'lost')
    if (!found) return undefined
    const run = this.#record(found, input, await openRepo(this.#o.directory))
    this.#o.log('adopted session', run.name)
    await this.save(run)
    return run
  }

  async #createSession(
    farstar: Farstar,
    repo: LocalRepo,
    identity: string,
    provider: ProviderEntry,
    title: string,
    localSession: string,
  ) {
    const base = defaultSessionName(repo)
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
            task: title.slice(0, 200),
            ...(localSession ? { local_session: localSession } : {}),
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
            secrets: [secretName(provider)],
            allowedHosts: [...this.#o.allowHosts],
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
    const config = {
      ...this.#o.remoteConfig,
      // The signed-out free model must never run in a sandbox, and only the chosen provider may.
      policies: [
        { action: 'provider.use', resource: 'opencode', effect: 'deny' },
        ...(Array.isArray(this.#o.remoteConfig.policies)
          ? this.#o.remoteConfig.policies
          : []),
      ],
      autoupdate: false,
    }
    return {
      FARSTAR_SANDBOX: '1',
      OPENCODE_DISABLE_FREE_MODELS: '1',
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
    try {
      await waitForServer(sandbox, forward.url, password, 90_000, signal)
    } catch (error) {
      await forward.close()
      throw error
    }
    const live: Live = {
      sandbox,
      facts,
      forward,
      password,
      remote: (this.#o.client ?? remoteClient)(forward.url, password),
      clockOffset: await remoteClockOffset(forward.url, password),
    }
    this.#live.set(run.name, live)
    return live
  }

  /** Makes sure the run's sandbox runs, its server answers and a local forward reaches it. */
  connect(run: RunRecord, say: Say, signal?: AbortSignal): Promise<Live> {
    const live = this.#live.get(run.name)
    if (live) return Promise.resolve(live)
    const pending = this.#connecting.get(run.name)
    if (pending) return pending
    const promise = this.#connect(run, say, signal).finally(() =>
      this.#connecting.delete(run.name),
    )
    this.#connecting.set(run.name, promise)
    return promise
  }

  async #connect(
    run: RunRecord,
    say: Say,
    signal?: AbortSignal,
  ): Promise<Live> {
    const farstar = await this.farstar()
    const session = await farstar.sessions.get(run.sessionId)
    if (session.state === 'ended') {
      run.status = 'ended'
      await this.save(run)
      throw new Problem('not_found', `Session ${run.name} has ended.`)
    }
    if (session.state === 'lost')
      throw new Problem(
        'sandbox',
        `The sandbox of session ${run.name} is gone. End it with /farstar end ${run.name}.`,
      )
    if (session.state === 'stopped') say('starting the stopped sandbox')
    await farstar.sessions.resume(run.sessionId)
    const sandbox = await farstar.sandboxes.get(run.sandboxId)
    await this.#waitConnected(sandbox, signal)
    const facts = await probe(sandbox, signal)
    if (!run.bin) {
      // /tmp and ~/.cache are emptied on some providers after a stop, never the install directory; look again.
      run.bin = await ensureOpencode(sandbox, facts, say, signal)
      await this.save(run, false)
    }
    if (run.status === 'stopped') {
      run.status = 'idle'
      await this.save(run)
    }
    return this.#startLive(run, sandbox, facts, signal)
  }

  /** The local URL and password of the run's server, for the Desktop server list. */
  async endpoint(
    run: RunRecord,
    say: Say,
  ): Promise<{ url: string; password: string }> {
    const live = await this.connect(run, say)
    return { url: live.forward.url, password: live.password }
  }

  // ---- turns -----------------------------------------------------------------------------------------------------

  /**
   * One turn of the child session: sends `text` as the remote prompt for `key` (once, however often this is called
   * for the same key) and waits for its outcome.
   */
  async turn(
    run: RunRecord,
    input: {
      key: string
      text: string
      emit: (text: string) => void
      signal?: AbortSignal
    },
  ): Promise<Outcome> {
    const live = await this.connect(
      run,
      (line) => input.emit(`- ${line}\n`),
      input.signal,
    )
    let promptID = run.turns[input.key]
    if (!promptID) {
      promptID = newMessageID(Date.now() + live.clockOffset)
      run.turns[input.key] = promptID
      run.lastPrompt = promptID
      // Recorded before it is sent: a retry after a crash finds it and does not send a second one.
      await this.save(run, false)
    }
    const sent = await promptOnce(
      live.remote,
      run.remoteSessionID,
      promptID,
      input.text,
    )
    this.#o.log('turn', { run: run.name, key: input.key, sent })
    run.status = 'running'
    run.pending = null
    await this.save(run)
    return this.#follow(run, live, promptID, input)
  }

  /** Waits again for the outcome of the last prompt, after the user answered a pending question. */
  async resume(
    run: RunRecord,
    input: { emit: (text: string) => void; signal?: AbortSignal },
  ): Promise<Outcome> {
    const live = await this.connect(
      run,
      (line) => input.emit(`- ${line}\n`),
      input.signal,
    )
    run.status = 'running'
    run.pending = null
    await this.save(run)
    return this.#follow(run, live, run.lastPrompt, input)
  }

  async #follow(
    run: RunRecord,
    live: Live,
    promptID: string,
    input: { emit: (text: string) => void; signal?: AbortSignal },
  ): Promise<Outcome> {
    const stopHold = this.#hold(live.sandbox)
    try {
      const outcome = await awaitOutcome(
        live.remote,
        run.remoteSessionID,
        promptID,
        { signal: input.signal, emit: input.emit, log: this.#o.log },
      )
      if (outcome.kind === 'input') {
        run.status = 'needs_input'
        run.pending = outcome.pending
      } else {
        run.status = outcome.kind === 'done' ? 'idle' : 'failed'
        run.error = outcome.kind === 'failed' ? outcome.text : ''
      }
      await this.save(run)
      return outcome
    } catch (error) {
      if (input.signal?.aborted) throw error
      run.status = 'failed'
      run.error = explain(error, this.#o.apiUrl).message
      await this.save(run)
      throw error
    } finally {
      stopHold()
    }
  }

  /** Answers the run's pending question with what the user typed; returns what was done. */
  async answer(run: RunRecord, reply: string): Promise<string | undefined> {
    if (!run.pending) return undefined
    const live = await this.connect(run, () => {})
    const done = await answerPending(
      live.remote,
      run.remoteSessionID,
      run.pending,
      reply,
    )
    run.pending = null
    run.status = 'running'
    await this.save(run)
    return done
  }

  /** Interrupts the remote turn (the user stopped the local child). */
  async interrupt(run: RunRecord): Promise<void> {
    const live = this.#live.get(run.name)
    if (!live || !run.remoteSessionID) return
    await live.remote.session
      .interrupt({ sessionID: run.remoteSessionID })
      .catch((error: unknown) => this.#o.log('interrupt failed', String(error)))
  }

  /** Keeps the sandbox awake while a turn is followed from here; the hold lapses on its own if this process dies. */
  #hold(sandbox: Sandbox): () => void {
    const name = holdName()
    const renew = () =>
      void sandbox.activity.hold(name, HOLD_TTL).catch(() => undefined)
    renew()
    const timer = setInterval(renew, HOLD_RENEW_MS)
    return () => {
      clearInterval(timer)
      void sandbox.activity.release(name).catch(() => undefined)
    }
  }

  // ---- bring back, stop, end -------------------------------------------------------------------------------------

  async bringBack(run: RunRecord, say: Say = () => {}): Promise<Pulled> {
    const repo = await openRepo(run.repoRoot || this.#o.directory)
    const live = await this.connect(run, say)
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
    run.status = 'ended'
    await this.save(run)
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
    for (const name of [...this.#live.keys()]) await this.#drop(name)
  }
}
