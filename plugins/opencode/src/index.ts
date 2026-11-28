import { Integration, Model, Plugin, Provider } from '@opencode/plugin'
// Server part of the Farstar plugin. Runs inside the local opencode server (Bun) and adds:
//   - the `cloud` subagent, whose model is a sandbox: a bridge provider turns each of its turns into a turn of an
//     opencode session on a Farstar sandbox (see bridge.ts and runs.ts);
//   - `/farstar <task>`, `/farstar status`, `/farstar stop|end|bring-back <name|all>`, `/farstar allow|deny <provider>`;
//   - the "Farstar" integration with "Sign in with boat";
//   - the `farstar` RPC the TUI and Desktop parts use.
// Setup makes no network call: an unreachable Farstar server never delays opencode's startup.
import { createHash, randomBytes } from 'node:crypto'
import { appendFileSync } from 'node:fs'

import { type SignInFlow, revokeKey, startBoatSignIn } from './auth.ts'
import { startBridge } from './bridge.ts'
import { readConfig } from './config.ts'
import { Problem, SIGN_IN_HINT, explain } from './errors.ts'
import {
  type ProviderEntry,
  type ResolvedCredential,
  consentQuestion,
  keyFromCredential,
  providerEntry,
  secretName,
  unsupportedProvider,
} from './providers.ts'
import type { Outcome } from './remote.ts'
import { Farstar, type RunView } from './rpc.ts'
import { type RunRecord, RunManager, type Storage } from './runs.ts'

const INTEGRATION = 'farstar'
const METHOD = 'boat'
const PROVIDER = 'farstar'
const AGENT = 'cloud'

function field(input: unknown, key: string): string {
  const value: unknown = typeof input === 'object' && input !== null ? Reflect.get(input, key) : undefined
  return typeof value === 'string' ? value : ''
}

function view(run: RunRecord): RunView {
  const out: RunView = {
    name: run.name,
    title: run.title,
    status: run.status,
    createdAt: run.createdAt,
  }
  if (run.origin) out.origin = run.origin
  if (run.model) out.model = run.model
  if (run.childSessionID) out.childSessionID = run.childSessionID
  if (run.parentSessionID) out.parentSessionID = run.parentSessionID
  if (run.remoteSessionID) out.remoteSessionID = run.remoteSessionID
  if (run.pending) out.pending = run.pending.text
  if (run.error) out.error = run.error
  if (run.branch) out.branch = run.branch
  return out
}

function shortTitle(task: string): string {
  const line = task.trim().split('\n')[0] ?? ''
  return line.length > 60 ? `${line.slice(0, 57)}...` : line || 'Farstar task'
}

function age(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.round(s / 60)}m`
  if (s < 48 * 3600) return `${Math.round(s / 3600)}h`
  return `${Math.round(s / 86400)}d`
}

const ALLOW_WORDS = ['allow', 'yes', 'y', 'ok', 'okay']
const DENY_WORDS = ['deny', 'no', 'n']
const RETRY_WORDS = ['retry', 'again', 'continue', 'go', 'try again']

export default Plugin.define({
  id: 'farstar',
  async setup(ctx) {
    const config = readConfig(ctx.options, {
      FARSTAR_API_URL: process.env.FARSTAR_API_URL,
      FARSTAR_API_KEY: process.env.FARSTAR_API_KEY,
    })
    const log = (...parts: unknown[]) => {
      if (!config.logFile) return
      try {
        appendFileSync(
          config.logFile,
          `${new Date().toISOString()} ${parts.map((p) => (typeof p === 'string' ? p : JSON.stringify(p))).join(' ')}\n`,
        )
      } catch {
        // Logging must never break the plugin.
      }
    }

    // Inside a sandbox the repository's own config may load this plugin again: it must never delegate from there.
    if (process.env.FARSTAR_SANDBOX === '1' || config.disabled) {
      log('inside a sandbox or disabled: not registering')
      return
    }
    log('setup', {
      apiUrl: config.apiUrl,
      directory: ctx.location.directory,
      keyFromConfig: Boolean(config.apiKey),
    })

    // ---- sign-in ------------------------------------------------------------------------------------------------

    const flows = new Map<string, SignInFlow>()
    await ctx.integration.transform((editor) => {
      editor.update(INTEGRATION, (integration) => {
        integration.name = 'Farstar'
      })
      editor.method.update({
        integrationID: INTEGRATION,
        method: { id: METHOD, type: 'oauth', label: 'Sign in with boat' },
        authorize: async () => {
          const flow = await startBoatSignIn({ apiUrl: config.apiUrl, log })
          flows.set(flow.redirectUri, flow)
          void flow.done
            .finally(() => flows.delete(flow.redirectUri))
            .catch(() => {})
          return {
            url: flow.url,
            instructions:
              'Sign in with your boat account in the browser. Farstar runs sandboxes on your own boat account.',
            mode: 'auto',
            callback: flow.done.then((signed) => ({
              type: 'oauth',
              methodID: Integration.MethodID.make(METHOD),
              access: signed.apiKey,
              // Farstar API keys do not expire and have no refresh token.
              refresh: '',
              expires: Date.now() + 100 * 365 * 24 * 3600_000,
              metadata: {
                tenant: signed.tenantId,
                name: signed.displayName,
                apiUrl: config.apiUrl,
              },
            })),
            submit: (redirect: string) => flow.submit(redirect),
          }
        },
        refresh: async (credential) => credential,
        revoke: async (credential) =>
          revokeKey(config.apiUrl, credential.access),
        label: (credential) => {
          const name = credential.metadata?.name
          return typeof name === 'string' && name
            ? `Farstar (${name})`
            : 'Farstar account'
        },
      })
    })

    const apiKey = async (): Promise<string | undefined> => {
      if (config.apiKey) return config.apiKey
      const connection = await ctx.integration.connection.active(INTEGRATION)
      if (!connection) return undefined
      const value = await ctx.integration.connection.resolve(connection)
      if (value?.type === 'oauth') return value.access || undefined
      if (value?.type === 'key') return value.key || undefined
      return undefined
    }

    // ---- storage and runs ---------------------------------------------------------------------------------------

    const storage: Storage = {
      get: (key) => ctx.storage.get(key),
      set: (key, value) => ctx.storage.set(key, value),
      remove: (key) => ctx.storage.remove(key),
      keys: async (prefix) => {
        const out: string[] = []
        let after: string | undefined
        for (let page = 0; page < 100; page++) {
          const result = await ctx.storage.scan({
            prefix,
            ...(after ? { after } : {}),
            limit: 200,
          })
          out.push(...result.entries.map((e) => e.key))
          if (!result.next) break
          after = result.next
        }
        return out
      },
    }

    let emit: (run: RunRecord) => void = () => {}
    let notice: (sessionID: string, text: string) => void = () => {}
    const runs = new RunManager({
      apiUrl: config.apiUrl,
      apiKey,
      storage,
      directory: ctx.location.directory,
      autoStopMinutes: config.autoStopMinutes,
      image: config.image,
      connections: config.connections,
      allowHosts: config.allowHosts,
      remoteConfig: config.remoteConfig,
      log,
      onUpdate: (run) => emit(run),
    })

    // ---- model credentials, with consent ------------------------------------------------------------------------

    const consentWaiters = new Map<string, (allow: boolean) => void>()
    let rpcEmitConsent: (entry: ProviderEntry) => Promise<void> = async () => {}

    const setConsent = async (providerID: string, allow: boolean) => {
      await ctx.storage.set(`consent/${providerID}`, allow ? 'allow' : 'deny')
      consentWaiters.get(providerID)?.(allow)
      consentWaiters.delete(providerID)
    }

    /** Waits a little for an answer in the TUI or Desktop dialog; false when none came. */
    const askConsent = async (
      entry: ProviderEntry,
      say: (line: string) => void,
      waitMs: number,
    ): Promise<boolean | undefined> => {
      say(
        `${consentQuestion(entry, config.apiUrl)} Answer in the dialog, or reply "allow" or "deny" here.`,
      )
      const answer = new Promise<boolean>((resolve) =>
        consentWaiters.set(entry.id, resolve),
      )
      await rpcEmitConsent(entry).catch(() => {})
      const timeout = new Promise<undefined>((resolve) =>
        setTimeout(() => resolve(undefined), waitMs),
      )
      return Promise.race([answer, timeout])
    }

    const chooseModel = async (
      childOrParent: string | undefined,
    ): Promise<{
      entry: ProviderEntry
      model: { providerID: string; id: string }
    }> => {
      let model = config.model
      if (!model && childOrParent) {
        try {
          const session = await ctx.session.get({ sessionID: childOrParent })
          const parent = session.parentID
            ? await ctx.session.get({ sessionID: session.parentID })
            : session
          if (parent.model && parent.model.providerID !== PROVIDER)
            model = { providerID: parent.model.providerID, id: parent.model.id }
        } catch (error) {
          log('model from session failed', String(error))
        }
      }
      if (!model) {
        const fallback = await ctx.model.default().catch(() => undefined)
        const info = fallback?.data
        if (info && info.providerID !== PROVIDER)
          model = { providerID: info.providerID, id: info.id }
      }
      if (!model)
        throw new Problem(
          'provider_unsupported',
          'opencode has no model selected to run in the sandbox. Pick a model (Anthropic, OpenAI or OpenRouter with an API key) or set the plugin option "model".',
        )
      const entry = providerEntry(model.providerID)
      if (!entry) throw unsupportedProvider(model.providerID)
      return { entry, model }
    }

    /** Makes sure the provider's key is a Farstar secret, after the user agreed once. */
    const ensureSecret = async (
      entry: ProviderEntry,
      say: (line: string) => void,
      reply: string | undefined,
      waitMs: number,
    ) => {
      let consent = await ctx.storage.get(`consent/${entry.id}`)
      if (consent === undefined && reply !== undefined) {
        const word = reply.trim().toLowerCase()
        if (ALLOW_WORDS.includes(word)) await setConsent(entry.id, true)
        else if (DENY_WORDS.includes(word)) await setConsent(entry.id, false)
        consent = await ctx.storage.get(`consent/${entry.id}`)
      }
      if (consent === undefined) {
        const answer = await askConsent(entry, say, waitMs)
        if (answer === undefined)
          throw new Problem(
            'consent_needed',
            `${consentQuestion(entry, config.apiUrl)}\n\nReply "allow" or "deny" here (or run /farstar allow ${entry.id}).`,
          )
        consent = answer ? 'allow' : 'deny'
      }
      if (consent !== 'allow')
        throw new Problem(
          'consent_denied',
          `You chose not to give Farstar your ${entry.name} API key, so the sandbox cannot reach the model. To change that: /farstar allow ${entry.id}.`,
        )

      const connection = await ctx.integration.connection.active(entry.id)
      const value = connection
        ? await ctx.integration.connection.resolve(connection)
        : undefined
      const credential: ResolvedCredential =
        value?.type === 'key'
          ? { type: 'key', key: value.key }
          : value?.type === 'oauth'
            ? { type: 'oauth' }
            : value?.type === 'external'
              ? { type: 'external' }
              : undefined
      const key = keyFromCredential(entry, credential)
      const fingerprint = createHash('sha256')
        .update(`${config.apiUrl}\n${key}`)
        .digest('hex')
      if ((await ctx.storage.get(`secret/${entry.id}`)) === fingerprint) return
      say(
        `storing your ${entry.name} key as Farstar secret ${secretName(entry)} (only sent to ${entry.host})`,
      )
      const farstar = await runs.farstar()
      await farstar.secrets.put(secretName(entry), {
        value: key,
        hosts: [entry.host],
        env: entry.env,
        description: `${entry.name} API key for opencode sandboxes, stored by the opencode plugin`,
        ...(entry.header
          ? {
              header: {
                ...(entry.header.name ? { name: entry.header.name } : {}),
                format: entry.header.format,
              },
            }
          : {}),
      })
      await ctx.storage.set(`secret/${entry.id}`, fingerprint)
    }

    // ---- the bridge: cloud child turns become sandbox turns -----------------------------------------------------

    /** Children `/farstar` created (opencode reports their result to the parent like any subagent's). */
    const commandChildren = new Set<string>()

    const footer = (run: RunRecord) =>
      `\n\n(Farstar session ${run.name}. /farstar bring-back ${run.name} fetches the work as branch farstar/${run.name}; /farstar end ${run.name} also deletes the sandbox.)`

    const render = (run: RunRecord, outcome: Outcome): string => {
      switch (outcome.kind) {
        case 'done':
          return `${outcome.text}${footer(run)}`
        case 'failed':
          return `The sandbox agent failed: ${outcome.text}${footer(run)}`
        case 'input':
          return outcome.pending.text
      }
    }

    const turnKey = async (
      sessionID: string,
      text: string,
      userCount: number,
    ): Promise<string> => {
      try {
        const messages = await ctx.session.context({ sessionID })
        for (let i = messages.length - 1; i >= 0; i--) {
          const message = messages[i]
          if (message?.type === 'user') return message.id
        }
      } catch (error) {
        log('turn key from context failed', String(error))
      }
      return `h:${userCount}:${createHash('sha256').update(text).digest('hex').slice(0, 24)}`
    }

    const handleTurn = async (turn: {
      sessionID: string
      text: string
      userCount: number
      signal: AbortSignal
      emit: (text: string) => void
    }): Promise<string> => {
      const say = (line: string) => turn.emit(`- ${line}\n`)
      try {
        let run = await runs.forChild(turn.sessionID)
        if (run && run.status === 'ended') run = undefined
        const key = await turnKey(turn.sessionID, turn.text, turn.userCount)
        if (run?.remoteSessionID) {
          if (run.pending) {
            const did = await runs.answer(run, turn.text)
            if (did) say(did)
            const outcome = await runs.resume(run, {
              emit: turn.emit,
              signal: turn.signal,
            })
            return render(run, outcome)
          }
          const outcome = await runs.turn(run, {
            key,
            text: turn.text,
            emit: turn.emit,
            signal: turn.signal,
          })
          return render(run, outcome)
        }

        // No sandbox yet: the first message is the task; a later "allow", "deny" or "retry" refers to it.
        const stored = await ctx.storage.get(`task/${turn.sessionID}`)
        const word = turn.text.trim().toLowerCase()
        const isAnswer =
          ALLOW_WORDS.includes(word) ||
          DENY_WORDS.includes(word) ||
          RETRY_WORDS.includes(word)
        const task = typeof stored === 'string' && isAnswer ? stored : turn.text
        await ctx.storage.set(`task/${turn.sessionID}`, task)

        await runs.farstar()
        const { entry, model } = await chooseModel(turn.sessionID)
        await ensureSecret(entry, say, isAnswer ? turn.text : undefined, 45_000)
        let parentSessionID = ''
        try {
          parentSessionID =
            (await ctx.session.get({ sessionID: turn.sessionID })).parentID ??
            ''
        } catch {
          // A child without a readable parent still runs.
        }
        run = await runs.create({
          key: turn.sessionID,
          title: shortTitle(task),
          childSessionID: turn.sessionID,
          parentSessionID,
          origin: commandChildren.has(turn.sessionID) ? 'command' : 'subagent',
          provider: entry,
          model,
          say,
          signal: turn.signal,
        })
        turn.emit(
          `\nSandbox session ${run.name} is ready. The sandbox agent is working on it.\n\n`,
        )
        const outcome = await runs.turn(run, {
          key,
          text: task,
          emit: turn.emit,
          signal: turn.signal,
        })
        return render(run, outcome)
      } catch (error) {
        if (turn.signal.aborted) throw error
        const problem = explain(error, config.apiUrl)
        log('turn failed', problem.code, problem.message)
        return `Farstar: ${problem.message}`
      }
    }

    const bridgeSecret = randomBytes(24).toString('hex')
    const bridge = await startBridge({
      handle: handleTurn,
      log,
      secret: bridgeSecret,
    })
    log('bridge', bridge.url)

    const providerID = Provider.ID.make(PROVIDER)
    await ctx.provider.transform((editor) => {
      editor.add({
        info: {
          ...Provider.Info.empty(providerID),
          name: 'Farstar',
          activation: 'enabled',
          package: '@opencode/ai/providers/openai-compatible',
          settings: { baseURL: bridge.url, apiKey: bridgeSecret },
        },
        models: [
          {
            ...Model.Info.default(providerID, Model.ID.make('sandbox')),
            name: 'Farstar cloud sandbox',
          },
        ],
      })
    })
    await ctx.agent.transform((editor) => {
      editor.update(AGENT, (agent) => {
        agent.description =
          'Runs a self-contained coding task on a copy of this repository in a Farstar cloud sandbox and reports back. ' +
          'Use it for long or parallel work that should not touch the local checkout. Give it complete instructions.'
        agent.mode = 'subagent'
        agent.model = { providerID, id: Model.ID.make('sandbox') }
      })
    })
    await ctx.session.hook(
      'http.request',
      (event) => {
        event.request.headers.set('x-farstar-session', event.sessionID)
        event.request.headers.set(
          'x-farstar-kind',
          event.agent === AGENT ? event.kind : `agent:${event.agent}`,
        )
      },
      { providerID: PROVIDER },
    )
    // Titles and compaction would be more "model calls", that is more sandbox turns: answer them here.
    await ctx.session.hook(
      'title',
      (event) => {
        event.result = '☁ Farstar sandbox task'
      },
      { providerID: PROVIDER },
    )
    await ctx.session.hook(
      'compaction',
      (event) => {
        event.result = {
          summary:
            'This conversation is mirrored from a Farstar sandbox, which keeps the full history of the remote session.',
        }
      },
      { providerID: PROVIDER },
    )

    // An interrupt of the local child stops the remote turn too. A dropped stream alone does not.
    const abortEvents = new AbortController()
    void (async () => {
      for (let attempt = 0; !abortEvents.signal.aborted; attempt++) {
        try {
          for await (const event of ctx.event.subscribe({
            types: ['session.execution.interrupted'],
          })) {
            if (abortEvents.signal.aborted) break
            const sessionID = event.data.sessionID
            const run = await runs.forChild(sessionID)
            if (run) {
              log('local interrupt', run.name)
              await runs.interrupt(run)
            }
          }
        } catch (error) {
          log('local events failed', String(error))
        }
        await new Promise((resolve) =>
          setTimeout(
            resolve,
            Math.min(30_000, 1000 * 2 ** Math.min(attempt, 5)),
          ),
        )
      }
    })()

    // ---- commands -----------------------------------------------------------------------------------------------

    const resolveTargets = async (arg: string): Promise<RunRecord[]> => {
      const all = await runs.list()
      if (arg === 'all') return all.filter((r) => r.status !== 'ended')
      const run = all.find((r) => r.name === arg) ?? (await runs.get(arg))
      if (run) return [run]
      // A session another client (the CLI) started: adopt it enough to stop or end it.
      throw new Problem(
        'not_found',
        `There is no Farstar session "${arg}" started from this opencode. /farstar status lists them.`,
      )
    }

    const status = async (): Promise<string> => {
      const local = await runs.list()
      let server: Awaited<ReturnType<typeof runs.sessions>> = []
      let serverError = ''
      try {
        server = await runs.sessions()
      } catch (error) {
        serverError = explain(error, config.apiUrl).message
      }
      const now = Date.now()
      const lines: string[] = []
      for (const s of server) {
        const mine = local.find((r) => r.sessionId === s.id)
        const created = s.createdAt?.getTime() ?? now
        const activity = s.activity?.busy
          ? `busy (${s.activity.reasons.join(', ')})`
          : s.activity?.lastActiveAt
            ? `idle ${age(now - s.activity.lastActiveAt.getTime())}`
            : ''
        const state =
          s.state === 'stopped' && s.stopReason
            ? `stopped (${s.stopReason})`
            : s.state
        const cost =
          s.state === 'running' && !s.canStop ? ', costs money while idle' : ''
        lines.push(
          `- ${s.name}: ${state}, ${age(now - created)} old${activity ? `, ${activity}` : ''}${cost}${mine ? ` — ${mine.title}${mine.status === 'needs_input' ? ' (needs your input)' : ''}` : ''}`,
        )
      }
      if (serverError) {
        for (const r of local.filter((x) => x.status !== 'ended'))
          lines.push(
            `- ${r.name}: ${r.status} (last known), ${age(now - r.createdAt)} old — ${r.title}`,
          )
        return `${serverError}\n${lines.join('\n')}`.trim()
      }
      if (lines.length === 0)
        return 'No Farstar sessions are running. /farstar <task> starts one.'
      return `Farstar sessions (auto-stop after ${config.autoStopMinutes || 'never'}${config.autoStopMinutes ? ' min idle' : ''}):\n${lines.join('\n')}\n\n/farstar stop NAME|all stops sandboxes, /farstar end NAME|all brings the work back and deletes them.`
    }

    const pulledText = (
      name: string,
      pulled: { branch: string; commits: number } | undefined,
    ) =>
      !pulled || !pulled.branch
        ? `${name}: no new work to bring back.`
        : `${name}: ${pulled.commits} commit(s) on branch ${pulled.branch}. Review: git log --stat HEAD..${pulled.branch}. Your working tree was not changed.`

    const act = async (
      verb: 'stop' | 'end' | 'bring-back',
      arg: string,
    ): Promise<string> => {
      const targets = await resolveTargets(arg)
      if (targets.length === 0)
        return 'Nothing to do: no Farstar sessions are open.'
      const out: string[] = []
      for (const run of targets) {
        try {
          if (verb === 'stop') {
            await runs.stop(run)
            out.push(
              `${run.name}: sandbox stopped. It starts again when you continue in its session.`,
            )
          } else if (verb === 'end') {
            const pulled = await runs.end(run)
            out.push(
              `${pulledText(run.name, pulled)} Session ended and sandbox deleted.`,
            )
          } else {
            out.push(pulledText(run.name, await runs.bringBack(run)))
          }
        } catch (error) {
          out.push(
            `${run.name}: ${explain(error, config.apiUrl).message}${verb === 'end' ? ' The session was kept.' : ''}`,
          )
        }
      }
      return out.join('\n')
    }

    const startCommandTask = async (
      parentSessionID: string,
      task: string,
    ): Promise<string> => {
      const child = await ctx.session.create({
        parentID: parentSessionID,
        agent: AGENT,
        title: `☁ ${shortTitle(task)}`,
      })
      commandChildren.add(child.id)
      await ctx.storage.set(`task/${child.id}`, task)
      await ctx.session.prompt({ sessionID: child.id, text: task })
      return child.id
    }

    const say = async (sessionID: string, text: string) => {
      notice(sessionID, text)
      await ctx.session
        .synthetic({
          sessionID,
          text,
          description: 'Farstar',
          // Queued for the agent's next turn without starting one; the TUI and Desktop show it at once (notice).
          delivery: 'queue',
          resume: false,
        })
        .catch((error: unknown) => log('synthetic failed', String(error)))
    }

    await ctx.command.transform((editor) => {
      editor.add({
        name: 'farstar',
        description:
          'Run a task in a Farstar cloud sandbox (also: status, stop, end, bring-back, allow, deny)',
        execute: async ({ sessionID, prompt }) => {
          const text = prompt.text.trim()
          const [first = '', ...rest] = text.split(/\s+/)
          const arg = rest.join(' ')
          try {
            if (text === '' || text === 'help') {
              await say(
                sessionID,
                'Farstar runs a task on a copy of this repository in a cloud sandbox.\n' +
                  '/farstar <task> · /farstar status · /farstar bring-back NAME · /farstar stop NAME|all · /farstar end NAME|all · /farstar allow|deny PROVIDER\n' +
                  `Not signed in? ${SIGN_IN_HINT}`,
              )
              return
            }
            if (text === 'status') return say(sessionID, await status())
            if (
              (first === 'stop' ||
                first === 'end' ||
                first === 'bring-back' ||
                first === 'pull') &&
              rest.length === 1
            )
              return say(
                sessionID,
                await act(first === 'pull' ? 'bring-back' : first, arg),
              )
            if (
              (first === 'allow' || first === 'deny') &&
              rest.length === 1 &&
              providerEntry(arg)
            ) {
              await setConsent(arg, first === 'allow')
              const entry = providerEntry(arg)
              return say(
                sessionID,
                first === 'allow'
                  ? `Farstar may store your ${entry?.name ?? arg} API key as a secret for sandboxes.`
                  : `Farstar will not use your ${entry?.name ?? arg} API key.`,
              )
            }
            await runs.farstar()
            const child = await startCommandTask(sessionID, text)
            log('command task', { child })
            await say(
              sessionID,
              `Started a Farstar cloud task in a subagent session: ${shortTitle(text)}. You will get its result here; /farstar status shows the sandbox.`,
            )
          } catch (error) {
            await say(
              sessionID,
              `Farstar: ${explain(error, config.apiUrl).message}`,
            )
          }
        },
      })
    })

    // ---- RPC for the TUI and Desktop parts ----------------------------------------------------------------------

    const run = async (name: string) => {
      const found = await runs.get(name)
      if (!found)
        throw new Problem('not_found', `There is no Farstar session "${name}".`)
      return found
    }
    const rpc = await ctx.rpc.register(Farstar, {
      runs: async () => ({ runs: (await runs.list()).map(view) }),
      endpoint: async (input) => {
        const found = await run(field(input, 'name'))
        const ep = await runs.endpoint(found, () => {})
        return {
          name: found.name,
          url: ep.url,
          password: ep.password,
          ...(found.remoteSessionID
            ? { remoteSessionID: found.remoteSessionID }
            : {}),
        }
      },
      provision: async () => {
        const { entry, model } = await chooseModel(undefined)
        await ensureSecret(entry, () => {}, undefined, 60_000)
        const created = await runs.create({
          key: `desktop-${randomBytes(4).toString('hex')}`,
          title: 'Farstar sandbox',
          origin: 'desktop',
          provider: entry,
          model,
          say: () => {},
        })
        const ep = await runs.endpoint(created, () => {})
        return {
          name: created.name,
          url: ep.url,
          password: ep.password,
          remoteSessionID: created.remoteSessionID,
        }
      },
      bringBack: async (input) => ({
        message: await act('bring-back', field(input, 'name')),
      }),
      stop: async (input) => ({ message: await act('stop', field(input, 'name')) }),
      end: async (input) => ({ message: await act('end', field(input, 'name')) }),
      consent: async (input) => {
        const allow = typeof input === 'object' && input !== null && Reflect.get(input, 'allow') === true
        await setConsent(field(input, 'provider'), allow)
        return { message: allow ? 'allowed' : 'denied' }
      },
      start: async (input) => {
        const task = field(input, 'task')
        const parentSessionID = field(input, 'parentSessionID')
        if (!parentSessionID)
          throw new Problem('other', 'Open a session first.')
        await startCommandTask(parentSessionID, task)
        return { message: 'started' }
      },
    })
    emit = (r) =>
      void rpc.events
        .emit('updated', view(r))
        .catch((error: unknown) => log('emit failed', String(error)))
    notice = (sessionID, text) =>
      void rpc.events.emit('notice', { sessionID, text }).catch((error: unknown) => log('emit failed', String(error)))
    rpcEmitConsent = (entry) =>
      rpc.events.emit('consent', {
        provider: entry.id,
        name: entry.name,
        question: consentQuestion(entry, config.apiUrl),
      })

    log('setup done')
    return async () => {
      abortEvents.abort()
      for (const flow of flows.values()) flow.cancel()
      await bridge.stop()
      await runs.close()
    }
  },
})
