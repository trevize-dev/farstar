import { Integration, Plugin } from '@opencode/plugin'
// Server part of the Farstar plugin. Runs inside the local opencode server (Bun) and adds:
//   - the tools `farstar_delegate`, `farstar_status` and `farstar_result`: the local agent hands a task to an opencode
//     session on a Farstar sandbox and checks back on it;
//   - `/farstar <task>`, `/farstar status|open|stop|end|bring-back NAME`, `/farstar allow|deny PROVIDER`;
//   - the "Farstar" integration with "Sign in with boat";
//   - the `farstar` RPC the TUI and Desktop parts use (Desktop lists each run as a server and opens its session).
// The remote session is a real opencode session on the sandbox's own server: the user talks to it there, with its
// own models, history and permission prompts. Nothing here pretends to be a model.
// Setup makes no network call: an unreachable Farstar server never delays opencode's startup.
import { createHash, randomBytes } from 'node:crypto'
import { appendFileSync } from 'node:fs'

import { type SignInFlow, revokeKey, startBoatSignIn } from './auth.ts'
import { readConfig } from './config.ts'
import { Problem, SIGN_IN_HINT, explain } from './errors.ts'
import { openRepo } from './git.ts'
import {
  type ModelAccess,
  type ProviderEntry,
  type ResolvedCredential,
  SUBSCRIPTION,
  type SubscriptionLogin,
  accessFromCredential,
  CAN_RUN,
  consentQuestion,
  FREE_PROVIDER,
  isFreeModel,
  loginDead,
  loginExpired,
  looksLikeAuthFailure,
  paidOpencodeModel,
  PROVIDERS,
  providerEntry,
  secretName,
  subscriptionFailure,
  subscriptionQuestion,
  toJson,
  unsupportedProvider,
} from './providers.ts'
import {
  type CatalogModel,
  type ModelChoice,
  type ModelSource,
  badModelRef,
  catalogProblem,
  modelRef,
  parseModelRef,
  parseTaskCommand,
  pickModel,
} from './models.ts'
import { Farstar, type RunView } from './rpc.ts'
import type { RemoteLogin } from './remote.ts'
import {
  type RunOrigin,
  type RunRecord,
  RunManager,
  type Storage,
  type SubscriptionHooks,
  type Waited,
} from './runs.ts'
import {
  attachText,
  howToOpen,
  pulledText,
  resultText,
  runLine,
  shortTitle,
  waitedText,
} from './text.ts'

const INTEGRATION = 'farstar'
const METHOD = 'boat'
/** The permission action of the one-time consent to store a provider's API key as a Farstar secret. */
export const CONSENT_ACTION = 'farstar_share_api_key'
/** The permission action of the one-time consent to share the ChatGPT login's access token, asked apart from keys. */
export const SUBSCRIPTION_ACTION = 'farstar_share_subscription'
const DEFAULT_WAIT_MINUTES = 10
const MAX_WAIT_MINUTES = 30
const REFRESH_MS = 60_000

function get(input: unknown, key: string): unknown {
  return typeof input === 'object' && input !== null
    ? Reflect.get(input, key)
    : undefined
}

function field(input: unknown, key: string): string {
  const value = get(input, key)
  return typeof value === 'string' ? value : ''
}

/** Input of `farstar_delegate`, narrowed from the model's JSON. */
export function delegateInput(
  input: unknown,
):
  | { task: string; name?: string; model?: ModelChoice; waitMs: number }
  | { problem: string }
  | undefined {
  const task = field(input, 'task').trim()
  if (!task) return undefined
  const name = field(input, 'name').trim()
  const modelText = field(input, 'model').trim()
  const model = modelText ? parseModelRef(modelText) : undefined
  if (modelText && !model) return { problem: badModelRef(modelText).message }
  const wait = get(input, 'wait_minutes')
  const minutes =
    typeof wait === 'number' && Number.isFinite(wait)
      ? Math.max(0, Math.min(MAX_WAIT_MINUTES, wait))
      : DEFAULT_WAIT_MINUTES
  return {
    task,
    ...(name ? { name } : {}),
    ...(model ? { model } : {}),
    waitMs: Math.round(minutes * 60_000),
  }
}

/** What one consent question is about: a provider's API key, or the ChatGPT subscription. */
export interface ConsentTarget {
  /** Storage key and `/farstar allow|deny` argument. */
  readonly id: string
  /** The permission action opencode asks about. */
  readonly action: string
  /** Short title for Desktop's dialog. */
  readonly title: string
  readonly question: string
  /** What the user reads after saying no. */
  readonly denied: string
  /** The progress line while the question is open. */
  readonly asking: string
}

/** The consent question for running `entry`'s model with `access`; undefined when nothing is shared. */
export function consentTarget(
  entry: ProviderEntry,
  access: ModelAccess,
  apiUrl: string,
): ConsentTarget | undefined {
  if (access.kind === 'free') return undefined
  if (access.kind === 'subscription')
    return {
      id: SUBSCRIPTION.id,
      action: SUBSCRIPTION_ACTION,
      title: 'Use your ChatGPT subscription in Farstar sandboxes?',
      question: subscriptionQuestion(access.login.method.host, apiUrl),
      denied: `You chose not to share your ChatGPT login with Farstar, so a sandbox cannot use your ChatGPT subscription. To change that: /farstar allow ${SUBSCRIPTION.id}. Or connect an OpenAI API key instead.`,
      asking: 'asking whether Farstar may use your ChatGPT login',
    }
  return {
    id: entry.id,
    action: CONSENT_ACTION,
    title: `Share your ${entry.name} API key with Farstar?`,
    question: consentQuestion(entry, apiUrl),
    denied: `You chose not to give Farstar your ${entry.name} API key, so a sandbox cannot reach the model. To change that: /farstar allow ${entry.id}.`,
    asking: `asking whether Farstar may keep your ${entry.name} API key`,
  }
}

/** The consent keys `/farstar allow|deny` and the `consent` RPC accept. */
export function consentKnown(id: string): boolean {
  return id === SUBSCRIPTION.id || providerEntry(id) !== undefined
}

/** Narrows what opencode's `integration.connection.resolve` returns. Drops an OAuth login's refresh token. */
export function narrowCredential(value: unknown): ResolvedCredential {
  if (typeof value !== 'object' || value === null) return undefined
  const type = Reflect.get(value, 'type')
  if (type === 'key') {
    const key = Reflect.get(value, 'key')
    return { type: 'key', key: typeof key === 'string' ? key : '' }
  }
  if (type === 'external') return { type: 'external' }
  if (type !== 'oauth') return undefined
  const methodID = Reflect.get(value, 'methodID')
  const access = Reflect.get(value, 'access')
  const expires = Reflect.get(value, 'expires')
  const metadata = toJson(Reflect.get(value, 'metadata'))
  return {
    type: 'oauth',
    methodID: typeof methodID === 'string' ? methodID : '',
    access: typeof access === 'string' ? access : '',
    expires:
      typeof expires === 'number' && Number.isFinite(expires) ? expires : 0,
    ...(metadata && typeof metadata === 'object' && !Array.isArray(metadata)
      ? { metadata }
      : {}),
  }
}

function view(run: RunRecord): RunView {
  const out: RunView = {
    name: run.name,
    title: run.title,
    status: run.status,
    origin: run.origin,
    createdAt: run.createdAt,
  }
  if (run.model) out.model = run.model
  if (run.repoRoot) out.directory = run.repoRoot
  if (run.localSessionID) out.localSessionID = run.localSessionID
  if (run.remoteSessionID) out.remoteSessionID = run.remoteSessionID
  if (run.pending) out.pending = run.pending
  if (run.error) out.error = run.error
  if (run.branch) out.branch = run.branch
  if (run.hidden) out.hidden = true
  return out
}

type Verb = 'stop' | 'end' | 'bring-back' | 'pull' | 'open'
function verbOf(word: string): Verb | undefined {
  switch (word) {
    case 'stop':
    case 'end':
    case 'bring-back':
    case 'pull':
    case 'open':
      return word
    default:
      return undefined
  }
}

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

    let onUpdate: (run: RunRecord) => void = () => {}
    let subscriptionHooks: SubscriptionHooks | undefined
    const runs = new RunManager({
      apiUrl: config.apiUrl,
      subscription: {
        login: () => {
          if (!subscriptionHooks) throw new Problem('other', 'The plugin is still starting.')
          return subscriptionHooks.login()
        },
        explain: async (failure) => subscriptionHooks?.explain(failure),
      },
      apiKey,
      storage,
      directory: ctx.location.directory,
      autoStopMinutes: config.autoStopMinutes,
      image: config.image,
      connections: config.connections,
      allowHosts: config.allowHosts,
      remoteConfig: config.remoteConfig,
      log,
      onUpdate: (run) => onUpdate(run),
    })

    // Plugin instances run per location and share their storage. Each one follows and refreshes the runs of its own
    // repository; any one answers for any run.
    let rootPromise: Promise<string> | undefined
    const myRoot = () => {
      rootPromise ??= openRepo(ctx.location.directory)
        .then((repo) => repo.root)
        .catch(() => ctx.location.directory)
      return rootPromise
    }

    // ---- model credentials, with consent ------------------------------------------------------------------------

    // Every agent asks before a key or the ChatGPT login is shared: opencode allows actions it has no rule for, so
    // add one per action.
    await ctx.agent.transform((editor) => {
      for (const agent of editor.list())
        editor.update(agent.id, (a) => {
          for (const action of [CONSENT_ACTION, SUBSCRIPTION_ACTION])
            if (!a.permissions.some((rule) => rule.action === action))
              a.permissions.push({ action, resource: '*', effect: 'ask' })
        })
    })

    const setConsent = async (id: string, allow: boolean) => {
      await ctx.storage.set(`consent/${id}`, allow ? 'allow' : 'deny')
    }

    const consentOf = async (
      target: ConsentTarget | undefined,
    ): Promise<'allow' | 'deny' | 'ask'> => {
      if (!target) return 'allow'
      const stored = await ctx.storage.get(`consent/${target.id}`)
      return stored === 'allow' || stored === 'deny' ? stored : 'ask'
    }

    /**
     * Makes sure the user agreed, once per provider key and once for the ChatGPT subscription, that Farstar may keep
     * the credential. In a session, the question is opencode's own permission prompt; elsewhere (Desktop's new
     * sandbox) the caller asked already.
     */
    const ensureConsent = async (
      target: ConsentTarget | undefined,
      ask:
        | {
            sessionID: string
            source?: { type: 'tool'; messageID: string; id: string }
          }
        | undefined,
      say: (line: string) => void,
    ) => {
      if (!target) return
      const consent = await consentOf(target)
      if (consent === 'allow') return
      if (consent === 'deny') throw new Problem('consent_denied', target.denied)
      if (!ask)
        throw new Problem(
          'consent_needed',
          `${target.question} Answer with /farstar allow ${target.id} or /farstar deny ${target.id}.`,
        )
      say(target.asking)
      await ctx.permission.assert({
        sessionID: ask.sessionID,
        action: target.action,
        resources: [target.id],
        save: [target.id],
        metadata: { question: target.question },
        ...(ask.source ? { source: ask.source } : {}),
      })
      await setConsent(target.id, true)
    }

    /** The local catalog, or nothing when opencode cannot list it (then nothing is checked against it). */
    const catalog = async (): Promise<CatalogModel[]> => {
      try {
        const listed = await ctx.model.list()
        return listed.data.map((m) => ({
          id: m.id,
          providerID: m.providerID,
          name: m.name,
          enabled: m.enabled,
          cost: m.cost,
          variants: m.variants.map((v) => ({ id: v.id })),
        }))
      } catch (error) {
        log('model list failed', String(error))
        return []
      }
    }

    const sessionModel = async (
      sessionID: string | undefined,
    ): Promise<ModelChoice | undefined> => {
      if (!sessionID) return undefined
      try {
        const session = await ctx.session.get({ sessionID })
        if (!session.model) return undefined
        return {
          providerID: session.model.providerID,
          id: session.model.id,
          ...(session.model.variant ? { variant: session.model.variant } : {}),
        }
      } catch (error) {
        log('model from session failed', String(error))
        return undefined
      }
    }

    /**
     * The model the sandbox runs, and how it reaches it: the explicit choice, then the plugin option, then the calling
     * session's model (`composer`: what Desktop's model picker shows for it), then opencode's default. A model that
     * cannot run in a sandbox is refused here, before anything is created, with what can.
     */
    const chooseModel = async (input: {
      argument?: ModelChoice | undefined
      sessionID?: string | undefined
      composer?: ModelChoice | undefined
    }): Promise<{
      entry: ProviderEntry
      model: ModelChoice
      access: ModelAccess
      source: ModelSource
    }> => {
      const session =
        input.argument || config.model
          ? undefined
          : (input.composer ?? (await sessionModel(input.sessionID)))
      let fallback: ModelChoice | undefined
      if (!input.argument && !config.model && !session) {
        const info = (await ctx.model.default().catch(() => undefined))?.data
        if (info) fallback = { providerID: info.providerID, id: info.id }
      }
      const picked = pickModel({
        argument: input.argument,
        option: config.model,
        session,
        fallback,
      })
      if (!picked)
        throw new Problem(
          'provider_unsupported',
          `opencode has no model selected to run in the sandbox. ${CAN_RUN} Or set the plugin option "model".`,
        )
      const { model, source } = picked
      const listed = await catalog()
      if (model.providerID === FREE_PROVIDER.id) {
        // Only the models opencode serves without an account: the sandbox has no OpenCode key.
        const info = listed.find(
          (c) => c.providerID === model.providerID && c.id === model.id,
        )
        if (!info || !isFreeModel(info)) throw paidOpencodeModel(model.id)
        const problem = catalogProblem(model, listed, CAN_RUN)
        if (problem) throw problem
        return { entry: FREE_PROVIDER, model, access: { kind: 'free' }, source }
      }
      const entry = providerEntry(model.providerID)
      if (!entry) throw unsupportedProvider(model.providerID)
      const problem = catalogProblem(model, listed, CAN_RUN)
      if (problem) throw problem
      return { entry, model, access: await accessOf(entry), source }
    }

    /** The models a sandbox can run now: free models, providers with an API key connected, the ChatGPT login. */
    const runnableModels = async (): Promise<
      { model: string; name: string; access: ModelAccess['kind'] }[]
    > => {
      const listed = await catalog()
      const accessBy = new Map<string, ModelAccess['kind']>()
      for (const entry of PROVIDERS) {
        try {
          accessBy.set(entry.id, (await accessOf(entry)).kind)
        } catch {
          // No usable credential: that provider's models cannot run.
        }
      }
      return listed.flatMap((m) => {
        if (!m.enabled) return []
        const access =
          m.providerID === FREE_PROVIDER.id
            ? isFreeModel(m)
              ? 'free'
              : undefined
            : accessBy.get(m.providerID)
        return access
          ? [{ model: modelRef({ providerID: m.providerID, id: m.id }), name: m.name, access }]
          : []
      })
    }

    /**
     * Stores the access token of the ChatGPT login as the Farstar secret when it changed, and returns the secret's
     * placeholder. Only the access token: the refresh token is never read into the plugin's values. Consent must have
     * been given. A running sandbox gets a new value without a restart: the placeholder never changes and the egress
     * proxy reads the secret at request time (docs/secrets.md).
     */
    const syncSubscription = async (
      login: SubscriptionLogin,
      say: (line: string) => void,
    ): Promise<string> => {
      const host = login.method.host
      const fingerprint = createHash('sha256')
        .update(`${config.apiUrl}\n${host}\n${login.access}`)
        .digest('hex')
      await ctx.storage.set('subscription/expires', String(login.expires))
      const stored = await ctx.storage.get(`secret/${SUBSCRIPTION.id}`)
      const kept = placeholderOf(
        await ctx.storage.get(`placeholder/${SUBSCRIPTION.id}`),
        config.apiUrl,
      )
      if (stored === fingerprint && kept) return kept
      say(
        `storing the current access token of your ChatGPT login as Farstar secret ${SUBSCRIPTION.secret} (only sent to ${host}; never the refresh token)`,
      )
      const farstar = await runs.farstar()
      const secret = await farstar.secrets.put(SUBSCRIPTION.secret, {
        value: login.access,
        hosts: [host],
        header: { format: 'bearer' },
        description:
          'Current access token of the ChatGPT login in opencode (no refresh token), stored by the opencode plugin',
      })
      await ctx.storage.set(
        `placeholder/${SUBSCRIPTION.id}`,
        `${config.apiUrl} ${secret.placeholder}`,
      )
      await ctx.storage.set(`secret/${SUBSCRIPTION.id}`, fingerprint)
      log('subscription token stored', {
        host,
        expiresInMinutes: login.expires
          ? Math.round((login.expires - Date.now()) / 60_000)
          : 'never',
      })
      return secret.placeholder
    }

    /** How the sandbox reaches `entry`'s model with the credential opencode holds now. */
    const accessOf = async (entry: ProviderEntry): Promise<ModelAccess> =>
      accessFromCredential(entry, await credentialOf(entry))

    /**
     * Uploads what the sandbox needs to reach the model as a Farstar secret when it changed, and returns how the run
     * reaches the model and the secret's name. Consent must have been given.
     */
    const ensureSecret = async (
      entry: ProviderEntry,
      say: (line: string) => void,
    ): Promise<{ access: ModelAccess; secret?: string }> => {
      const access = await accessOf(entry)
      if (access.kind === 'free') return { access }
      if (access.kind === 'subscription') {
        await syncSubscription(access.login, say)
        return { access, secret: SUBSCRIPTION.secret }
      }
      const key = access.key
      const fingerprint = createHash('sha256')
        .update(`${config.apiUrl}\n${key}`)
        .digest('hex')
      if ((await ctx.storage.get(`secret/${entry.id}`)) === fingerprint)
        return { access, secret: secretName(entry) }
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
      return { access, secret: secretName(entry) }
    }

    const openaiEntry = (): ProviderEntry => {
      const entry = providerEntry(SUBSCRIPTION.providerID)
      if (!entry) throw new Problem('other', 'The OpenAI provider is missing.')
      return entry
    }

    /** Re-reads the ChatGPT login and keeps the secret current; what the run manager calls for subscription runs. */
    const subscription: SubscriptionHooks = {
      login: async (): Promise<RemoteLogin> => {
        const access = await accessOf(openaiEntry())
        if (access.kind !== 'subscription')
          throw new Problem(
            'login_unsupported',
            'This Farstar session uses your ChatGPT subscription, but opencode on this computer is no longer signed in to OpenAI with ChatGPT. Sign in again: /connect, pick OpenAI and sign in with ChatGPT, then retry.',
          )
        const placeholder = await syncSubscription(access.login, (line) =>
          log('subscription', line),
        )
        return {
          methodID: access.login.method.methodID,
          host: access.login.method.host,
          access: placeholder,
          metadata: { ...access.login.metadata },
        }
      },
      explain: async (failure: string) => {
        const stored = Number(await ctx.storage.get('subscription/expires'))
        const expired =
          Number.isFinite(stored) && loginExpired({ expires: stored })
        if (!expired && !looksLikeAuthFailure(failure)) return undefined
        // This plugin runs now, so opencode here can refresh the login: bring the stored token up to date, so that a
        // retry works.
        let fresh = false
        try {
          const access = await accessOf(openaiEntry())
          if (access.kind === 'subscription') {
            await syncSubscription(access.login, (line) =>
              log('subscription', line),
            )
            fresh = !loginExpired(access.login)
          }
        } catch (error) {
          log('subscription refresh after failure', String(error))
        }
        return subscriptionFailure({ failure, expired, fresh })
      },
    }
    subscriptionHooks = subscription

    // ---- delegation ---------------------------------------------------------------------------------------------

    /** Runs a tool or command is waiting on: their result reaches the session through the waiter, not a report. */
    const waiting = new Set<string>()

    /** Creates the run and sends the task. Checks sign-in, the repository, the model and consent first. */
    const startRun = async (input: {
      key: string
      task: string
      name?: string
      model?: ModelChoice
      origin: RunOrigin
      sessionID: string
      source?: { type: 'tool'; messageID: string; id: string }
      say: (line: string) => void
      signal?: AbortSignal
    }): Promise<RunRecord> => {
      const existing = await runs.byKey(input.key)
      if (existing && existing.status !== 'ended' && existing.promptID)
        return existing
      await runs.farstar()
      await openRepo(ctx.location.directory)
      const { entry, model, access } = await chooseModel({
        argument: input.model,
        sessionID: input.sessionID,
      })
      await ensureConsent(
        consentTarget(entry, access, config.apiUrl),
        {
          sessionID: input.sessionID,
          ...(input.source ? { source: input.source } : {}),
        },
        input.say,
      )
      const stored = await ensureSecret(entry, input.say)
      const run = await runs.create({
        key: input.key,
        title: input.name?.trim() || shortTitle(input.task),
        task: input.task,
        ...(input.name ? { name: input.name } : {}),
        origin: input.origin,
        localSessionID: input.sessionID,
        provider: entry,
        model,
        access: stored.access.kind,
        ...(stored.secret ? { secret: stored.secret } : {}),
        say: input.say,
        ...(input.signal ? { signal: input.signal } : {}),
      })
      input.say(`sending the task to the remote agent in ${run.name}`)
      await runs.send(run, input.signal)
      return run
    }

    /**
     * The credential opencode holds for the provider. Resolving an OAuth login refreshes it first when it expires
     * within five minutes (opencode 2.4.1, read in its bundle), so reading it keeps the ChatGPT login fresh.
     */
    const credentialOf = async (
      entry: ProviderEntry,
    ): Promise<ResolvedCredential> => {
      const connection = await ctx.integration.connection.active(entry.id)
      if (!connection) return undefined
      try {
        return narrowCredential(
          await ctx.integration.connection.resolve(connection),
        )
      } catch (error) {
        // The refresh failed: the login was revoked or its refresh token expired.
        log('credential resolve failed', entry.id, String(error))
        if (connection.type === 'credential' && connection.method === 'oauth')
          throw loginDead()
        throw error
      }
    }

    const resolveRun = async (arg: string): Promise<RunRecord> => {
      const run = await runs.get(arg)
      if (run) return run
      throw new Problem(
        'not_found',
        `There is no Farstar session "${arg}" started from this opencode. /farstar status lists them.`,
      )
    }

    /** Waits for a run with the given bound and turns the outcome into the text the agent and user read. */
    const waitFor = async (
      run: RunRecord,
      ms: number,
      signal: AbortSignal | undefined,
      progress: (line: string) => void,
    ): Promise<{ text: string; waited: Waited }> => {
      waiting.add(run.name)
      try {
        const waited = await runs.wait(run, ms, {
          ...(signal ? { signal } : {}),
          progress,
        })
        const latest = (await runs.get(run.name)) ?? run
        if (waited.kind === 'done' || waited.kind === 'failed') {
          latest.reported = true
          await runs.save(latest, false)
        }
        return { text: waitedText(latest, waited), waited }
      } finally {
        waiting.delete(run.name)
      }
    }

    await ctx.tool.transform((editor) => {
      editor.namespace({
        name: 'farstar',
        description:
          'Farstar cloud sandboxes: hand a coding task to an opencode agent on a copy of this repository and check back on it.',
      })
      editor.add({
        name: 'delegate',
        description:
          'Run a self-contained coding task on a copy of this repository in a Farstar cloud sandbox, by an opencode agent there. ' +
          'Use it for long or parallel work that should not touch the local checkout; give complete instructions. ' +
          'Leave out model unless the user named a model for the sandbox; by default the sandbox runs the model of this session. ' +
          "It waits up to wait_minutes (default 10, at most 30) and returns the remote agent's final answer, or says that the task is still " +
          'running or waits for the user. The sandbox costs the user money while it runs and stops by itself when idle.',
        input: {
          type: 'object',
          properties: {
            task: {
              type: 'string',
              description: 'Complete instructions for the remote agent.',
            },
            name: {
              type: 'string',
              description:
                'Optional short name for the session, such as "fix-login".',
            },
            model: {
              type: 'string',
              description:
                'Only when the user named one: the model for the sandbox as provider/model, such as openai/gpt-5.5, optionally with #variant.',
            },
            wait_minutes: {
              type: 'number',
              description:
                'How long to wait for the answer, in minutes (0 returns at once).',
            },
          },
          required: ['task'],
          additionalProperties: false,
        },
        options: { namespace: 'farstar', codemode: false },
        execute: async (raw, context) => {
          const input = delegateInput(raw)
          if (!input) return { content: 'farstar_delegate needs a task.' }
          if ('problem' in input)
            return {
              content: `Farstar: ${input.problem}`,
              metadata: { error: 'provider_unsupported' },
            }
          const progress = (line: string) =>
            void context
              .progress({ title: line, status: line })
              .catch(() => undefined)
          let run: RunRecord
          try {
            run = await startRun({
              key: `tool/${context.id}`,
              task: input.task,
              ...(input.name ? { name: input.name } : {}),
              ...(input.model ? { model: input.model } : {}),
              origin: 'tool',
              sessionID: context.sessionID,
              source: {
                type: 'tool',
                messageID: context.messageID,
                id: context.id,
              },
              say: progress,
              signal: context.signal,
            })
          } catch (error) {
            if (!(error instanceof Problem) && isPermissionError(error))
              throw error
            const problem = explain(error, config.apiUrl)
            log('delegate failed', problem.code, problem.message)
            return {
              content: `Farstar: ${problem.message}`,
              metadata: { error: problem.code },
            }
          }
          progress(`the remote agent in ${run.name} is working`)
          const { text, waited } = await waitFor(
            run,
            input.waitMs,
            context.signal,
            progress,
          )
          return {
            content: text,
            metadata: { farstarSession: run.name, state: waited.kind },
          }
        },
      })
      editor.add({
        name: 'status',
        description:
          'List the Farstar sandbox sessions started from this opencode, or show one by name: state, age and what it waits for.',
        input: {
          type: 'object',
          properties: {
            name: {
              type: 'string',
              description: 'A session name; leave out to list all.',
            },
          },
          additionalProperties: false,
        },
        options: { namespace: 'farstar', codemode: false },
        execute: async (raw) => {
          const name = field(raw, 'name').trim()
          try {
            if (name) {
              const run = await resolveRun(name)
              await runs.refresh([run]).catch(() => [])
              const latest = (await runs.get(name)) ?? run
              return {
                content: `${runLine(latest, Date.now())}\n${howToOpen(latest)}`,
              }
            }
            return { content: await status() }
          } catch (error) {
            return {
              content: `Farstar: ${explain(error, config.apiUrl).message}`,
            }
          }
        },
      })
      editor.add({
        name: 'result',
        description:
          'The final answer of the remote agent in a finished Farstar session, and a summary of what it changed.',
        input: {
          type: 'object',
          properties: {
            name: {
              type: 'string',
              description:
                'The session name, as farstar_delegate or farstar_status gave it.',
            },
          },
          required: ['name'],
          additionalProperties: false,
        },
        options: { namespace: 'farstar', codemode: false },
        execute: async (raw) => {
          try {
            const run = await resolveRun(field(raw, 'name').trim())
            const result = await runs.result(run)
            if (run.status === 'idle' || run.status === 'failed') {
              run.reported = true
              await runs.save(run, false)
            }
            return { content: resultText(run, result) }
          } catch (error) {
            return {
              content: `Farstar: ${explain(error, config.apiUrl).message}`,
            }
          }
        },
      })
    })

    // ---- commands -----------------------------------------------------------------------------------------------

    const status = async (): Promise<string> => {
      await runs.farstar()
      const local = (await runs.list()).filter((r) => r.status !== 'ended')
      let serverError = ''
      try {
        await runs.refresh(local)
      } catch (error) {
        serverError = explain(error, config.apiUrl).message
      }
      const now = Date.now()
      const lines = (await runs.list())
        .filter((r) => r.status !== 'ended')
        .map((r) => runLine(r, now))
      if (lines.length === 0)
        return (
          serverError ||
          'No Farstar sessions are open. /farstar <task> starts one.'
        )
      const head = serverError
        ? `${serverError} Last known state:`
        : `Farstar sessions (sandboxes stop after ${config.autoStopMinutes ? `${config.autoStopMinutes} min idle` : 'never: auto-stop is off'}):`
      return `${head}\n${lines.join('\n')}\n\n/farstar open NAME opens a session, /farstar stop NAME|all stops sandboxes, /farstar end NAME|all brings the work back and deletes them.`
    }

    /** Desktop windows that opened a session for `/farstar open`, by run name. */
    const openAcks = new Map<string, () => void>()

    const act = async (
      verb: 'stop' | 'end' | 'bring-back',
      arg: string,
    ): Promise<string> => {
      await runs.farstar()
      const targets =
        arg === 'all'
          ? (await runs.list()).filter((r) => r.status !== 'ended')
          : [await resolveRun(arg)]
      if (targets.length === 0)
        return 'Nothing to do: no Farstar sessions are open.'
      const out: string[] = []
      for (const run of targets) {
        try {
          if (verb === 'stop') {
            await runs.stop(run)
            out.push(
              `${run.name}: sandbox stopped; its disk is kept. Opening the session starts it again.`,
            )
          } else if (verb === 'end') {
            out.push(
              `${pulledText(run.name, await runs.end(run))} Session ended and sandbox deleted.`,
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

    let rpcEvents: {
      notice: (sessionID: string, text: string) => void
      open: (name: string, sessionID: string) => void
      updated: (run: RunRecord) => void
    } = { notice: () => {}, open: () => {}, updated: () => {} }

    const open = async (sessionID: string, name: string): Promise<string> => {
      const run = await resolveRun(name)
      if (run.status === 'ended')
        return `Farstar session ${run.name} has ended.`
      if (!run.remoteSessionID)
        return `Farstar session ${run.name} has no remote session yet (${run.status}).`
      if (run.hidden) {
        // Asked for by name: list it in Desktop again.
        run.hidden = false
        await runs.save(run)
      }
      // A Desktop window that shows this session opens the run's tab and says so; the terminal UI cannot.
      const acked = new Promise<boolean>((resolve) => {
        const timer = setTimeout(() => resolve(false), 2500)
        openAcks.set(run.name, () => {
          clearTimeout(timer)
          resolve(true)
        })
      })
      rpcEvents.open(run.name, sessionID)
      const desktop = await acked
      openAcks.delete(run.name)
      if (desktop)
        return `Opening ${run.name}'s session in OpenCode Desktop. Talk to the remote agent there.`
      await runs.farstar()
      return attachText(run, await runs.attach(run))
    }

    const say = async (sessionID: string, text: string) => {
      rpcEvents.notice(sessionID, text)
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

    const help =
      'Farstar runs a task on a copy of this repository, by an opencode agent in a cloud sandbox.\n' +
      '/farstar <task> · /farstar status · /farstar open NAME · /farstar bring-back NAME · /farstar stop NAME|all · /farstar end NAME|all · /farstar allow|deny PROVIDER\n' +
      `Not signed in? ${SIGN_IN_HINT}`

    await ctx.command.transform((editor) => {
      editor.add({
        name: 'farstar',
        description:
          'Run a task in a Farstar cloud sandbox (also: status, open, stop, end, bring-back, allow, deny)',
        execute: async ({ sessionID, prompt }) => {
          const text = prompt.text.trim()
          const [first = '', ...rest] = text.split(/\s+/)
          const arg = rest.join(' ')
          try {
            if (text === '' || text === 'help') return say(sessionID, help)
            if (text === 'status') return say(sessionID, await status())
            const verb = verbOf(first)
            if (verb && rest.length === 1) {
              if (verb === 'open')
                return say(sessionID, await open(sessionID, arg))
              return say(
                sessionID,
                await act(verb === 'pull' ? 'bring-back' : verb, arg),
              )
            }
            if (
              (first === 'allow' || first === 'deny') &&
              rest.length === 1 &&
              consentKnown(arg)
            ) {
              await setConsent(arg, first === 'allow')
              if (arg === SUBSCRIPTION.id)
                return say(
                  sessionID,
                  first === 'allow'
                    ? 'Farstar may store the current access token of your ChatGPT login (never the refresh token) as a secret for sandboxes; sandbox use counts against your ChatGPT plan.'
                    : 'Farstar will not use your ChatGPT login.',
                )
              const entry = providerEntry(arg)
              return say(
                sessionID,
                first === 'allow'
                  ? `Farstar may store your ${entry?.name ?? arg} API key as a secret for sandboxes.`
                  : `Farstar will not use your ${entry?.name ?? arg} API key.`,
              )
            }
            // A task: start it in the background; the result arrives in this session when the remote agent is done.
            const parsed = parseTaskCommand(text)
            if (parsed instanceof Problem)
              return say(sessionID, `Farstar: ${parsed.message}`)
            await runs.farstar()
            // Refused before anything is created when the model cannot run in a sandbox.
            const chosen = await chooseModel({
              argument: parsed.model,
              sessionID,
            })
            const key = `command/${sessionID}/${randomBytes(4).toString('hex')}`
            await say(
              sessionID,
              `Starting a Farstar sandbox with ${modelRef(chosen.model)} for: ${shortTitle(parsed.task)}`,
            )
            void (async () => {
              try {
                const run = await startRun({
                  key,
                  task: parsed.task,
                  model: chosen.model,
                  origin: 'command',
                  sessionID,
                  say: (line) => log('command', line),
                })
                await say(
                  sessionID,
                  `Farstar session ${run.name} is working on it. You will get its answer here. ${howToOpen(run)}`,
                )
                void runs.follow(run).catch(() => undefined)
              } catch (error) {
                const problem = isPermissionError(error)
                  ? new Problem(
                      'consent_denied',
                      'You did not allow Farstar to use your model credential (an API key or your ChatGPT login), so no sandbox was started.',
                    )
                  : explain(error, config.apiUrl)
                await say(sessionID, `Farstar: ${problem.message}`)
              }
            })()
          } catch (error) {
            await say(
              sessionID,
              `Farstar: ${explain(error, config.apiUrl).message}`,
            )
          }
        },
      })
    })

    // Reports: the answer of a task nobody waits for any more, and "needs input", go to the session that delegated.
    const reportTimers = new Map<string, ReturnType<typeof setTimeout>>()
    const lastStatus = new Map<string, string>()
    const report = (run: RunRecord) => {
      const before = lastStatus.get(run.name)
      lastStatus.set(run.name, run.status)
      if (
        before === run.status ||
        !run.localSessionID ||
        run.origin === 'desktop'
      )
        return
      if (
        run.status !== 'idle' &&
        run.status !== 'failed' &&
        run.status !== 'needs_input'
      )
        return
      clearTimeout(reportTimers.get(run.name))
      // A waiting tool call gets the outcome itself; give it a moment to say so before reporting here.
      reportTimers.set(
        run.name,
        setTimeout(() => {
          reportTimers.delete(run.name)
          void (async () => {
            if (waiting.has(run.name)) return
            const latest = await runs.get(run.name)
            if (!latest || latest.status !== run.status) return
            if (latest.status === 'needs_input') {
              await say(
                latest.localSessionID,
                waitedText(latest, {
                  kind: 'input',
                  pending: { kind: 'permission', id: '', text: latest.pending },
                }),
              )
              return
            }
            if (latest.reported || !latest.result) return
            latest.reported = true
            await runs.save(latest, false)
            await say(
              latest.localSessionID,
              waitedText(
                latest,
                latest.status === 'idle'
                  ? { kind: 'done', text: latest.result }
                  : { kind: 'failed', text: latest.result },
              ),
            )
          })().catch((error: unknown) => log('report failed', String(error)))
        }, 1500),
      )
    }
    onUpdate = (run) => {
      rpcEvents.updated(run)
      report(run)
    }

    // ---- RPC for the TUI and Desktop parts ----------------------------------------------------------------------

    const problemOf = (error: unknown) => {
      const p = explain(error, config.apiUrl)
      return { code: p.code, message: p.message }
    }

    let lastRefresh = 0
    const refreshAll = async () => {
      if (Date.now() - lastRefresh < 20_000) return
      lastRefresh = Date.now()
      const root = await myRoot()
      const all = await runs.list()
      await runs.refresh(all, { follow: (r) => r.repoRoot === root })
    }

    const rpc = await ctx.rpc.register(Farstar, {
      runs: async () => {
        if (await apiKey())
          await Promise.race([
            refreshAll().catch((error: unknown) =>
              log('refresh failed', String(error)),
            ),
            new Promise((r) => setTimeout(r, 5000)),
          ])
        return {
          runs: (await runs.list())
            .filter((r) => r.status !== 'ended')
            .map(view),
        }
      },
      endpoint: async (input) => {
        try {
          const run = await resolveRun(field(input, 'name'))
          const ep = await runs.endpoint(run, {
            resume: get(input, 'resume') === true,
          })
          return {
            name: run.name,
            url: ep.url,
            password: ep.token,
            ...(run.remoteSessionID
              ? { remoteSessionID: run.remoteSessionID }
              : {}),
          }
        } catch (error) {
          return { problem: problemOf(error) }
        }
      },
      prepare: async (input) => {
        try {
          await runs.farstar()
          const repo = await openRepo(
            field(input, 'directory') || ctx.location.directory,
          )
          const { entry, model, access, source } = await chooseModel(
            desktopModel(input),
          )
          const target = consentTarget(entry, access, config.apiUrl)
          return {
            repository: repo.root,
            provider: target?.id ?? entry.id,
            providerName:
              access.kind === 'subscription' ? SUBSCRIPTION.name : entry.name,
            model: modelRef(model),
            source,
            access: access.kind,
            models: await runnableModels(),
            consent: await consentOf(target),
            question: target?.question ?? '',
            ...(target
              ? { consentTitle: target.title, denied: target.denied }
              : {}),
            autoStopMinutes: config.autoStopMinutes,
          }
        } catch (error) {
          return { problem: problemOf(error) }
        }
      },
      provision: async (input) => {
        try {
          await runs.farstar()
          const directory = field(input, 'directory') || ctx.location.directory
          const { entry, model, access } = await chooseModel(
            desktopModel(input),
          )
          await ensureConsent(
            consentTarget(entry, access, config.apiUrl),
            undefined,
            () => {},
          )
          const stored = await ensureSecret(entry, () => {})
          const run = await runs.create({
            key: `desktop/${randomBytes(6).toString('hex')}`,
            title: 'Farstar sandbox',
            task: '',
            origin: 'desktop',
            ...(field(input, 'localSessionID')
              ? { localSessionID: field(input, 'localSessionID') }
              : {}),
            provider: entry,
            model,
            access: stored.access.kind,
            ...(stored.secret ? { secret: stored.secret } : {}),
            say: (line) => log('provision', line),
            directory,
          })
          const ep = await runs.endpoint(run, { resume: true })
          return {
            name: run.name,
            url: ep.url,
            password: ep.token,
            remoteSessionID: run.remoteSessionID,
          }
        } catch (error) {
          return { problem: problemOf(error) }
        }
      },
      consent: async (input) => {
        const provider = field(input, 'provider')
        if (!consentKnown(provider))
          return { message: `Unknown provider ${provider}.` }
        const allow = get(input, 'allow') === true
        await setConsent(provider, allow)
        return { message: allow ? 'allowed' : 'denied' }
      },
      opened: async (input) => {
        openAcks.get(field(input, 'name'))?.()
        return { message: 'ok' }
      },
      forget: async (input) => {
        const run = await runs.get(field(input, 'name'))
        if (!run) return { message: 'unknown' }
        run.hidden = true
        await runs.save(run)
        return {
          message: `${run.name} is no longer listed in Desktop. /farstar end ${run.name} ends it.`,
        }
      },
      bringBack: async (input) => ({
        message: await act('bring-back', field(input, 'name')).catch(
          (e: unknown) => explain(e, config.apiUrl).message,
        ),
      }),
      stop: async (input) => ({
        message: await act('stop', field(input, 'name')).catch(
          (e: unknown) => explain(e, config.apiUrl).message,
        ),
      }),
      end: async (input) => ({
        message: await act('end', field(input, 'name')).catch(
          (e: unknown) => explain(e, config.apiUrl).message,
        ),
      }),
    })
    rpcEvents = {
      updated: (r) =>
        void rpc.events
          .emit('updated', view(r))
          .catch((error: unknown) => log('emit failed', String(error))),
      notice: (sessionID, text) =>
        void rpc.events
          .emit('notice', { sessionID, text })
          .catch((error: unknown) => log('emit failed', String(error))),
      open: (name, sessionID) =>
        void rpc.events
          .emit('open', { name, sessionID, directory: ctx.location.directory })
          .catch((error: unknown) => log('emit failed', String(error))),
    }

    // ---- keeping runs in step: idle stops, sessions ended elsewhere, work that was running before a restart -----

    const tick = async () => {
      if (!(await apiKey())) return
      // While a run on the ChatGPT subscription is live, keep the token behind its placeholder current: reading the
      // login refreshes it in opencode when it is about to expire, and a changed token is stored at once.
      const root = await myRoot()
      // Each instance keeps the token current for the runs of its own repository; the token is the same for all.
      const live = (await runs.list()).some(
        (r) =>
          r.access === 'subscription' &&
          r.repoRoot === root &&
          r.status !== 'ended' &&
          r.status !== 'stopped',
      )
      if (live)
        await subscription
          .login()
          .catch((error: unknown) =>
            log('subscription refresh failed', String(error)),
          )
      const mine = (await runs.list()).filter(
        (r) => r.status !== 'ended' && r.repoRoot === root,
      )
      if (mine.length === 0) return
      await runs.refresh(mine, { follow: () => true })
    }
    const first = setTimeout(
      () =>
        void tick().catch((error: unknown) =>
          log('refresh failed', String(error)),
        ),
      5_000,
    )
    const timer = setInterval(
      () =>
        void tick().catch((error: unknown) =>
          log('refresh failed', String(error)),
        ),
      REFRESH_MS,
    )

    log('setup done')
    return async () => {
      clearTimeout(first)
      clearInterval(timer)
      for (const t of reportTimers.values()) clearTimeout(t)
      for (const flow of flows.values()) flow.cancel()
      await runs.close()
    }
  },
})

/** opencode's permission errors (a declined or denied prompt): they must reach the session as they are. */
function isPermissionError(error: unknown): boolean {
  if (typeof error !== 'object' || error === null) return false
  const tag = Reflect.get(error, '_tag')
  const name = Reflect.get(error, 'name')
  const text =
    typeof tag === 'string' ? tag : typeof name === 'string' ? name : ''
  return (
    /Permission|Declined|Rejected|Tool\.Error/.test(text) ||
    /^Permission\./.test(String(error))
  )
}

/** The placeholder kept for the Farstar server at `apiUrl` ("<apiUrl> <placeholder>"), or undefined. */
export function placeholderOf(value: unknown, apiUrl: string): string | undefined {
  if (typeof value !== 'string') return undefined
  const [url, placeholder] = value.split(' ')
  return url === apiUrl && placeholder ? placeholder : undefined
}

/**
 * The model inputs of Desktop's `prepare` and `provision`: the model the user picked in the dialog, the local session
 * that was open, and what that session's model picker shows.
 */
export function desktopModel(input: unknown): {
  argument?: ModelChoice
  sessionID?: string
  composer?: ModelChoice
} {
  const argument = parseModelRef(field(input, 'model'))
  const composer = parseModelRef(field(input, 'sessionModel'))
  const sessionID = field(input, 'localSessionID')
  return {
    ...(argument ? { argument } : {}),
    ...(sessionID ? { sessionID } : {}),
    ...(composer ? { composer } : {}),
  }
}

export { CAN_RUN }
