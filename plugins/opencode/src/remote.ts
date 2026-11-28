import { OpenCode, type OpenCodeClient } from '@opencode/client'
// Talking to the sandbox's opencode server: an idempotent task prompt, waiting for the outcome of the remote agent's
// work, and pairing tokens for the apps that open the remote session. Built to survive a retried tool call, a plugin
// restart and an event stream that drops. The task prompt carries a message ID chosen once per run and recorded
// before it is sent, so sending it again never makes a second user message on the remote (opencode 2.4.1 dedupes
// prompts by ID; checked against a real server).
//
// Prompts the remote agent raises (permissions, questions) are never answered from here: the user answers them in
// the remote session itself, opened in OpenCode Desktop or a second terminal.
import { randomBytes } from 'node:crypto'

import type { Json } from './providers.ts'
import { OPENCODE_USER } from './scripts.ts'

export function remoteClient(url: string, password: string): OpenCodeClient {
  return OpenCode.make({
    baseUrl: url,
    headers: {
      authorization: `Basic ${Buffer.from(`${OPENCODE_USER}:${password}`).toString('base64')}`,
    },
  })
}

const base62 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz'

/** A message ID in opencode's ascending format (`msg_` + 12 hex digits of time + 14 random characters). */
export function newMessageID(now = Date.now()): string {
  const time = (BigInt(now) * 0x1000n + BigInt(randomBytes(1)[0] ?? 0))
    .toString(16)
    .padStart(12, '0')
    .slice(-12)
  const random = Array.from(randomBytes(14), (byte) => base62[byte % 62]).join(
    '',
  )
  return `msg_${time}${random}`
}

/**
 * How far the sandbox's clock is ahead of this one, in milliseconds, from the `Date` header of the server's answer.
 * Message IDs carry a time, and the remote orders messages by them, so a prompt's ID is made on the remote's clock,
 * a second early, to sort before the reply it causes.
 */
export async function remoteClockOffset(
  url: string,
  password: string,
): Promise<number> {
  try {
    const before = Date.now()
    const res = await fetch(`${url}/api/info`, {
      headers: {
        authorization: `Basic ${Buffer.from(`${OPENCODE_USER}:${password}`).toString('base64')}`,
      },
      signal: AbortSignal.timeout(10_000),
    })
    const date = Date.parse(res.headers.get('date') ?? '')
    if (Number.isNaN(date)) return -1000
    return date - Math.round((before + Date.now()) / 2) - 1000
  } catch {
    return -1000
  }
}

export type Outcome =
  | { readonly kind: 'done'; readonly text: string }
  | { readonly kind: 'failed'; readonly text: string }
  | { readonly kind: 'input'; readonly pending: Pending }

/** What the remote agent waits for: a permission prompt or a question, described in one line. */
export interface Pending {
  readonly kind: 'permission' | 'question'
  readonly id: string
  readonly text: string
}

/** A message as the turn logic reads it; opencode's SessionMessageInfo fits. */
export interface RemoteMessage {
  readonly id: string
  readonly type: string
  readonly content?: ReadonlyArray<{ readonly type: string; readonly text?: string }>
  readonly error?: unknown
  readonly time?: { readonly created?: number; readonly completed?: number }
  readonly finish?: string
  readonly outcome?: string
}

/** The part of the opencode client the turn logic uses (OpenCodeClient fits), so tests can script a fake remote. */
export interface RemoteApi {
  readonly session: {
    prompt(input: { readonly sessionID: string; readonly id: string; readonly text: string }): Promise<unknown>
    active(): Promise<{ readonly [sessionID: string]: unknown }>
    interrupt(input: { readonly sessionID: string }): Promise<unknown>
    readonly form: {
      list(input: { readonly sessionID: string }): Promise<ReadonlyArray<{ readonly id: string; readonly title: string; readonly fields: unknown }>>
    }
  }
  readonly message: {
    list(input: { readonly sessionID: string; readonly order: 'desc'; readonly limit: number }): Promise<{ readonly data: ReadonlyArray<RemoteMessage> }>
  }
  readonly permission: {
    list(input: { readonly sessionID: string }): Promise<
      ReadonlyArray<{ readonly id: string; readonly action: string; readonly resources: ReadonlyArray<string>; readonly message?: string }>
    >
  }
  readonly event: {
    subscribe(options: { readonly types: ReadonlyArray<RemoteEventType>; readonly signal: AbortSignal }): AsyncIterable<{ readonly type: string }>
  }
}

export type RemoteEventType =
  | 'session.idle'
  | 'session.execution.failed'
  | 'session.execution.interrupted'
  | 'permission.asked'
  | 'form.created'
  | 'session.tool.input.started'

function record(value: unknown): { [key: string]: unknown } | undefined {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
    ? { ...value }
    : undefined
}

function text(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

/** The remote user message with this ID exists. */
export async function hasMessage(
  remote: RemoteApi,
  sessionID: string,
  messageID: string,
): Promise<boolean> {
  const page = await remote.message.list({
    sessionID,
    order: 'desc',
    limit: 50,
  })
  return page.data.some((m) => m.id === messageID)
}

/** Sends `body` as user message `messageID` unless it is already there. */
export async function promptOnce(
  remote: RemoteApi,
  sessionID: string,
  messageID: string,
  body: string,
): Promise<'sent' | 'already'> {
  if (await hasMessage(remote, sessionID, messageID)) return 'already'
  await remote.session.prompt({ sessionID, id: messageID, text: body })
  return 'sent'
}

interface Reply {
  readonly text: string
  readonly error: string
  readonly complete: boolean
  readonly empty?: boolean
}

/** The last assistant answer after user message `after`. */
export async function replyAfter(
  remote: RemoteApi,
  sessionID: string,
  after: string,
): Promise<Reply | undefined> {
  const page = await remote.message.list({
    sessionID,
    order: 'desc',
    limit: 100,
  })
  // Newest first: the turn's end marker (an `idle` message, with the outcome) comes before its answer.
  let ended: { failed: string } | undefined
  for (const message of page.data) {
    if (message.id === after) break
    if (message.type === 'idle') {
      ended ??= { failed: message.outcome === 'failed' || message.error ? describeError(message.error ?? 'the turn failed') : '' }
      continue
    }
    if (message.type !== 'assistant') continue
    const body = (message.content ?? [])
      .flatMap((part) => (part.type === 'text' && part.text ? [part.text] : []))
      .join('\n')
      .trim()
    const error = message.error ? describeError(message.error) : ''
    if (!body && !error) continue
    return { text: body, error: error || (body ? '' : (ended?.failed ?? '')), complete: message.time?.completed !== undefined || Boolean(message.finish) }
  }
  if (ended) return { text: '', error: ended.failed, complete: true, empty: !ended.failed }
  return undefined
}

function describeError(error: unknown): string {
  const r = record(error)
  if (!r) return String(error)
  const data = record(r.data)
  return (
    text(data?.message) ||
    text(r.message) ||
    text(r.name) ||
    JSON.stringify(error)
  )
}

function describePermission(request: {
  action: string
  resources: readonly string[]
  message?: string
}): string {
  const what = request.message || `${request.action} ${request.resources.join(', ')}`.trim()
  return `a permission prompt: ${what}`
}

function describeForm(form: { title: string; fields: unknown }): string {
  const fields = Array.isArray(form.fields) ? form.fields.map(record).filter((f) => f !== undefined) : []
  const labels = fields.map((f) => text(f.label) || text(f.title) || text(f.key) || text(f.id)).filter(Boolean)
  return `a question: ${form.title}${labels.length > 0 ? ` (${labels.join(', ')})` : ''}`
}

/** The first prompt the remote agent waits on that is not in `skip`. */
export async function pendingNow(
  remote: RemoteApi,
  sessionID: string,
  skip: ReadonlySet<string> = new Set(),
): Promise<Pending | undefined> {
  const permissions = await remote.permission.list({ sessionID }).catch(() => [])
  const permission = permissions.find((p) => !skip.has(p.id))
  if (permission) return { kind: 'permission', id: permission.id, text: describePermission(permission) }
  const forms = await remote.session.form.list({ sessionID }).catch(() => [])
  const form = forms.find((f) => !skip.has(f.id))
  if (form) return { kind: 'question', id: form.id, text: describeForm(form) }
  return undefined
}

async function isActive(
  remote: RemoteApi,
  sessionID: string,
): Promise<boolean> {
  const active = await remote.session.active()
  return sessionID in active
}

/**
 * Waits until the remote work that prompt `after` started finishes, fails, or needs input. Safe to call again for the
 * same prompt (after a retry, a dropped stream or a restart): it looks at the remote's state before following events.
 * Prompts listed in `skip` were already reported and do not count as needing input again.
 */
export async function awaitOutcome(
  remote: RemoteApi,
  sessionID: string,
  after: string,
  options: {
    signal?: AbortSignal
    emit?: (line: string) => void
    log?: (...parts: unknown[]) => void
    settleMs?: number
    skip?: ReadonlySet<string>
  },
): Promise<Outcome> {
  const skip = options.skip ?? new Set<string>()
  const settled = async (): Promise<Outcome | undefined> => {
    const pending = await pendingNow(remote, sessionID, skip)
    if (pending) return { kind: 'input', pending }
    if (await isActive(remote, sessionID)) return undefined
    const reply = await replyAfter(remote, sessionID, after)
    if (reply?.error && !reply.text) return { kind: 'failed', text: reply.error }
    if (reply?.empty) return { kind: 'done', text: '(the sandbox agent stopped without a reply)' }
    if (reply) return { kind: 'done', text: reply.text }
    return undefined
  }

  for (let attempt = 0; ; attempt++) {
    options.signal?.throwIfAborted()
    const local = new AbortController()
    const onAbort = () => local.abort()
    options.signal?.addEventListener('abort', onAbort, { once: true })
    try {
      const events = remote.event.subscribe(
        {
          types: [
            'session.idle',
            'session.execution.failed',
            'session.execution.interrupted',
            'permission.asked',
            'form.created',
            'session.tool.input.started',
          ],
          signal: local.signal,
        },
      )
      let idleWithoutReply = 0
      for await (const event of events) {
        if (event.type === 'server.connected') {
          const now = await settled()
          if (now) return now
          continue
        }
        const data = record(Reflect.get(event, 'data'))
        if (!data) continue
        const form = record(data.form)
        const owner = text(data.sessionID) || text(form?.sessionID)
        if (owner !== sessionID) continue
        switch (event.type) {
          case 'session.tool.input.started':
            if (text(data.name)) options.emit?.(`- ${text(data.name)}\n`)
            break
          case 'permission.asked':
          case 'form.created': {
            const pending = await pendingNow(remote, sessionID, skip)
            if (pending) return { kind: 'input', pending }
            break
          }
          case 'session.execution.interrupted':
            return {
              kind: 'failed',
              text: 'The sandbox agent was interrupted.',
            }
          case 'session.execution.failed':
          case 'session.idle': {
            // The reply is written just before idle; give the store a moment when it is not there yet.
            const now = await settled()
            if (now) return now
            if (event.type === 'session.execution.failed')
              return { kind: 'failed', text: describeError(data.error) }
            idleWithoutReply++
            if (idleWithoutReply >= 2)
              return {
                kind: 'done',
                text: '(the sandbox agent stopped without a reply)',
              }
            await new Promise((resolve) =>
              setTimeout(resolve, options.settleMs ?? 300),
            )
            const later = await settled()
            if (later) return later
            break
          }
        }
      }
    } catch (error) {
      if (options.signal?.aborted) throw error
      options.log?.('remote events dropped', String(error))
    } finally {
      options.signal?.removeEventListener('abort', onAbort)
      local.abort()
    }
    // The stream ended without an outcome: look again, then follow a new stream.
    const now = await settled().catch(() => undefined)
    if (now) return now
    await new Promise((resolve) =>
      setTimeout(resolve, Math.min(5_000, 250 * 2 ** Math.min(attempt, 4))),
    )
  }
}

/** The newest assistant answer in the session, whoever prompted it (the user may have continued in the session). */
export async function lastAnswer(remote: RemoteApi, sessionID: string): Promise<string> {
  const page = await remote.message.list({ sessionID, order: 'desc', limit: 50 })
  for (const message of page.data) {
    if (message.type !== 'assistant') continue
    const body = (message.content ?? [])
      .flatMap((part) => (part.type === 'text' && part.text ? [part.text] : []))
      .join('\n')
      .trim()
    if (body) return body
  }
  return ''
}

/**
 * A session token for the remote server, from a one-time pairing code (`POST /api/pair`, then
 * `GET /auth/connect/<code>` asking for JSON). It works as the HTTP basic password with user `opencode`, for 30 days,
 * and is what the apps get instead of the server's own password.
 */
export async function pairToken(url: string, password: string, signal?: AbortSignal): Promise<string> {
  const auth = `Basic ${Buffer.from(`${OPENCODE_USER}:${password}`).toString('base64')}`
  const timeout = AbortSignal.timeout(15_000)
  const both = signal ? AbortSignal.any([signal, timeout]) : timeout
  const pair = await fetch(`${url}/api/pair`, { method: 'POST', headers: { authorization: auth }, signal: both })
  if (!pair.ok) throw new Error(`the sandbox's opencode refused a pairing code (HTTP ${pair.status})`)
  const code = text(record(await pair.json())?.code)
  if (!code) throw new Error("the sandbox's opencode returned no pairing code")
  const connect = await fetch(`${url}/auth/connect/${encodeURIComponent(code)}`, { headers: { accept: 'application/json' }, signal: both })
  if (!connect.ok) throw new Error(`the sandbox's opencode refused its own pairing code (HTTP ${connect.status})`)
  const token = text(record(await connect.json())?.token)
  if (!token) throw new Error("the sandbox's opencode returned no session token")
  return token
}

/**
 * The ChatGPT login the sandbox's opencode gets: the login method, the placeholder of the Farstar secret that holds
 * the access token (the egress proxy swaps the token in), and the login's non-secret metadata (the account ID).
 */
export interface RemoteLogin {
  readonly methodID: string
  /** The host opencode sends this login's requests to. */
  readonly host: string
  readonly access: string
  readonly metadata: { [key: string]: Json }
}

/** The label of the login the plugin makes on the sandbox's opencode. */
export const REMOTE_LOGIN_LABEL = 'ChatGPT subscription via Farstar'

/** The part of the opencode client that manages logins (OpenCodeClient fits). */
export interface RemoteCredentialApi {
  readonly credential: {
    list(): Promise<
      ReadonlyArray<{
        readonly id: string
        readonly integrationID: string
        readonly label: string
        readonly active: boolean
        readonly value: unknown
      }>
    >
    create(input: {
      readonly integrationID: string
      readonly label: string
      readonly value: {
        readonly type: 'oauth'
        readonly methodID: string
        readonly refresh: string
        readonly access: string
        readonly expires: number
        readonly metadata: { [key: string]: Json }
      }
      readonly activate: boolean
    }): Promise<{ readonly id: string }>
    activate(input: { readonly credentialID: string }): Promise<unknown>
  }
  readonly provider: {
    list(input: { readonly location: { readonly directory: string } }): Promise<{
      readonly data: ReadonlyArray<{ readonly id: string; readonly settings?: unknown }>
    }>
  }
}

function sameJson(a: unknown, b: unknown): boolean {
  return JSON.stringify(a) === JSON.stringify(b)
}

/**
 * Makes the sandbox's opencode signed in to OpenAI with `login`, as the active OpenAI login. The login holds no
 * refresh token, and `expires` is 0, which opencode 2.4.1 reads as "never expires", so the sandbox never tries to
 * refresh it (read in the 2.4.1 bundle: a login is refreshed only when `expires !== 0 && expires <= now + 5 min`).
 * The local opencode keeps the real login fresh and the plugin replaces the token behind the placeholder.
 */
export async function ensureRemoteLogin(
  remote: RemoteCredentialApi,
  login: RemoteLogin,
): Promise<'present' | 'activated' | 'created'> {
  const all = await remote.credential.list()
  const mine = all.find((entry) => {
    if (entry.integrationID !== 'openai') return false
    const value = record(entry.value)
    return (
      value !== undefined &&
      value.type === 'oauth' &&
      value.methodID === login.methodID &&
      value.access === login.access &&
      value.refresh === '' &&
      value.expires === 0 &&
      sameJson(value.metadata ?? {}, login.metadata)
    )
  })
  if (mine?.active) return 'present'
  if (mine) {
    await remote.credential.activate({ credentialID: mine.id })
    return 'activated'
  }
  await remote.credential.create({
    integrationID: 'openai',
    label: REMOTE_LOGIN_LABEL,
    value: {
      type: 'oauth',
      methodID: login.methodID,
      refresh: '',
      access: login.access,
      expires: 0,
      metadata: login.metadata,
    },
    activate: true,
  })
  return 'created'
}

/**
 * Waits until the sandbox's opencode serves OpenAI through the login (its OpenAI provider points at `host`). opencode
 * reloads its providers a moment after a login is created; a task sent before that would go to the API-key endpoint
 * and be refused by the egress proxy.
 */
export async function waitRemoteLogin(
  remote: RemoteCredentialApi,
  directory: string,
  host: string,
  options: { timeoutMs?: number; intervalMs?: number; signal?: AbortSignal } = {},
): Promise<boolean> {
  const deadline = Date.now() + (options.timeoutMs ?? 20_000)
  for (;;) {
    options.signal?.throwIfAborted()
    const listed = await remote.provider.list({ location: { directory } }).catch(() => undefined)
    const openai = listed?.data.find((p) => p.id === 'openai')
    const baseURL = record(openai?.settings)?.baseURL
    if (typeof baseURL === 'string' && URL.canParse(baseURL) && new URL(baseURL).hostname === host) return true
    if (Date.now() > deadline) return false
    await new Promise((resolve) => setTimeout(resolve, options.intervalMs ?? 250))
  }
}
