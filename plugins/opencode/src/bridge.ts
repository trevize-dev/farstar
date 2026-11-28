// The bridge: an OpenAI-compatible endpoint on 127.0.0.1 that is the only "model" of the `farstar` provider, which
// the `cloud` subagent uses. Every model call of a `cloud` child session lands here and becomes a turn of the remote
// opencode session in the sandbox; the remote's final text streams back as the child's answer. opencode thinks it
// talks to a chat model, so the bridge has to be robust to what opencode does with models: retries after a dropped
// stream, aborted calls, and auxiliary calls (titles, compaction), which never reach a sandbox.
import {
  type IncomingMessage,
  type ServerResponse,
  createServer,
} from 'node:http'

export interface BridgeTurn {
  /** Local child session that made the call (the `x-farstar-session` header, set by an http.request hook). */
  readonly sessionID: string
  /** `primary` for an agent turn; anything else is answered without a sandbox. */
  readonly kind: string
  /** The latest user message in the child. */
  readonly text: string
  /** Number of user messages in the request. */
  readonly userCount: number
  /** Aborted when opencode drops the call (an interrupt or a dropped stream; the handler cannot tell which). */
  readonly signal: AbortSignal
  /** Streams interim text into the child's answer. */
  readonly emit: (text: string) => void
}

export interface Bridge {
  readonly url: string
  stop(): Promise<void>
}

type ChatMessage = { readonly role: string; readonly content: unknown }

function chatMessages(value: unknown): ChatMessage[] | undefined {
  if (
    typeof value !== 'object' ||
    value === null ||
    !('messages' in value) ||
    !Array.isArray(value.messages)
  )
    return undefined
  const out: ChatMessage[] = []
  for (const message of value.messages) {
    if (
      typeof message === 'object' &&
      message !== null &&
      'role' in message &&
      typeof message.role === 'string'
    )
      out.push({
        role: message.role,
        content: 'content' in message ? message.content : '',
      })
  }
  return out
}

function wantsStream(value: unknown): boolean {
  return (
    typeof value === 'object' &&
    value !== null &&
    'stream' in value &&
    value.stream === true
  )
}

export function textOf(content: unknown): string {
  if (typeof content === 'string') return content
  if (!Array.isArray(content)) return ''
  return content
    .map((part: unknown) =>
      typeof part === 'object' &&
      part !== null &&
      'text' in part &&
      typeof part.text === 'string'
        ? part.text
        : '',
    )
    .join('')
}

async function readBody(req: IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = []
  for await (const chunk of req)
    chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(String(chunk)))
  try {
    const parsed: unknown = JSON.parse(Buffer.concat(chunks).toString('utf8'))
    return parsed
  } catch {
    return undefined
  }
}

const KEEPALIVE_MS = 15_000

export async function startBridge(options: {
  handle: (turn: BridgeTurn) => Promise<string>
  log: (...parts: unknown[]) => void
  /** Required in the `authorization` header, so other local processes cannot drive sandboxes through the bridge. */
  secret: string
}): Promise<Bridge> {
  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    void serve(req, res).catch((error: unknown) => {
      options.log('bridge error', String(error))
      if (!res.headersSent) res.writeHead(500).end('bridge error')
      else res.end()
    })
  })
  server.requestTimeout = 0
  server.headersTimeout = 60_000
  server.keepAliveTimeout = 5_000

  async function serve(req: IncomingMessage, res: ServerResponse) {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1')
    if (req.headers.authorization !== `Bearer ${options.secret}`) {
      res
        .writeHead(401, { 'content-type': 'application/json' })
        .end('{"error":{"message":"unauthorized"}}')
      return
    }
    if (url.pathname.endsWith('/models')) {
      res
        .writeHead(200, { 'content-type': 'application/json' })
        .end(
          JSON.stringify({
            object: 'list',
            data: [{ id: 'sandbox', object: 'model', owned_by: 'farstar' }],
          }),
        )
      return
    }
    if (!url.pathname.endsWith('/chat/completions')) {
      res.writeHead(404).end('not found')
      return
    }
    const body = await readBody(req)
    const messages = chatMessages(body)
    if (!messages) {
      res.writeHead(400).end('bad request')
      return
    }
    const users = messages.filter((m) => m.role === 'user')
    const sessionID = String(req.headers['x-farstar-session'] ?? '')
    const kind = String(req.headers['x-farstar-kind'] ?? 'primary')
    const text = textOf(users.at(-1)?.content)
    const abort = new AbortController()
    res.on('close', () => {
      if (!res.writableFinished)
        abort.abort(new Error('the model call was dropped'))
    })
    options.log('bridge call', {
      sessionID,
      kind,
      users: users.length,
      stream: wantsStream(body),
    })

    const id = `chatcmpl-${crypto.randomUUID()}`
    const created = Math.floor(Date.now() / 1000)
    const run = (emit: (t: string) => void) =>
      kind === 'primary' && sessionID
        ? options.handle({
            sessionID,
            kind,
            text,
            userCount: users.length,
            signal: abort.signal,
            emit,
          })
        : Promise.resolve('Only the cloud agent runs on a Farstar sandbox.')

    if (!wantsStream(body)) {
      let answer: string
      try {
        answer = await run(() => {})
      } catch (error) {
        answer = `Farstar: ${error instanceof Error ? error.message : String(error)}`
      }
      res.writeHead(200, { 'content-type': 'application/json' }).end(
        JSON.stringify({
          id,
          object: 'chat.completion',
          created,
          model: 'sandbox',
          choices: [
            {
              index: 0,
              message: { role: 'assistant', content: answer },
              finish_reason: 'stop',
            },
          ],
          usage: { prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 },
        }),
      )
      return
    }

    res.writeHead(200, {
      'content-type': 'text/event-stream',
      'cache-control': 'no-cache',
      connection: 'keep-alive',
    })
    const send = (
      delta: { role?: string; content?: string },
      finish: string | null,
    ) => {
      if (res.writableEnded) return
      res.write(
        `data: ${JSON.stringify({ id, object: 'chat.completion.chunk', created, model: 'sandbox', choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`,
      )
    }
    send({ role: 'assistant' }, null)
    // SSE comments keep idle connections and proxies from closing a long sandbox turn.
    const keepalive = setInterval(() => {
      if (!res.writableEnded) res.write(': keepalive\n\n')
    }, KEEPALIVE_MS)
    try {
      const answer = await run((t) => send({ content: t }, null))
      send({ content: answer }, null)
    } catch (error) {
      if (abort.signal.aborted) return
      send(
        {
          content: `\n\nFarstar: ${error instanceof Error ? error.message : String(error)}`,
        },
        null,
      )
    } finally {
      clearInterval(keepalive)
    }
    send({}, 'stop')
    res.write(
      `data: ${JSON.stringify({ id, object: 'chat.completion.chunk', created, model: 'sandbox', choices: [], usage: { prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 } })}\n\n`,
    )
    res.end('data: [DONE]\n\n')
  }

  await new Promise<void>((resolve, reject) => {
    server.once('error', reject)
    server.listen(0, '127.0.0.1', () => resolve())
  })
  const address = server.address()
  const port =
    typeof address === 'object' && address !== null ? address.port : 0
  return {
    url: `http://127.0.0.1:${port}/v1`,
    stop: () =>
      new Promise<void>((resolve) => {
        server.closeAllConnections()
        server.close(() => resolve())
      }),
  }
}
