import { type Server, createServer as createHttpServer } from 'node:http'
import { type Socket, connect } from 'node:net'

import { afterEach, describe, expect, it } from 'vitest'

import { startForward } from '../src/forward.ts'

const closers: (() => Promise<void>)[] = []
afterEach(async () => {
  for (const close of closers.splice(0)) await close()
})

async function listen(server: Server): Promise<number> {
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()))
  closers.push(
    () =>
      new Promise<void>((resolve) => {
        server.closeAllConnections()
        server.close(() => resolve())
      }),
  )
  const address = server.address()
  return typeof address === 'object' && address !== null ? address.port : 0
}

/** A relay that upgrades `dial` requests to raw TCP and connects them to `target`. */
async function fakeRelay(target: number, seen: { path: string; auth: string }[]): Promise<number> {
  const relay = createHttpServer((_req, res) => res.writeHead(404).end())
  relay.on('upgrade', (req, socket: Socket, head: Buffer) => {
    seen.push({ path: req.url ?? '', auth: req.headers.authorization ?? '' })
    if (req.headers.authorization !== 'Bearer good' || req.headers.upgrade !== 'farstar-tcp') {
      socket.end('HTTP/1.1 401 Unauthorized\r\ncontent-length: 21\r\n\r\n{"error":"bad token"}')
      return
    }
    const upstream = connect(target, '127.0.0.1', () => {
      socket.write('HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: farstar-tcp\r\n\r\n')
      if (head.length) upstream.write(head)
      socket.pipe(upstream)
      upstream.pipe(socket)
    })
    upstream.on('error', () => socket.destroy())
    socket.on('error', () => upstream.destroy())
  })
  return listen(relay)
}

describe('port forward over the relay', () => {
  it('reaches an HTTP server in the "sandbox" with the sandbox token', async () => {
    const app = createHttpServer((req, res) => res.writeHead(200, { 'content-type': 'text/plain' }).end(`hello ${req.headers.authorization ?? ''}`))
    const appPort = await listen(app)
    const seen: { path: string; auth: string }[] = []
    const relayPort = await fakeRelay(appPort, seen)
    const forward = await startForward({ relayUrl: `http://127.0.0.1:${relayPort}`, sandboxId: 'sbx123', port: 4096, token: async () => 'good' })
    closers.push(() => forward.close())
    const res = await fetch(`${forward.url}/api/info`, { headers: { authorization: 'Basic b3BlbmNvZGU6cHc=' } })
    expect(await res.text()).toBe('hello Basic b3BlbmNvZGU6cHc=')
    expect(seen[0]).toEqual({ path: '/v1/sandboxes/sbx123/agent/v1/dial?port=4096', auth: 'Bearer good' })
  })

  it('closes the local connection when the relay refuses', async () => {
    const appPort = await listen(createHttpServer((_q, r) => r.end('x')))
    const relayPort = await fakeRelay(appPort, [])
    const logs: string[] = []
    const forward = await startForward({
      relayUrl: `http://127.0.0.1:${relayPort}`,
      sandboxId: 'sbx123',
      port: 4096,
      token: async () => 'bad',
      log: (...parts) => logs.push(parts.join(' ')),
    })
    closers.push(() => forward.close())
    await expect(fetch(`${forward.url}/`)).rejects.toThrow()
    expect(logs.join('\n')).toContain('401')
  })
})
