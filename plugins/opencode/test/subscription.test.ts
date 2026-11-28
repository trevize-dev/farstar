import { describe, expect, it } from 'vitest'

import { consentKnown, consentTarget, narrowCredential, placeholderOf } from '../src/index.ts'
import {
  LOGIN_EXPIRED,
  SUBSCRIPTION,
  accessFromCredential,
  subscriptionFailure,
  looksLikeAuthFailure,
  providerEntry,
  subscriptionFromCredential,
} from '../src/providers.ts'
import { REMOTE_LOGIN_LABEL, type RemoteCredentialApi, ensureRemoteLogin, waitRemoteLogin } from '../src/remote.ts'
import { readRunRecord, subscriptionProviders } from '../src/runs.ts'

function entry(id: string) {
  const found = providerEntry(id)
  if (!found) throw new Error(`no provider ${id}`)
  return found
}

const API = 'https://api.farstar.example'
const HOUR = 3600_000

describe('ChatGPT subscription logins', () => {
  // What opencode 2.4.1 stores for "Codex browser": a JWT access token, a refresh token, the expiry, the account ID.
  const codex = {
    type: 'oauth',
    methodID: 'chatgpt-browser',
    access: 'eyJ.access.token',
    refresh: 'rt_secret_refresh',
    expires: Date.now() + HOUR,
    metadata: { accountID: 'acct-123', other: 'dropped' },
  }

  it('drops the refresh token where the credential is read', () => {
    const narrowed = narrowCredential(codex)
    expect(narrowed).toEqual({
      type: 'oauth',
      methodID: 'chatgpt-browser',
      access: 'eyJ.access.token',
      expires: codex.expires,
      metadata: { accountID: 'acct-123', other: 'dropped' },
    })
    expect(JSON.stringify(narrowed)).not.toContain('rt_secret_refresh')
  })

  it('uses an OpenAI ChatGPT login as the subscription, with only the metadata the sandbox needs', () => {
    const access = accessFromCredential(entry('openai'), narrowCredential(codex))
    expect(access).toEqual({
      kind: 'subscription',
      login: {
        method: { methodID: 'chatgpt-browser', label: 'Codex browser', host: 'chatgpt.com', metadata: ['accountID'] },
        access: 'eyJ.access.token',
        expires: codex.expires,
        metadata: { accountID: 'acct-123' },
      },
    })
  })

  it('knows the device-code and token-sharing logins and their hosts', () => {
    const headless = subscriptionFromCredential(narrowCredential({ ...codex, methodID: 'chatgpt-headless' }))
    expect(headless?.method.host).toBe('chatgpt.com')
    const sharing = subscriptionFromCredential(
      narrowCredential({ ...codex, methodID: 'chatgpt-token-sharing', metadata: { clientID: 'cli_1', scopes: ['openid', 'resource.invoke'] } }),
    )
    expect(sharing).toMatchObject({ method: { host: 'api.openai.com' }, metadata: { clientID: 'cli_1', scopes: ['openid', 'resource.invoke'] } })
  })

  it('keeps an OpenAI API key on the API-key path', () => {
    expect(accessFromCredential(entry('openai'), { type: 'key', key: ' sk-1 ' })).toEqual({ kind: 'key', key: 'sk-1' })
  })

  it('still refuses other subscription logins and external credentials, with the same message', () => {
    const claude = narrowCredential({ type: 'oauth', methodID: 'claude-pro', access: 'a', refresh: 'r', expires: 0 })
    expect(() => accessFromCredential(entry('anthropic'), claude)).toThrow(/subscription or account login.*API key/)
    expect(() => accessFromCredential(entry('openai'), { type: 'external' })).toThrow(/subscription or account login.*API key/)
    expect(() => accessFromCredential(entry('openrouter'), narrowCredential(codex))).toThrow(/subscription or account login/)
    // An OpenAI OAuth login that is not a ChatGPT login opencode uses for the subscription.
    expect(() => accessFromCredential(entry('openai'), narrowCredential({ ...codex, methodID: 'something-else' }))).toThrow(
      /subscription or account login/,
    )
  })

  it('fails with "sign in again" when the login is still expired after opencode tried to refresh it', () => {
    expect(() => accessFromCredential(entry('openai'), narrowCredential({ ...codex, expires: Date.now() - 1000 }))).toThrow(
      /expired and opencode could not refresh it.*Sign in again/,
    )
    // 0 means opencode recorded no expiry.
    expect(accessFromCredential(entry('openai'), narrowCredential({ ...codex, expires: 0 })).kind).toBe('subscription')
  })
})

describe('consent', () => {
  it('asks for the subscription apart from the OpenAI API key, saying what is shared', () => {
    const openai = entry('openai')
    const login = subscriptionFromCredential(narrowCredential({ type: 'oauth', methodID: 'chatgpt-browser', access: 'a', expires: 0 }))
    if (!login) throw new Error('no login')
    const sub = consentTarget(openai, { kind: 'subscription', login }, API)
    const key = consentTarget(openai, { kind: 'key', key: 'sk' }, API)
    expect(sub?.id).toBe('openai-subscription')
    expect(key?.id).toBe('openai')
    expect(sub?.action).not.toBe(key?.action)
    expect(sub?.question).toContain('current access token of your ChatGPT login')
    expect(sub?.question).toContain(`stored encrypted on the Farstar server at ${API}`)
    expect(sub?.question).toContain('only ever sent to chatgpt.com')
    expect(sub?.question).toContain('The refresh token never leaves this computer')
    expect(sub?.question).toContain("counts against your ChatGPT plan's usage limits")
    expect(sub?.denied).toContain('/farstar allow openai-subscription')
    expect(key?.question).toContain('OpenAI API key')
    expect(consentTarget(openai, { kind: 'free' }, API)).toBeUndefined()
  })

  it('accepts /farstar allow|deny for providers and the subscription only', () => {
    expect(consentKnown('openai-subscription')).toBe(true)
    expect(consentKnown('anthropic')).toBe(true)
    expect(consentKnown('nope')).toBe(false)
    expect(SUBSCRIPTION.secret).toBe('opencode-openai-subscription')
  })
})

describe('failures of subscription runs', () => {
  it('recognises the upstream refusing the token', () => {
    expect(looksLikeAuthFailure('Unauthorized: 401')).toBe(true)
    expect(looksLikeAuthFailure('Provided authentication token is expired. Please try signing in again.')).toBe(true)
    expect(looksLikeAuthFailure('Model unavailable')).toBe(false)
    expect(LOGIN_EXPIRED).toMatch(/Open opencode on your computer so the login refreshes, then retry\./)
  })

  it('says what to do when the token had expired, and when it was refused', () => {
    // The failure text opencode 2.4.1 reported for the fake upstream's 401 (ran it; the real API's wording is unknown).
    const failure = 'Provided authentication token is expired. Please try signing in again.'
    expect(subscriptionFailure({ failure, expired: true, fresh: false })).toBe(`${LOGIN_EXPIRED} (${failure})`)
    expect(subscriptionFailure({ failure: 'HTTP 500', expired: true, fresh: false })).toBe(`${LOGIN_EXPIRED} (HTTP 500)`)
    expect(subscriptionFailure({ failure, expired: true, fresh: true })).toMatch(/refreshed it now.*retry/)
    expect(subscriptionFailure({ failure, expired: false, fresh: true })).toMatch(/refused the sandbox's login.*open opencode on your computer so the login refreshes, then retry/)
    expect(subscriptionFailure({ failure: 'Model unavailable', expired: false, fresh: true })).toBeUndefined()
  })

  it('keeps the placeholder per Farstar server', () => {
    expect(placeholderOf(`${API} fst_ph_abc`, API)).toBe('fst_ph_abc')
    expect(placeholderOf(`https://other fst_ph_abc`, API)).toBeUndefined()
    expect(placeholderOf(undefined, API)).toBeUndefined()
  })
})

describe('the sandbox opencode for a subscription run', () => {
  it('sends OpenAI requests over HTTP unless remoteConfig says otherwise, keeping other providers', () => {
    expect(subscriptionProviders(undefined)).toEqual({ openai: { settings: { transport: 'http' } } })
    expect(subscriptionProviders({ anthropic: { name: 'A' }, openai: { headers: { x: '1' }, settings: { transport: 'websocket' } } })).toEqual({
      anthropic: { name: 'A' },
      openai: { headers: { x: '1' }, settings: { transport: 'websocket' } },
    })
  })

  it('reads old runs as API-key or free runs', () => {
    expect(readRunRecord({ name: 'a', sessionId: 's', status: 'idle', model: 'openai/gpt-5' })?.access).toBe('key')
    expect(readRunRecord({ name: 'a', sessionId: 's', status: 'idle', model: 'opencode/big-pickle' })?.access).toBe('free')
    expect(readRunRecord({ name: 'a', sessionId: 's', status: 'idle', model: 'openai/gpt-5', access: 'subscription' })?.access).toBe('subscription')
  })
})

type Entry = { id: string; integrationID: string; label: string; active: boolean; value: unknown }

class FakeCredentials implements RemoteCredentialApi {
  entries: Entry[] = []
  created = 0
  /** What the provider list shows; it switches to the login's host after `reloadAfter` reads, as opencode reloads. */
  reloadAfter = 0
  reads = 0
  provider = {
    list: async () => {
      this.reads++
      const active = this.entries.some((e) => e.active)
      const baseURL = active && this.reads > this.reloadAfter ? 'https://chatgpt.com/backend-api/codex' : 'https://api.openai.com/v1'
      return { data: [{ id: 'openai', settings: { baseURL } }] }
    },
  }
  credential = {
    list: async () => this.entries.map((e) => ({ ...e })),
    create: async (input: Parameters<RemoteCredentialApi['credential']['create']>[0]) => {
      this.created++
      const id = `cred_${this.entries.length + 1}`
      if (input.activate) for (const e of this.entries) if (e.integrationID === input.integrationID) e.active = false
      this.entries.push({ id, integrationID: input.integrationID, label: input.label, active: input.activate, value: input.value })
      return { id }
    },
    activate: async ({ credentialID }: { credentialID: string }) => {
      for (const e of this.entries) e.active = e.id === credentialID
    },
  }
}

describe('the login on the sandbox opencode', () => {
  const login = { methodID: 'chatgpt-browser', host: 'chatgpt.com', access: 'fst_ph_token', metadata: { accountID: 'acct-123' } }

  it('is created once, active, with no refresh token and an expiry opencode never refreshes', async () => {
    const remote = new FakeCredentials()
    expect(await ensureRemoteLogin(remote, login)).toBe('created')
    expect(remote.entries).toEqual([
      {
        id: 'cred_1',
        integrationID: 'openai',
        label: REMOTE_LOGIN_LABEL,
        active: true,
        value: { type: 'oauth', methodID: 'chatgpt-browser', refresh: '', access: 'fst_ph_token', expires: 0, metadata: { accountID: 'acct-123' } },
      },
    ])
    expect(await ensureRemoteLogin(remote, login)).toBe('present')
    expect(remote.created).toBe(1)
  })

  it('is activated again when another OpenAI login became active, and replaced when the account changed', async () => {
    const remote = new FakeCredentials()
    await ensureRemoteLogin(remote, login)
    await remote.credential.create({
      integrationID: 'openai',
      label: 'other',
      value: { type: 'oauth', methodID: 'chatgpt-browser', refresh: '', access: 'x', expires: 0, metadata: {} },
      activate: true,
    })
    expect(await ensureRemoteLogin(remote, login)).toBe('activated')
    expect(remote.entries.find((e) => e.active)?.id).toBe('cred_1')
    expect(await ensureRemoteLogin(remote, { ...login, metadata: { accountID: 'acct-456' } })).toBe('created')
    expect(remote.entries.filter((e) => e.active).map((e) => e.id)).toEqual(['cred_3'])
  })
})

describe('waiting for the sandbox opencode to take the login', () => {
  it('waits for the provider reload, and gives up after the timeout', async () => {
    const remote = new FakeCredentials()
    remote.reloadAfter = 3
    await ensureRemoteLogin(remote, { methodID: 'chatgpt-browser', host: 'chatgpt.com', access: 'fst_ph_x', metadata: {} })
    expect(await waitRemoteLogin(remote, '/repo', 'chatgpt.com', { intervalMs: 5 })).toBe(true)
    expect(remote.reads).toBe(4)
    const never = new FakeCredentials()
    expect(await waitRemoteLogin(never, '/repo', 'chatgpt.com', { intervalMs: 5, timeoutMs: 30 })).toBe(false)
  })
})
