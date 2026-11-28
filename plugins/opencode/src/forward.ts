// A local port that reaches a port inside the sandbox, the mechanism of `farstar forward`: every TCP connection to
// 127.0.0.1:<local> becomes one relay request `GET /v1/sandboxes/<id>/agent/v1/dial?port=N` upgraded to the raw
// `farstar-tcp` protocol, and the bytes are piped both ways. opencode's server in the sandbox listens on 127.0.0.1,
// so this is how the plugin, the TUI and Desktop reach it.
import {
  type Server,
  type Socket,
  connect as netConnect,
  createServer,
} from 'node:net'
import { connect as tlsConnect } from 'node:tls'

export interface Forward {
  /** `http://127.0.0.1:<port>`. */
  readonly url: string
  readonly port: number
  close(): Promise<void>
}

export interface ForwardOptions {
  readonly relayUrl: string
  readonly sandboxId: string
  /** Port inside the sandbox. */
  readonly port: number
  /** Returns a sandbox token with the ports scope that is valid now. */
  readonly token: () => Promise<string>
  /** Local port; 0 picks a free one. */
  readonly localPort?: number
  readonly log?: (...parts: unknown[]) => void
}

const UPGRADE = 'farstar-tcp'
const MAX_HEADER = 64 * 1024

/** Opens one upgraded byte stream to `port` in the sandbox. */
export function dial(
  options: Omit<ForwardOptions, 'localPort'>,
  token: string,
): Promise<Socket> {
  const relay = new URL(options.relayUrl)
  const secure = relay.protocol === 'https:'
  const host = relay.hostname
  const port = Number(relay.port || (secure ? 443 : 80))
  const base = relay.pathname.replace(/\/+$/, '')
  const path = `${base}/v1/sandboxes/${encodeURIComponent(options.sandboxId)}/agent/v1/dial?port=${options.port}`
  return new Promise((resolve, reject) => {
    const socket: Socket = secure
      ? tlsConnect({ host, port, servername: host })
      : netConnect({ host, port })
    let buffered = Buffer.alloc(0)
    const fail = (error: Error) => {
      socket.destroy()
      reject(error)
    }
    const onData = (chunk: Buffer) => {
      buffered = Buffer.concat([buffered, chunk])
      const end = buffered.indexOf('\r\n\r\n')
      if (end < 0) {
        if (buffered.length > MAX_HEADER)
          fail(new Error('the relay sent an oversized response'))
        return
      }
      socket.off('data', onData)
      socket.off('error', fail)
      const head = buffered.subarray(0, end).toString('latin1')
      const rest = buffered.subarray(end + 4)
      const status = Number(/^HTTP\/1\.[01] (\d{3})/.exec(head)?.[1] ?? 0)
      if (status !== 101) {
        const body = rest.toString('utf8').trim().slice(0, 300)
        fail(
          new Error(
            `the relay refused the port connection (${status || 'no status'}${body ? `: ${body}` : ''})`,
          ),
        )
        return
      }
      if (rest.length > 0) socket.unshift(rest)
      resolve(socket)
    }
    socket.on('data', onData)
    socket.once('error', fail)
    socket.once(secure ? 'secureConnect' : 'connect', () => {
      socket.write(
        `GET ${path} HTTP/1.1\r\nHost: ${relay.host}\r\nAuthorization: Bearer ${token}\r\nConnection: Upgrade\r\nUpgrade: ${UPGRADE}\r\nUser-Agent: opencode-farstar\r\n\r\n`,
      )
    })
  })
}

/** Listens on 127.0.0.1 and pipes every connection to the sandbox port. */
export async function startForward(options: ForwardOptions): Promise<Forward> {
  const sockets = new Set<Socket>()
  const server: Server = createServer((local) => {
    sockets.add(local)
    local.once('close', () => sockets.delete(local))
    local.pause()
    void (async () => {
      try {
        const remote = await dial(options, await options.token())
        sockets.add(remote)
        remote.once('close', () => {
          sockets.delete(remote)
          local.destroy()
        })
        local.once('close', () => remote.destroy())
        remote.on('error', () => local.destroy())
        local.on('error', () => remote.destroy())
        local.pipe(remote)
        remote.pipe(local)
        local.resume()
      } catch (error) {
        options.log?.('forward dial failed', String(error))
        local.destroy()
      }
    })()
  })
  await new Promise<void>((resolve, reject) => {
    server.once('error', reject)
    server.listen(options.localPort ?? 0, '127.0.0.1', () => resolve())
  })
  const address = server.address()
  const port =
    typeof address === 'object' && address !== null ? address.port : 0
  return {
    url: `http://127.0.0.1:${port}`,
    port,
    close: () =>
      new Promise<void>((resolve) => {
        for (const socket of sockets) socket.destroy()
        server.close(() => resolve())
      }),
  }
}
