import { OpenCode, type OpenCodeClient } from '@opencode/client'
// Talking to the sandbox's opencode server: idempotent prompts and waiting for the outcome of a turn. Built to survive
// what the bridge sees in practice: opencode retrying a "model call" after a dropped stream, the plugin restarting,
// and an event stream that drops. A prompt carries a message ID chosen once per local turn, so sending it again never
// makes a second user message on the remote (opencode 2.4.1 dedupes prompts by ID; checked against a real server).
import { randomBytes } from 'node:crypto'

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

export type Pending =
  | { readonly kind: 'permission'; readonly id: string; readonly text: string }
  | {
      readonly kind: 'form'
      readonly id: string
      readonly text: string
      readonly field: string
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
      reply(input: { readonly sessionID: string; readonly formID: string; readonly answer: { readonly [key: string]: string } }): Promise<void>
      cancel(input: { readonly sessionID: string; readonly formID: string; readonly message?: string }): Promise<void>
    }
  }
  readonly message: {
    list(input: { readonly sessionID: string; readonly order: 'desc'; readonly limit: number }): Promise<{ readonly data: ReadonlyArray<RemoteMessage> }>
  }
  readonly permission: {
    list(input: { readonly sessionID: string }): Promise<
      ReadonlyArray<{ readonly id: string; readonly action: string; readonly resources: ReadonlyArray<string>; readonly message?: string }>
    >
    reply(input: { readonly sessionID: string; readonly requestID: string; readonly decision: 'once' | 'always' | 'reject'; readonly message?: string }): Promise<void>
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
  const what =
    request.message ||
    `${request.action} ${request.resources.join(', ')}`.trim()
  return (
    `The sandbox agent asks for permission: ${what}\n\n` +
    'Reply "allow" (this once), "always", or "deny" (you can add a reason after "deny"). Anything else you type is sent back as a refusal with your words.'
  )
}

function describeForm(form: { id: string; title: string; fields: unknown }): {
  text: string
  field: string
} {
  const fields = Array.isArray(form.fields)
    ? form.fields.map(record).filter((f) => f !== undefined)
    : []
  const lines = fields.map(
    (f) =>
      `- ${text(f.label) || text(f.title) || text(f.key) || text(f.id)}${text(f.description) ? `: ${text(f.description)}` : ''}`,
  )
  const single =
    fields.length === 1 ? text(fields[0]?.key) || text(fields[0]?.id) : ''
  return {
    text: `The sandbox agent asks: ${form.title}\n${lines.join('\n')}\n\nReply here with your answer.`,
    field: single,
  }
}

async function pendingNow(
  remote: RemoteApi,
  sessionID: string,
): Promise<Pending | undefined> {
  const permissions = await remote.permission
    .list({ sessionID })
    .catch(() => [])
  const first = permissions[0]
  if (first)
    return { kind: 'permission', id: first.id, text: describePermission(first) }
  const forms = await remote.session.form.list({ sessionID }).catch(() => [])
  const form = forms[0]
  if (form) {
    const d = describeForm(form)
    return { kind: 'form', id: form.id, text: d.text, field: d.field }
  }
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
 * Waits until the remote turn that `after` started finishes, fails, or needs input. Safe to call again for the same
 * turn (after a retry, a dropped stream or a restart): it looks at the remote's state before following events.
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
  },
): Promise<Outcome> {
  const settled = async (): Promise<Outcome | undefined> => {
    const pending = await pendingNow(remote, sessionID)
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
            const pending = await pendingNow(remote, sessionID)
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

/** Answers a pending permission or form from the text the user typed in the local child session. */
export async function answerPending(
  remote: RemoteApi,
  sessionID: string,
  pending: Pending,
  reply: string,
): Promise<string> {
  const trimmed = reply.trim()
  if (pending.kind === 'permission') {
    const word = trimmed.split(/\s+/)[0]?.toLowerCase() ?? ''
    if (['allow', 'yes', 'y', 'ok', 'once'].includes(word)) {
      await remote.permission.reply({
        sessionID,
        requestID: pending.id,
        decision: 'once',
      })
      return 'allowed once'
    }
    if (word === 'always') {
      await remote.permission.reply({
        sessionID,
        requestID: pending.id,
        decision: 'always',
      })
      return 'allowed always'
    }
    const reason = ['deny', 'no', 'n', 'reject'].includes(word)
      ? trimmed.slice(word.length).trim()
      : trimmed
    await remote.permission.reply({
      sessionID,
      requestID: pending.id,
      decision: 'reject',
      ...(reason ? { message: reason } : {}),
    })
    return reason ? `denied: ${reason}` : 'denied'
  }
  if (pending.field) {
    await remote.session.form.reply({
      sessionID,
      formID: pending.id,
      answer: { [pending.field]: trimmed },
    })
    return 'answered'
  }
  await remote.session.form.cancel({
    sessionID,
    formID: pending.id,
    message: `Answered in chat: ${trimmed}`,
  })
  return 'answered in chat'
}
