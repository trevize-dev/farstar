import { createServer } from 'node:http'

import { describe, expect, it } from 'vitest'

import {
  type RemoteApi,
  type RemoteEventType,
  type RemoteMessage,
  awaitOutcome,
  lastAnswer,
  pairToken,
  newMessageID,
  promptOnce,
} from '../src/remote.ts'

type Permission = { id: string; action: string; resources: string[]; message?: string }

/** A scripted remote opencode server: a message list, pending permissions and a controllable event stream. */
class FakeRemote implements RemoteApi {
  messages: RemoteMessage[] = []
  permissions: Permission[] = []
  active = new Set<string>()
  prompts: { id: string; text: string }[] = []
  replies: { requestID: string; decision: string; message?: string }[] = []
  interrupts = 0
  subscriptions = 0
  #listeners = new Set<(event: { type: string; data?: unknown }) => void>()
  #closers = new Set<() => void>()
  /** Called when a prompt arrives; the default does nothing (the test drives the turn). */
  onPrompt: (id: string, text: string) => void = () => {}

  session = {
    prompt: async (input: { sessionID: string; id: string; text: string }) => {
      this.prompts.push({ id: input.id, text: input.text })
      if (!this.messages.some((m) => m.id === input.id)) this.messages.push({ id: input.id, type: 'user' })
      this.active.add(input.sessionID)
      this.onPrompt(input.id, input.text)
      return {}
    },
    active: async () => Object.fromEntries([...this.active].map((id) => [id, { type: 'running' }])),
    interrupt: async () => {
      this.interrupts++
      return {}
    },
    form: {
      list: async (_input: { sessionID: string }): Promise<{ id: string; title: string; fields: unknown }[]> => [],
    },
  }

  message = {
    list: async () => ({ data: [...this.messages].reverse() }),
  }

  permission = {
    list: async () => [...this.permissions],
    reply: async (input: { requestID: string; decision: 'once' | 'always' | 'reject'; message?: string }) => {
      this.replies.push({ requestID: input.requestID, decision: input.decision, ...(input.message ? { message: input.message } : {}) })
      this.permissions = this.permissions.filter((p) => p.id !== input.requestID)
    },
  }

  event = {
    subscribe: (options: { types: ReadonlyArray<RemoteEventType>; signal: AbortSignal }): AsyncIterable<{ type: string }> => {
      this.subscriptions++
      const queue: { type: string; data?: unknown }[] = [{ type: 'server.connected' }]
      let wake: (() => void) | undefined
      let closed = false
      const push = (event: { type: string; data?: unknown }) => {
        queue.push(event)
        wake?.()
      }
      const close = () => {
        closed = true
        wake?.()
      }
      this.#listeners.add(push)
      this.#closers.add(close)
      options.signal.addEventListener('abort', close, { once: true })
      const listeners = this.#listeners
      const closers = this.#closers
      return {
        async *[Symbol.asyncIterator]() {
          try {
            for (;;) {
              const next = queue.shift()
              if (next) {
                yield next
                continue
              }
              if (closed) return
              await new Promise<void>((resolve) => {
                wake = resolve
              })
              wake = undefined
            }
          } finally {
            listeners.delete(push)
            closers.delete(close)
          }
        },
      }
    },
  }

  emit(type: string, data: unknown) {
    for (const listener of this.#listeners) listener({ type, data })
  }

  /** Drops every open event stream, as a broken connection would. */
  drop() {
    for (const close of this.#closers) close()
  }

  finish(sessionID: string, text: string) {
    this.messages.push({ id: newMessageID(), type: 'assistant', content: [{ type: 'text', text }], time: { created: Date.now(), completed: Date.now() }, finish: 'stop' })
    this.active.delete(sessionID)
    this.emit('session.idle', { sessionID })
  }
}

const tick = () => new Promise((resolve) => setTimeout(resolve, 20))

describe('newMessageID', () => {
  it('has opencode format and sorts by time', () => {
    const a = newMessageID(1_000_000)
    const b = newMessageID(2_000_000)
    expect(a).toMatch(/^msg_[0-9a-f]{12}[0-9A-Za-z]{14}$/)
    expect(a < b).toBe(true)
  })
})

describe('promptOnce', () => {
  it('never sends the same turn twice', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    expect(await promptOnce(remote, 'ses_1', id, 'do it')).toBe('sent')
    expect(await promptOnce(remote, 'ses_1', id, 'do it')).toBe('already')
    expect(remote.prompts).toHaveLength(1)
  })
})

describe('awaitOutcome', () => {
  it('returns the reply that follows the prompt', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    const lines: string[] = []
    const outcome = awaitOutcome(remote, 'ses_1', id, { emit: (l) => lines.push(l), settleMs: 10 })
    await tick()
    remote.emit('session.tool.input.started', { sessionID: 'ses_1', name: 'bash' })
    remote.emit('session.idle', { sessionID: 'other' })
    remote.finish('ses_1', 'all done')
    expect(await outcome).toEqual({ kind: 'done', text: 'all done' })
    expect(lines).toEqual(['- bash\n'])
  })

  it('finds a turn that finished while nobody was listening (a retry after a dropped call)', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    remote.finish('ses_1', 'finished earlier')
    expect(await awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })).toEqual({ kind: 'done', text: 'finished earlier' })
  })

  it('follows a new event stream after the old one drops', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    const outcome = awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })
    await tick()
    remote.drop()
    await new Promise((resolve) => setTimeout(resolve, 400))
    expect(remote.subscriptions).toBeGreaterThanOrEqual(2)
    remote.finish('ses_1', 'after reconnect')
    expect(await outcome).toEqual({ kind: 'done', text: 'after reconnect' })
  })

  it('stops for a permission prompt without answering it, and goes on once the user answered in the session', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    const first = awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })
    await tick()
    remote.permissions.push({ id: 'per_1', action: 'bash', resources: ['rm -rf build'] })
    remote.emit('permission.asked', { sessionID: 'ses_1', id: 'per_1' })
    const outcome = await first
    expect(outcome.kind).toBe('input')
    if (outcome.kind !== 'input') return
    expect(outcome.pending.text).toBe('a permission prompt: bash rm -rf build')
    expect(remote.replies).toEqual([])
    // Following again with the reported prompt skipped waits for the remote, while the prompt is still open.
    const second = awaitOutcome(remote, 'ses_1', id, { settleMs: 10, skip: new Set([outcome.pending.id]) })
    await tick()
    remote.permissions = []
    remote.finish('ses_1', 'did it after the user allowed it')
    expect(await second).toEqual({ kind: 'done', text: 'did it after the user allowed it' })
  })

  it('describes a question by its title and fields', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    remote.session.form.list = async () => [{ id: 'frm_1', title: 'Which database?', fields: [{ key: 'db', label: 'Database' }] }]
    expect(await awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })).toEqual({
      kind: 'input',
      pending: { kind: 'question', id: 'frm_1', text: 'a question: Which database? (Database)' },
    })
  })

  it('reports a failed turn', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    const outcome = awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })
    await tick()
    remote.active.delete('ses_1')
    remote.emit('session.execution.failed', { sessionID: 'ses_1', error: { name: 'ProviderError', data: { message: 'model denied' } } })
    expect(await outcome).toEqual({ kind: 'failed', text: 'model denied' })
  })

  it('gives up when the caller aborts', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    const abort = new AbortController()
    const outcome = awaitOutcome(remote, 'ses_1', id, { signal: abort.signal, settleMs: 10 })
    await tick()
    abort.abort(new Error('dropped'))
    await expect(outcome).rejects.toThrow()
    expect(remote.interrupts).toBe(0)
  })
})

describe('the turn end marker', () => {
  it('reports a remote turn that failed before any answer (opencode writes an idle message with the error)', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    remote.messages.push({ id: newMessageID(), type: 'idle', outcome: 'failed', error: { type: 'provider.no-route', message: 'Model unavailable: anthropic/x' } })
    remote.active.delete('ses_1')
    expect(await awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })).toEqual({ kind: 'failed', text: 'Model unavailable: anthropic/x' })
  })

  it('ends a turn that went idle without an answer', async () => {
    const remote = new FakeRemote()
    const id = newMessageID()
    await promptOnce(remote, 'ses_1', id, 'task')
    remote.messages.push({ id: newMessageID(), type: 'idle', outcome: 'succeeded' })
    remote.active.delete('ses_1')
    expect(await awaitOutcome(remote, 'ses_1', id, { settleMs: 10 })).toEqual({ kind: 'done', text: '(the sandbox agent stopped without a reply)' })
  })
})

describe('lastAnswer', () => {
  it('is the newest assistant text, also after the user continued in the session', async () => {
    const remote = new FakeRemote()
    await promptOnce(remote, 'ses_1', newMessageID(), 'task')
    remote.finish('ses_1', 'first answer')
    await promptOnce(remote, 'ses_1', newMessageID(), 'and now this')
    remote.finish('ses_1', 'second answer')
    expect(await lastAnswer(remote, 'ses_1')).toBe('second answer')
  })
})

describe('pairToken', () => {
  it('turns a one-time pairing code into a session token, with the server password only on the first call', async () => {
    const seen: { path: string; auth: string; accept: string }[] = []
    const server = createServer((req, res) => {
      const path = new URL(req.url ?? '/', 'http://x').pathname
      seen.push({ path: `${req.method} ${path}`, auth: req.headers.authorization ?? '', accept: req.headers.accept ?? '' })
      res.setHeader('content-type', 'application/json')
      if (path === '/api/pair') res.end(JSON.stringify({ code: 'abc', expires_in: 300 }))
      else if (path === '/auth/connect/abc') res.end(JSON.stringify({ token: 'tok_1' }))
      else {
        res.statusCode = 404
        res.end('{}')
      }
    })
    await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()))
    const address = server.address()
    const port = typeof address === 'object' && address !== null ? address.port : 0
    try {
      expect(await pairToken(`http://127.0.0.1:${port}`, 'pw')).toBe('tok_1')
      expect(seen[0]).toEqual({ path: 'POST /api/pair', auth: `Basic ${Buffer.from('opencode:pw').toString('base64')}`, accept: expect.any(String) })
      expect(seen[1]).toMatchObject({ path: 'GET /auth/connect/abc', auth: '', accept: 'application/json' })
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()))
    }
  })
})
