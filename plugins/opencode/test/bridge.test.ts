import { afterEach, describe, expect, it } from 'vitest'

import { type Bridge, type BridgeTurn, startBridge } from '../src/bridge.ts'

let bridge: Bridge | undefined
afterEach(async () => {
  await bridge?.stop()
  bridge = undefined
})

const SECRET = 's3cret'

function call(url: string, body: unknown, headers: { [k: string]: string } = {}, signal?: AbortSignal) {
  return fetch(`${url}/chat/completions`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', authorization: `Bearer ${SECRET}`, 'x-farstar-session': 'ses_child', ...headers },
    body: JSON.stringify(body),
    ...(signal ? { signal } : {}),
  })
}

/** The text an OpenAI-compatible client assembles from the stream. */
async function streamedText(res: Response): Promise<string> {
  let out = ''
  for (const line of (await res.text()).split('\n')) {
    if (!line.startsWith('data: ') || line === 'data: [DONE]') continue
    const chunk: unknown = JSON.parse(line.slice(6))
    const choices: unknown = typeof chunk === 'object' && chunk !== null ? Reflect.get(chunk, 'choices') : undefined
    if (!Array.isArray(choices)) continue
    for (const choice of choices) {
      const delta: unknown = Reflect.get(choice, 'delta')
      const content: unknown = typeof delta === 'object' && delta !== null ? Reflect.get(delta, 'content') : undefined
      if (typeof content === 'string') out += content
    }
  }
  return out
}

describe('bridge', () => {
  it('turns a streamed model call into a sandbox turn', async () => {
    const turns: BridgeTurn[] = []
    bridge = await startBridge({
      secret: SECRET,
      log: () => {},
      handle: async (turn) => {
        turns.push(turn)
        turn.emit('- working\n')
        return 'final answer'
      },
    })
    const res = await call(bridge.url, {
      stream: true,
      messages: [
        { role: 'system', content: 'sys' },
        { role: 'user', content: 'first' },
        { role: 'assistant', content: 'ok' },
        { role: 'user', content: [{ type: 'text', text: 'second' }] },
      ],
    })
    expect(res.headers.get('content-type')).toContain('text/event-stream')
    expect(await streamedText(res)).toBe('- working\nfinal answer')
    expect(turns).toHaveLength(1)
    expect(turns[0]).toMatchObject({ sessionID: 'ses_child', kind: 'primary', text: 'second', userCount: 2 })
  })

  it('answers auxiliary calls without a sandbox and refuses other callers', async () => {
    let handled = 0
    bridge = await startBridge({ secret: SECRET, log: () => {}, handle: async () => `${++handled}` })
    const aux = await call(bridge.url, { messages: [{ role: 'user', content: 'title please' }] }, { 'x-farstar-kind': 'title' })
    expect(JSON.stringify(await aux.json())).toContain('Only the cloud agent')
    const stranger = await fetch(`${bridge.url}/chat/completions`, { method: 'POST', body: '{}' })
    expect(stranger.status).toBe(401)
    expect(handled).toBe(0)
  })

  it('reports a handler failure as text and aborts the turn when the call is dropped', async () => {
    let aborted = false
    bridge = await startBridge({
      secret: SECRET,
      log: () => {},
      handle: async (turn) => {
        if (turn.text === 'fail') throw new Error('boom')
        await new Promise<void>((resolve) => turn.signal.addEventListener('abort', () => resolve(), { once: true }))
        aborted = true
        return ''
      },
    })
    expect(await streamedText(await call(bridge.url, { stream: true, messages: [{ role: 'user', content: 'fail' }] }))).toContain('Farstar: boom')
    const abort = new AbortController()
    const pending = call(bridge.url, { stream: true, messages: [{ role: 'user', content: 'wait' }] }, {}, abort.signal)
    const res = await pending
    const reader = res.body?.getReader()
    await reader?.read()
    abort.abort()
    await new Promise((resolve) => setTimeout(resolve, 100))
    expect(aborted).toBe(true)
  })
})
