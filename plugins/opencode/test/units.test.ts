import { FarstarError } from 'farstar'
import { describe, expect, it } from 'vitest'

import { readConfig } from '../src/config.ts'
import { explain } from '../src/errors.ts'
import { PROVIDERS, keyFromCredential, providerEntry, secretName } from '../src/providers.ts'
import { toRunView } from '../src/rpc.ts'
import { cleanAbsPath } from '../src/sandbox.ts'
import { opencodeAsset } from '../src/scripts.ts'

describe('config', () => {
  it('defaults to Farstar Cloud with a 30 minute auto-stop', () => {
    const c = readConfig({}, {})
    expect(c.apiUrl).toBe('https://api.farstar.sh')
    expect(c.autoStopMinutes).toBe(30)
    expect(c.apiKey).toBeUndefined()
  })

  it('lets FARSTAR_API_URL and FARSTAR_API_KEY in, and options win', () => {
    expect(readConfig({}, { FARSTAR_API_URL: 'http://127.0.0.1:47080/', FARSTAR_API_KEY: 'fsk_env' })).toMatchObject({
      apiUrl: 'http://127.0.0.1:47080',
      apiKey: 'fsk_env',
    })
    expect(readConfig({ apiUrl: 'https://x.example', apiKey: 'fsk_opt', autoStopMinutes: 0, model: 'openai/gpt-5' }, { FARSTAR_API_KEY: 'fsk_env' })).toMatchObject({
      apiUrl: 'https://x.example',
      apiKey: 'fsk_opt',
      autoStopMinutes: 0,
      model: { providerID: 'openai', id: 'gpt-5' },
    })
  })
})

describe('providers', () => {
  it('has a host and variable for each API-key provider', () => {
    expect(PROVIDERS.map((p) => p.id)).toEqual(['anthropic', 'openai', 'openrouter'])
    expect(providerEntry('anthropic')).toMatchObject({ env: 'ANTHROPIC_API_KEY', host: 'api.anthropic.com', header: { name: 'x-api-key', format: 'raw' } })
    const openai = providerEntry('openai')
    expect(openai && secretName(openai)).toBe('opencode-openai')
  })

  it('refuses subscription logins with alternatives, and missing keys', () => {
    const anthropic = providerEntry('anthropic')
    if (!anthropic) throw new Error('missing')
    expect(keyFromCredential(anthropic, { type: 'key', key: ' sk-ant-1 ' })).toBe('sk-ant-1')
    expect(() => keyFromCredential(anthropic, { type: 'oauth' })).toThrow(/subscription.*API key/)
    expect(() => keyFromCredential(anthropic, undefined)).toThrow(/no Anthropic API key/)
  })
})

describe('errors', () => {
  const api = 'https://api.farstar.sh'
  it('gives one specific sentence per failure', () => {
    expect(explain(new FarstarError('failed_precondition', 'boat: sign in with boat again'), api).code).toBe('boat_sign_in')
    expect(explain(new FarstarError('resource_exhausted', 'boat: 402 credit_required'), api).message).toMatch(/quota, credit or plan/)
    expect(explain(new FarstarError('unauthenticated', 'bad key'), api).code).toBe('key_rejected')
    expect(explain(new FarstarError('network_error', 'ECONNREFUSED'), api).message).toContain(api)
    expect(explain(new Error('fetch failed'), api).code).toBe('unreachable')
  })
})

describe('small helpers', () => {
  it('reads run views defensively', () => {
    expect(toRunView({ name: 'app-main', title: 't', status: 'idle', pending: '' })).toEqual({ name: 'app-main', title: 't', status: 'idle' })
    expect(toRunView({ name: 'x', title: 't', status: 'weird' })).toBeUndefined()
  })

  it('accepts only clean absolute paths from the sandbox', () => {
    expect(cleanAbsPath('/home/user')).toBe(true)
    expect(cleanAbsPath('/home/user/')).toBe(false)
    expect(cleanAbsPath('/home/../etc')).toBe(false)
    expect(cleanAbsPath('home')).toBe(false)
    expect(cleanAbsPath('/a\nb')).toBe(false)
  })

  it('picks the opencode archive for the sandbox', () => {
    expect(opencodeAsset('x86_64', false)).toBe('opencode-linux-x64.tar.gz')
    expect(opencodeAsset('aarch64', true)).toBe('opencode-linux-arm64-musl.tar.gz')
    expect(opencodeAsset('riscv64', false)).toBeUndefined()
  })
})

describe('local relay address', () => {
  it('dials host.docker.internal on loopback only for a loopback API', async () => {
    const { localRelayUrl } = await import('../src/runs.ts')
    expect(localRelayUrl('http://host.docker.internal:55430', 'http://127.0.0.1:55429')).toBe('http://127.0.0.1:55430')
    expect(localRelayUrl('http://host.docker.internal:55430/v1/sandboxes/x', 'http://localhost:1')).toBe('http://127.0.0.1:55430/v1/sandboxes/x')
    expect(localRelayUrl('http://host.docker.internal:55430', 'https://api.farstar.sh')).toBe('http://host.docker.internal:55430')
    expect(localRelayUrl('https://relay.farstar.sh', 'http://127.0.0.1:1')).toBe('https://relay.farstar.sh')
  })
})
