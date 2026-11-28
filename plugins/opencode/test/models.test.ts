import { describe, expect, it } from 'vitest'

import { readConfig } from '../src/config.ts'
import { CAN_RUN, delegateInput, desktopModel } from '../src/index.ts'
import { catalogProblem, modelRef, parseModelRef, parseTaskCommand, pickModel } from '../src/models.ts'
import { readRunRecord } from '../src/runs.ts'
import { runLine } from '../src/text.ts'

const sonnet = { providerID: 'anthropic', id: 'claude-sonnet-4-5' }
const gpt = { providerID: 'openai', id: 'gpt-5.5' }
const pickle = { providerID: 'opencode', id: 'big-pickle' }
const qwen = { providerID: 'openrouter', id: 'qwen/qwen3-coder' }

describe('model names', () => {
  it('parses provider/model with an optional #variant; the model may contain slashes', () => {
    expect(parseModelRef('openai/gpt-5.5')).toEqual(gpt)
    expect(parseModelRef(' openai/gpt-5.5#high ')).toEqual({ ...gpt, variant: 'high' })
    expect(parseModelRef('openrouter/qwen/qwen3-coder')).toEqual(qwen)
    for (const bad of ['', 'gpt-5', '/gpt', 'openai/', 'openai/gpt#', 'openai/gpt 5'])
      expect(parseModelRef(bad)).toBeUndefined()
    expect(modelRef({ ...gpt, variant: 'high' })).toBe('openai/gpt-5.5#high')
    expect(readConfig({ model: 'openai/gpt-5.5#low' }, {}).model).toEqual({ ...gpt, variant: 'low' })
  })
})

describe('which model the sandbox runs', () => {
  it('takes the argument, then the plugin option, then the session, then the default', () => {
    const all = { argument: gpt, option: sonnet, session: pickle, fallback: qwen }
    expect(pickModel(all)).toEqual({ model: gpt, source: 'argument' })
    expect(pickModel({ ...all, argument: undefined })).toEqual({ model: sonnet, source: 'option' })
    expect(pickModel({ ...all, argument: undefined, option: undefined })).toEqual({ model: pickle, source: 'session' })
    expect(pickModel({ fallback: qwen })).toEqual({ model: qwen, source: 'default' })
    expect(pickModel({})).toBeUndefined()
  })

  it('reads the tool argument', () => {
    expect(delegateInput({ task: 'do it', model: 'openai/gpt-5.5#high' })).toEqual({ task: 'do it', model: { ...gpt, variant: 'high' }, waitMs: 600_000 })
    expect(delegateInput({ task: 'do it', model: '' })).toEqual({ task: 'do it', waitMs: 600_000 })
    expect(delegateInput({ task: 'do it', model: 'gpt-5' })).toEqual({ problem: expect.stringMatching(/not a model name.*provider\/model/) })
  })

  it('reads --model before the task of /farstar, and only there', () => {
    expect(parseTaskCommand('fix the login')).toEqual({ task: 'fix the login' })
    expect(parseTaskCommand('--model openai/gpt-5.5 fix the login')).toEqual({ model: gpt, task: 'fix the login' })
    expect(parseTaskCommand('--model=anthropic/claude-sonnet-4-5 fix\nit')).toEqual({ model: sonnet, task: 'fix\nit' })
    expect(parseTaskCommand('fix it with --model openai/gpt-5.5')).toEqual({ task: 'fix it with --model openai/gpt-5.5' })
    expect(parseTaskCommand('--model gpt-5 fix it')).toMatchObject({ code: 'provider_unsupported', message: expect.stringMatching(/not a model name/) })
    expect(parseTaskCommand('--model openai/gpt-5.5')).toMatchObject({ message: expect.stringMatching(/Give the task after the model/) })
  })

  it('reads the model inputs of Desktop', () => {
    expect(desktopModel({ directory: '/r', localSessionID: 'ses_1', sessionModel: 'openai/gpt-5.5' })).toEqual({ sessionID: 'ses_1', composer: gpt })
    expect(desktopModel({ model: 'anthropic/claude-sonnet-4-5' })).toEqual({ argument: sonnet })
    expect(desktopModel({})).toEqual({})
  })
})

describe('models a sandbox cannot run', () => {
  const catalog = [
    { ...gpt, name: 'GPT-5.5', enabled: true, cost: [{ input: 1 }], variants: [{ id: 'low' }, { id: 'high' }] },
    { providerID: 'openai', id: 'gpt-4o', name: 'GPT-4o', enabled: false, cost: [{ input: 1 }], variants: [] },
  ]

  it('are refused with what can run', () => {
    expect(catalogProblem(gpt, catalog, CAN_RUN)).toBeUndefined()
    expect(catalogProblem({ ...gpt, variant: 'high' }, catalog, CAN_RUN)).toBeUndefined()
    expect(catalogProblem({ ...gpt, variant: 'max' }, catalog, CAN_RUN)?.message).toMatch(/no variant "max" \(it has low, high\)/)
    expect(catalogProblem({ providerID: 'openai', id: 'gpt-9' }, catalog, CAN_RUN)?.message).toBe(`opencode has no model openai/gpt-9. ${CAN_RUN}`)
    expect(catalogProblem({ providerID: 'openai', id: 'gpt-4o' }, catalog, CAN_RUN)?.message).toMatch(/turned off in opencode for your current openai login/)
    // A provider the catalog does not list proves nothing.
    expect(catalogProblem(sonnet, catalog, CAN_RUN)).toBeUndefined()
    expect(CAN_RUN).toMatch(/free models.*API key.*ChatGPT login/)
  })
})

describe('status lines', () => {
  it('name the model and the subscription', () => {
    const run = readRunRecord({ name: 'r', sessionId: 's', status: 'idle', title: 'T', model: 'openai/gpt-5.5', access: 'subscription', createdAt: 1000 })
    if (!run) throw new Error('no run')
    expect(runLine(run, 61_000)).toContain('openai/gpt-5.5 (ChatGPT subscription)')
  })
})
