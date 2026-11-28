// Which model the sandbox's opencode runs, and how the user names it. One order everywhere (the tool, `/farstar`,
// Desktop's "New Farstar sandbox"): the model asked for explicitly (the tool's `model` argument, `--model`, the pick in
// Desktop's dialog), then the plugin option `model`, then the calling session's model, then opencode's default.
import { Problem } from './errors.ts'

/** A model as opencode names it: `provider/model`, optionally `#variant` (as `session.create` takes it). */
export interface ModelChoice {
  readonly providerID: string
  readonly id: string
  readonly variant?: string
}

export type ModelSource = 'argument' | 'option' | 'session' | 'default'

/**
 * Parses `provider/model` or `provider/model#variant`. The model part may itself contain slashes (OpenRouter's
 * `openrouter/anthropic/claude-sonnet-4.5`): the provider is everything before the first slash.
 */
export function parseModelRef(text: string | undefined): ModelChoice | undefined {
  const value = text?.trim()
  if (!value || /\s/.test(value)) return undefined
  const hash = value.indexOf('#')
  const ref = hash < 0 ? value : value.slice(0, hash)
  const variant = hash < 0 ? '' : value.slice(hash + 1)
  if (hash >= 0 && !variant) return undefined
  const slash = ref.indexOf('/')
  if (slash <= 0 || slash === ref.length - 1) return undefined
  return {
    providerID: ref.slice(0, slash),
    id: ref.slice(slash + 1),
    ...(variant ? { variant } : {}),
  }
}

/** `provider/model[#variant]`. */
export function modelRef(model: ModelChoice): string {
  return `${model.providerID}/${model.id}${model.variant ? `#${model.variant}` : ''}`
}

export function badModelRef(text: string): Problem {
  return new Problem(
    'provider_unsupported',
    `"${text}" is not a model name. Write it as provider/model, such as openai/gpt-5.5 or anthropic/claude-sonnet-4-5, optionally with #variant.`,
  )
}

/** The model to run, by the order above; undefined when nothing names one. */
export function pickModel(candidates: {
  readonly argument?: ModelChoice | undefined
  readonly option?: ModelChoice | undefined
  readonly session?: ModelChoice | undefined
  readonly fallback?: ModelChoice | undefined
}): { readonly model: ModelChoice; readonly source: ModelSource } | undefined {
  if (candidates.argument) return { model: candidates.argument, source: 'argument' }
  if (candidates.option) return { model: candidates.option, source: 'option' }
  if (candidates.session) return { model: candidates.session, source: 'session' }
  if (candidates.fallback) return { model: candidates.fallback, source: 'default' }
  return undefined
}

/**
 * Splits `/farstar` text into an optional `--model provider/model` (or `--model=provider/model`) before the task, and
 * the task. A `--model` after the task's first word is part of the task.
 */
export function parseTaskCommand(
  text: string,
): { readonly model?: ModelChoice; readonly task: string } | Problem {
  const trimmed = text.trim()
  const match = /^--model(?:=|\s+)(\S*)(?:\s+([\s\S]*))?$/.exec(trimmed)
  if (!match) {
    if (/^--model\b/.test(trimmed)) return badModelRef('')
    return { task: trimmed }
  }
  const name = match[1] ?? ''
  const model = parseModelRef(name)
  if (!model) return badModelRef(name)
  const task = (match[2] ?? '').trim()
  if (!task)
    return new Problem(
      'other',
      'Give the task after the model: /farstar --model provider/model <task>.',
    )
  return { model, task }
}

/** A model of opencode's catalog, as `ctx.model.list()` gives it. */
export interface CatalogModel {
  readonly id: string
  readonly providerID: string
  readonly name: string
  readonly enabled: boolean
  readonly cost: readonly { readonly input: number }[]
  readonly variants: readonly { readonly id: string }[]
}

/**
 * Checks `model` against the local catalog: it must be listed and turned on (opencode turns off what the current
 * login cannot use, such as the paid OpenAI models with a ChatGPT login), and a variant must be one of its variants.
 * The caller handles opencode's own provider (free models). An empty catalog for the provider proves nothing.
 */
export function catalogProblem(
  model: ModelChoice,
  catalog: readonly CatalogModel[],
  canRun: string,
): Problem | undefined {
  const ofProvider = catalog.filter((m) => m.providerID === model.providerID)
  if (ofProvider.length === 0) return undefined
  const found = ofProvider.find((m) => m.id === model.id)
  if (!found)
    return new Problem(
      'provider_unsupported',
      `opencode has no model ${model.providerID}/${model.id}. ${canRun}`,
    )
  if (!found.enabled)
    return new Problem(
      'provider_unsupported',
      `The model ${model.providerID}/${model.id} is turned off in opencode for your current ${model.providerID} login, so a sandbox cannot run it either. ${canRun}`,
    )
  if (model.variant && !found.variants.some((v) => v.id === model.variant))
    return new Problem(
      'provider_unsupported',
      `The model ${model.providerID}/${model.id} has no variant "${model.variant}"${found.variants.length ? ` (it has ${found.variants.map((v) => v.id).join(', ')})` : ''}.`,
    )
  return undefined
}
