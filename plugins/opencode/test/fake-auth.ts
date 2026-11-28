// A fake of the control plane's five sign-in endpoints (docs/cloud-auth.md), with boat's screen folded in:
// /auth/boat/start, /auth/boat/callback, /auth/token, /auth/revoke and /auth/boat/disconnect.
import { createHash, randomBytes } from 'node:crypto'
import { type IncomingMessage, type Server, type ServerResponse, createServer } from 'node:http'

export interface FakeAuth {
  readonly url: string
  /** What boat's screen does: approve, cancel or untick a scope. */
  answer: 'approve' | 'access_denied' | 'insufficient_scope'
  readonly keys: Set<string>
  readonly revoked: string[]
  disconnects: number
  close(): Promise<void>
}

function base64url(bytes: Buffer): string {
  return bytes.toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

async function body(req: IncomingMessage): Promise<string> {
  const chunks: Buffer[] = []
  for await (const chunk of req) chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(String(chunk)))
  return Buffer.concat(chunks).toString('utf8')
}

export async function startFakeAuth(): Promise<FakeAuth> {
  const pending = new Map<string, { redirect: string; state: string; challenge: string }>()
  const codes = new Map<string, { redirect: string; challenge: string }>()
  const fake: { answer: FakeAuth['answer']; disconnects: number } = { answer: 'approve', disconnects: 0 }
  const keys = new Set<string>()
  const revoked: string[] = []

  const json = (res: ServerResponse, status: number, value: unknown) => res.writeHead(status, { 'content-type': 'application/json' }).end(JSON.stringify(value))

  const server: Server = createServer((req, res) => {
    void (async () => {
      const url = new URL(req.url ?? '/', 'http://127.0.0.1')
      if (url.pathname === '/auth/boat/start' && req.method === 'GET') {
        const redirect = url.searchParams.get('redirect_uri') ?? ''
        if (!/^http:\/\/(127\.0\.0\.1|localhost)(:\d+)?\//.test(redirect)) return json(res, 400, { error: 'invalid redirect_uri' })
        if (url.searchParams.get('code_challenge_method') !== 'S256' || !url.searchParams.get('code_challenge')) {
          res.writeHead(302, { location: `${redirect}?error=invalid_request&state=${url.searchParams.get('state') ?? ''}` }).end()
          return
        }
        const id = base64url(randomBytes(8))
        pending.set(id, { redirect, state: url.searchParams.get('state') ?? '', challenge: url.searchParams.get('code_challenge') ?? '' })
        // boat's screen, answered at once.
        res.writeHead(302, { location: `/auth/boat/callback?pending=${id}`, 'set-cookie': `farstar_signin=${id}; Path=/auth; HttpOnly` }).end()
        return
      }
      if (url.pathname === '/auth/boat/callback' && req.method === 'GET') {
        const p = pending.get(url.searchParams.get('pending') ?? '')
        if (!p) return json(res, 400, { error: 'unknown sign-in' })
        const back = new URL(p.redirect)
        back.searchParams.set('state', p.state)
        if (fake.answer !== 'approve') back.searchParams.set('error', fake.answer)
        else {
          const code = base64url(randomBytes(16))
          codes.set(code, { redirect: p.redirect, challenge: p.challenge })
          back.searchParams.set('code', code)
        }
        res.writeHead(302, { location: back.toString() }).end()
        return
      }
      if (url.pathname === '/auth/token' && req.method === 'POST') {
        const form = new URLSearchParams(await body(req))
        const code = form.get('code') ?? ''
        const entry = codes.get(code)
        codes.delete(code)
        const verifier = form.get('code_verifier') ?? ''
        const challenge = base64url(createHash('sha256').update(verifier).digest())
        if (form.get('grant_type') !== 'authorization_code' || !entry || entry.redirect !== form.get('redirect_uri') || entry.challenge !== challenge)
          return json(res, 400, { error: 'invalid_grant', error_description: 'the code is not valid' })
        const key = `fsk_${base64url(randomBytes(12))}`
        keys.add(key)
        return json(res, 200, { api_key: key, token_type: 'Bearer', tenant_id: 'tnt_fake', display_name: 'Octo Cat' })
      }
      const bearer = (req.headers.authorization ?? '').replace(/^Bearer /, '')
      if (url.pathname === '/auth/revoke' && req.method === 'POST') {
        if (!keys.delete(bearer)) return json(res, 401, { error: 'unauthenticated' })
        revoked.push(bearer)
        return json(res, 200, {})
      }
      if (url.pathname === '/auth/boat/disconnect' && req.method === 'POST') {
        if (!keys.has(bearer)) return json(res, 401, { error: 'unauthenticated' })
        fake.disconnects++
        keys.clear()
        return json(res, 200, {})
      }
      json(res, 404, { error: 'not found' })
    })().catch((error: unknown) => json(res, 500, { error: String(error) }))
  })
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()))
  const address = server.address()
  const port = typeof address === 'object' && address !== null ? address.port : 0
  return {
    url: `http://127.0.0.1:${port}`,
    get answer() {
      return fake.answer
    },
    set answer(value) {
      fake.answer = value
    },
    keys,
    revoked,
    get disconnects() {
      return fake.disconnects
    },
    set disconnects(value) {
      fake.disconnects = value
    },
    close: () =>
      new Promise<void>((resolve) => {
        server.closeAllConnections()
        server.close(() => resolve())
      }),
  }
}
