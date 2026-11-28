import { FarstarError } from 'farstar'
import { describe, expect, it } from 'vitest'

import { readConfig } from '../src/config.ts'
import { explain } from '../src/errors.ts'
import {
  FREE_HOSTS,
  FREE_PROVIDER,
  PROVIDERS,
  isFreeModel,
  keyFromCredential,
  paidOpencodeModel,
  providerEntry,
  secretName,
} from '../src/providers.ts'
import { entryState, listedRuns } from '../src/entries.ts'
import { delegateInput } from '../src/index.ts'
import { type RunView, toRunView } from '../src/rpc.ts'
import { readRunRecord, sessionNameFrom } from '../src/runs.ts'
import { attachText, howToOpen, waitedText } from '../src/text.ts'
import { cleanAbsPath } from '../src/sandbox.ts'
import { changesSummary, opencodeAsset } from '../src/scripts.ts'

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
    expect(() => keyFromCredential(anthropic, { type: 'oauth', methodID: 'claude-pro', access: 'x', expires: 0 })).toThrow(/subscription.*API key/)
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
    expect(toRunView({ name: 'x', title: 't', status: 'stopped', hidden: true, directory: '/r' })).toEqual({ name: 'x', title: 't', status: 'stopped', hidden: true, directory: '/r' })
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

describe('stored runs', () => {
  it('reads a run written by plugin 0.1.0 (cloud child sessions and turns)', () => {
    const old = {
      name: 'app-main',
      sessionId: 'ses_1',
      sandboxId: 'sbx_1',
      title: 'fix it',
      status: 'idle',
      origin: 'subagent',
      directory: '/r',
      repoRoot: '/r',
      head: 'abc',
      model: 'anthropic/x',
      bin: '/b',
      childSessionID: 'ses_child',
      parentSessionID: 'ses_parent',
      remoteSessionID: 'ses_remote',
      turns: { k: 'msg_1' },
      lastPrompt: 'msg_1',
      pending: null,
      error: '',
      branch: '',
      createdAt: 5,
      updatedAt: 6,
    }
    expect(readRunRecord(old)).toMatchObject({ name: 'app-main', origin: 'tool', localSessionID: 'ses_parent', promptID: 'msg_1', pending: '', hidden: false, createdAt: 5 })
    expect(readRunRecord({ name: 'x' })).toBeUndefined()
    expect(readRunRecord({ name: 'x', sessionId: 's', status: 'bogus' })).toBeUndefined()
  })

  it('makes a session name from what the user asked for', () => {
    expect(sessionNameFrom('Fix Login!')).toBe('fix-login')
    expect(sessionNameFrom('  ')).toBeUndefined()
    expect(sessionNameFrom('---')).toBeUndefined()
    expect(sessionNameFrom('x'.repeat(80))).toHaveLength(50)
  })
})

describe('farstar_delegate input', () => {
  it('needs a task and bounds the wait', () => {
    expect(delegateInput({})).toBeUndefined()
    expect(delegateInput({ task: '  ' })).toBeUndefined()
    expect(delegateInput({ task: 'do it' })).toEqual({ task: 'do it', waitMs: 10 * 60_000 })
    expect(delegateInput({ task: 'do it', name: 'n', wait_minutes: 0 })).toEqual({ task: 'do it', name: 'n', waitMs: 0 })
    expect(delegateInput({ task: 'do it', wait_minutes: 600 })).toMatchObject({ waitMs: 30 * 60_000 })
    expect(delegateInput({ task: 'do it', wait_minutes: 'soon' })).toMatchObject({ waitMs: 10 * 60_000 })
  })
})

describe('what the agent and the user read', () => {
  const run = { name: 'app-main', title: 'Fix the tests', changes: '1 new commit(s).', repoRoot: "/src/o'brien" }
  it('says how to open the remote session, in Desktop and in the TUI', () => {
    expect(howToOpen(run)).toContain('"☁ Fix the tests" (Farstar)')
    expect(howToOpen(run)).toContain('/farstar open app-main')
  })
  it('gives the final answer, a still-running note, and a prompt the user must answer in the session', () => {
    expect(waitedText(run, { kind: 'done', text: 'All green.' })).toMatch(/^All green\.\n\n---\nFarstar session app-main finished\.\nChanges in the sandbox: 1 new commit/)
    expect(waitedText(run, { kind: 'running' })).toContain('farstar_status or farstar_result with name "app-main"')
    const input = waitedText(run, { kind: 'input', pending: { kind: 'permission', id: 'p', text: 'a permission prompt: bash rm -rf build' } })
    expect(input).toContain('cannot be answered from here')
    expect(input).toContain('rm -rf build')
  })
  it('prints a second-terminal command that keeps the token off screen', () => {
    const text = attachText(run, { url: 'http://127.0.0.1:5555', tokenFile: '/c/app-main.token', sessionID: 'ses_r' })
    expect(text).toContain(`cd '/src/o'\\''brien' && OPENCODE_PASSWORD="$(cat '/c/app-main.token')" opencode --server http://127.0.0.1:5555 --session ses_r`)
    expect(text).toContain('cannot switch to another server')
  })
  it('summarizes the changes a sandbox made', () => {
    expect(changesSummary('commits=2\n--stat--\n a.ts | 3 ++-\n 1 file changed\n--untracked--\nnew.txt\n')).toBe(
      '2 new commit(s).\nChanged files (against what was sent):\na.ts | 3 ++-\n1 file changed\nNew untracked files:\nnew.txt',
    )
    expect(changesSummary('commits=0\n--stat--\n--untracked--\n')).toBe('No changes in the sandbox checkout.')
  })
})

describe('Desktop server entries', () => {
  it('are stopped until this window connects, and never list ended or removed runs', () => {
    expect(entryState({ status: 'idle', remoteSessionID: 'r' }, undefined)).toBe('stopped')
    expect(entryState({ status: 'idle', remoteSessionID: 'r' }, { state: 'starting' })).toBe('starting')
    expect(entryState({ status: 'idle', remoteSessionID: 'r' }, { state: 'ready', url: 'http://127.0.0.1:1' })).toBe('ready')
    expect(entryState({ status: 'failed' }, undefined)).toBe('failed')
    expect(entryState({ status: 'stopped', remoteSessionID: 'r' }, { state: 'failed', reason: 'x' })).toBe('failed')
    const runs: RunView[] = [
      { name: 'a', title: 'a', status: 'idle', remoteSessionID: 'r' },
      { name: 'b', title: 'b', status: 'ended', remoteSessionID: 'r' },
      { name: 'c', title: 'c', status: 'idle', remoteSessionID: 'r', hidden: true },
      { name: 'd', title: 'd', status: 'failed' },
    ]
    expect(listedRuns(runs).map((r) => r.name)).toEqual(['a'])
  })
})

describe('free models', () => {
  it('counts a model as free only when no price charges for input', () => {
    expect(isFreeModel({ cost: [] })).toBe(true)
    expect(isFreeModel({ cost: [{ input: 0 }] })).toBe(true)
    expect(isFreeModel({ cost: [{ input: 0 }, { input: 1.5 }] })).toBe(false)
  })

  it('needs no key and reaches only the model API and the catalog', () => {
    expect(FREE_PROVIDER.keyless).toBe(true)
    expect(providerEntry(FREE_PROVIDER.id)).toBeUndefined()
    expect(FREE_HOSTS).toEqual(['opencode.ai', 'models.dev'])
  })

  it('says what to pick instead of a paid OpenCode model', () => {
    expect(paidOpencodeModel('big-one').message).toMatch(
      /opencode\/big-one is a paid OpenCode model.*free models.*API key/,
    )
  })
})
