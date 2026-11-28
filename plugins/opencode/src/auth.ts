// "Sign in with boat" for the Farstar integration, against the control plane's endpoints (docs/cloud-auth.md):
// a loopback redirect on 127.0.0.1, PKCE (S256) and a `state`, then `POST /auth/token` trades the single-use code for
// an ordinary Farstar API key. opencode stores that key as the integration's credential. The plugin never opens the
// browser itself: opencode's /connect shows the URL.
import { createHash, randomBytes } from 'node:crypto'
import {
  type IncomingMessage,
  type ServerResponse,
  createServer,
} from 'node:http'

export interface SignedIn {
  readonly apiKey: string
  readonly tenantId: string
  readonly displayName: string
}

export interface SignInFlow {
  /** Where the browser goes: `<api>/auth/boat/start?...`. */
  readonly url: string
  readonly redirectUri: string
  readonly done: Promise<SignedIn>
  /** Accepts a redirect URL the user pasted when the browser could not reach this machine. */
  submit(redirect: string): Promise<void>
  cancel(): void
}

function base64url(bytes: Buffer): string {
  return bytes
    .toString('base64')
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/, '')
}

const errorText: { [code: string]: string } = {
  access_denied: 'The sign-in was cancelled on boat.',
  insufficient_scope:
    'boat did not grant every permission Farstar needs. Sign in again and leave all scopes ticked.',
}

function page(res: ServerResponse, status: number, text: string) {
  res.writeHead(status, {
    'content-type': 'text/plain; charset=utf-8',
    'cache-control': 'no-store',
  })
  res.end(text)
}

/** Starts a sign-in. `done` settles with the API key, or rejects with a sentence for the user. */
export async function startBoatSignIn(options: {
  apiUrl: string
  fetch?: typeof fetch
  timeoutMs?: number
  log?: (...parts: unknown[]) => void
}): Promise<SignInFlow> {
  const doFetch = options.fetch ?? fetch
  const api = options.apiUrl.replace(/\/+$/, '')
  const verifier = base64url(randomBytes(32))
  const challenge = base64url(createHash('sha256').update(verifier).digest())
  const state = base64url(randomBytes(16))

  let settle:
    | { resolve: (value: SignedIn) => void; reject: (error: Error) => void }
    | undefined
  const done = new Promise<SignedIn>((resolve, reject) => {
    settle = { resolve, reject }
  })
  // Callers may attach late; an unobserved rejection must not crash the host.
  done.catch(() => {})
  let finished = false

  const exchange = async (
    params: URLSearchParams,
    redirectUri: string,
  ): Promise<void> => {
    if (params.get('state') !== state)
      throw new Error(
        'The sign-in answer does not belong to this sign-in (state mismatch). Start the sign-in again.',
      )
    const error = params.get('error')
    if (error)
      throw new Error(
        errorText[error] ??
          `boat sign-in failed: ${params.get('error_description') || error}`,
      )
    const code = params.get('code')
    if (!code)
      throw new Error(
        'The sign-in answer has no code. Start the sign-in again.',
      )
    const res = await doFetch(`${api}/auth/token`, {
      method: 'POST',
      headers: { 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({
        grant_type: 'authorization_code',
        code,
        code_verifier: verifier,
        redirect_uri: redirectUri,
      }).toString(),
    })
    const body: unknown = await res.json().catch(() => undefined)
    if (!res.ok || typeof body !== 'object' || body === null) {
      const description =
        typeof body === 'object' &&
        body !== null &&
        'error_description' in body &&
        typeof body.error_description === 'string'
          ? body.error_description
          : `HTTP ${res.status}`
      throw new Error(
        `Farstar refused the sign-in: ${description}. Start the sign-in again.`,
      )
    }
    const field = (name: string): string => {
      const value: unknown = name in body ? Reflect.get(body, name) : undefined
      return typeof value === 'string' ? value : ''
    }
    const apiKey = field('api_key')
    if (!apiKey.startsWith('fsk_'))
      throw new Error('Farstar answered the sign-in without an API key.')
    options.log?.('signed in', { tenant: field('tenant_id') })
    settle?.resolve({
      apiKey,
      tenantId: field('tenant_id'),
      displayName: field('display_name'),
    })
  }

  const finish = async (params: URLSearchParams, redirectUri: string) => {
    if (finished) throw new Error('This sign-in is already finished.')
    try {
      await exchange(params, redirectUri)
      finished = true
    } catch (error) {
      // A state mismatch is someone else's request; it does not end this sign-in.
      if (params.get('state') === state) {
        finished = true
        settle?.reject(
          error instanceof Error ? error : new Error(String(error)),
        )
      }
      throw error
    } finally {
      if (finished) close()
    }
  }

  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1')
    if (url.pathname !== '/callback' || req.method !== 'GET')
      return page(res, 404, 'not found')
    finish(url.searchParams, redirectUri).then(
      () =>
        page(
          res,
          200,
          'Signed in to Farstar. You can close this tab and go back to opencode.',
        ),
      (error: unknown) =>
        page(res, 400, error instanceof Error ? error.message : String(error)),
    )
  })
  await new Promise<void>((resolve, reject) => {
    server.once('error', reject)
    server.listen(0, '127.0.0.1', () => resolve())
  })
  const address = server.address()
  const port =
    typeof address === 'object' && address !== null ? address.port : 0
  const redirectUri = `http://127.0.0.1:${port}/callback`

  const timer = setTimeout(
    () => {
      if (finished) return
      finished = true
      settle?.reject(
        new Error('The sign-in timed out. Start it again from /connect.'),
      )
      close()
    },
    options.timeoutMs ?? 10 * 60_000,
  )
  function close() {
    clearTimeout(timer)
    // Stop accepting now; let the answer page reach the browser before dropping what is left.
    server.close()
    setTimeout(() => server.closeAllConnections(), 2_000).unref()
  }

  const start = new URL(`${api}/auth/boat/start`)
  start.searchParams.set('redirect_uri', redirectUri)
  start.searchParams.set('state', state)
  start.searchParams.set('code_challenge', challenge)
  start.searchParams.set('code_challenge_method', 'S256')
  return {
    url: start.toString(),
    redirectUri,
    done,
    submit: async (redirect: string) => {
      const pasted = new URL(redirect.trim())
      await finish(pasted.searchParams, redirectUri)
    },
    cancel: () => {
      if (finished) return
      finished = true
      settle?.reject(new Error('The sign-in was cancelled.'))
      close()
    },
  }
}

/** Deletes a sign-in API key on the server (`POST /auth/revoke`). */
export async function revokeKey(
  apiUrl: string,
  apiKey: string,
  doFetch: typeof fetch = fetch,
): Promise<void> {
  await doFetch(`${apiUrl.replace(/\/+$/, '')}/auth/revoke`, {
    method: 'POST',
    headers: { authorization: `Bearer ${apiKey}` },
  })
}
