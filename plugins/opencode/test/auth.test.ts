import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { revokeKey, startBoatSignIn } from '../src/auth.ts'
import { type FakeAuth, startFakeAuth } from './fake-auth.ts'

let auth: FakeAuth

beforeEach(async () => {
  auth = await startFakeAuth()
})
afterEach(() => auth.close())

/** Stands in for the browser: follows the redirects from the start URL to the plugin's loopback callback. */
async function browse(url: string): Promise<{ status: number; text: string }> {
  const res = await fetch(url, { redirect: 'follow' })
  return { status: res.status, text: await res.text() }
}

describe('sign in with boat', () => {
  it('runs the loopback PKCE flow and returns the Farstar API key', async () => {
    const flow = await startBoatSignIn({ apiUrl: `${auth.url}/` })
    const start = new URL(flow.url)
    expect(start.pathname).toBe('/auth/boat/start')
    expect(start.searchParams.get('redirect_uri')).toBe(flow.redirectUri)
    expect(flow.redirectUri).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/callback$/)
    expect(start.searchParams.get('code_challenge_method')).toBe('S256')
    const page = await browse(flow.url)
    expect(page.status).toBe(200)
    expect(page.text).toContain('Signed in to Farstar')
    const signed = await flow.done
    expect(signed.apiKey).toMatch(/^fsk_/)
    expect(signed.displayName).toBe('Octo Cat')
    expect(auth.keys.has(signed.apiKey)).toBe(true)

    await revokeKey(auth.url, signed.apiKey)
    expect(auth.revoked).toEqual([signed.apiKey])
  })

  it('says plainly when the user cancelled on boat', async () => {
    auth.answer = 'access_denied'
    const flow = await startBoatSignIn({ apiUrl: auth.url })
    const page = await browse(flow.url)
    expect(page.status).toBe(400)
    await expect(flow.done).rejects.toThrow('cancelled on boat')
  })

  it('names the missing-scope case', async () => {
    auth.answer = 'insufficient_scope'
    const flow = await startBoatSignIn({ apiUrl: auth.url })
    await browse(flow.url)
    await expect(flow.done).rejects.toThrow('every permission')
  })

  it('ignores a callback with another state and accepts a pasted redirect', async () => {
    const flow = await startBoatSignIn({ apiUrl: auth.url })
    const forged = await fetch(`${flow.redirectUri}?code=x&state=forged`)
    expect(forged.status).toBe(400)
    // The browser could not reach this machine: the user pastes where it ended up instead.
    const res = await fetch(flow.url, { redirect: 'manual' })
    const callback = await fetch(new URL(res.headers.get('location') ?? '', auth.url), { redirect: 'manual' })
    const redirect = callback.headers.get('location') ?? ''
    expect(redirect.startsWith(flow.redirectUri)).toBe(true)
    await flow.submit(redirect)
    expect((await flow.done).apiKey).toMatch(/^fsk_/)
  })

  it('times out', async () => {
    const flow = await startBoatSignIn({ apiUrl: auth.url, timeoutMs: 50 })
    await expect(flow.done).rejects.toThrow('timed out')
  })
})
