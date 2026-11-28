// How the sandbox's opencode reaches the model without the real key ever entering the sandbox: the plugin stores the
// provider's API key as a Farstar secret whose only allowed host is the provider's API host, with a header rule where
// the provider sends the key in one fixed header. The sandbox gets the secret's placeholder in the variable opencode
// reads; the egress proxy swaps in the real key on requests to that host (docs/secrets.md).
//
// To support another API-key provider, add a row: opencode's provider ID, the variable opencode reads for it, the
// host its requests go to, and the header the key travels in.
import type { HeaderFormat } from 'farstar'

import { Problem } from './errors.ts'

export interface ProviderEntry {
  /** opencode's provider ID, as in `anthropic/claude-sonnet-4-5`. */
  readonly id: string
  readonly name: string
  /** Environment variable opencode reads the key from. */
  readonly env: string
  /** The only host the key may be sent to. */
  readonly host: string
  /** Header rule for the secret: the placeholder is only swapped in this header, in this form. */
  readonly header?: { readonly name?: string; readonly format: HeaderFormat }
  /** Where to make an API key, for the "subscription login not supported" message. */
  readonly keyUrl: string
  /** The provider needs no key: nothing is stored, no consent is asked, and the sandbox may reach `host`. */
  readonly keyless?: true
}

/**
 * opencode's own provider, for the models it serves without an account. opencode enables them by itself when no
 * key is set, and disables every model of this provider that costs money, so a sandbox can only run the free ones.
 */
export const FREE_PROVIDER: ProviderEntry = {
  id: 'opencode',
  name: 'OpenCode (free models)',
  env: '',
  host: 'opencode.ai',
  keyUrl: '',
  keyless: true,
}

/** Hosts a sandbox running a free model may reach: the models' API and the public model catalog. */
export const FREE_HOSTS: readonly string[] = [FREE_PROVIDER.host, 'models.dev']

/** A model is free when none of its prices charges for input; opencode uses the same rule. */
export function isFreeModel(model: {
  readonly cost: readonly { readonly input: number }[]
}): boolean {
  return !model.cost.some((cost) => cost.input > 0)
}

/** What a sandbox can run, in every refusal of a model (the tool, `/farstar` and Desktop say the same). */
export const CAN_RUN =
  "A sandbox can run one of opencode's free models, a model from Anthropic, OpenAI or OpenRouter with an API key connected in opencode, or an OpenAI model with your ChatGPT login."

export function paidOpencodeModel(modelID: string): Problem {
  return new Problem(
    'provider_unsupported',
    `The model opencode/${modelID} is a paid OpenCode model, which a Farstar sandbox cannot use yet. ${CAN_RUN}`,
  )
}

export const PROVIDERS: readonly ProviderEntry[] = [
  {
    id: 'anthropic',
    name: 'Anthropic',
    env: 'ANTHROPIC_API_KEY',
    host: 'api.anthropic.com',
    header: { name: 'x-api-key', format: 'raw' },
    keyUrl: 'https://console.anthropic.com/settings/keys',
  },
  {
    id: 'openai',
    name: 'OpenAI',
    env: 'OPENAI_API_KEY',
    host: 'api.openai.com',
    header: { format: 'bearer' },
    keyUrl: 'https://platform.openai.com/api-keys',
  },
  {
    id: 'openrouter',
    name: 'OpenRouter',
    env: 'OPENROUTER_API_KEY',
    host: 'openrouter.ai',
    header: { format: 'bearer' },
    keyUrl: 'https://openrouter.ai/settings/keys',
  },
]

export function providerEntry(id: string): ProviderEntry | undefined {
  return PROVIDERS.find((entry) => entry.id === id)
}

export function supportedList(): string {
  return PROVIDERS.map((entry) => entry.name).join(', ')
}

/** Name of the Farstar secret that holds this provider's key. */
export function secretName(entry: ProviderEntry): string {
  return `opencode-${entry.id}`
}

/** A JSON value, as opencode keeps credential metadata. */
export type Json = string | number | boolean | null | Json[] | { [key: string]: Json }

/** `value` when it is plain JSON (what opencode stores as credential metadata), else undefined. */
export function toJson(value: unknown, depth = 0): Json | undefined {
  if (value === null || typeof value === 'string' || typeof value === 'boolean') return value
  if (typeof value === 'number') return Number.isFinite(value) ? value : undefined
  if (depth > 8) return undefined
  if (Array.isArray(value)) {
    const out: Json[] = []
    for (const item of value) {
      const json = toJson(item, depth + 1)
      if (json === undefined) return undefined
      out.push(json)
    }
    return out
  }
  if (typeof value === 'object') {
    const out: { [key: string]: Json } = {}
    for (const [key, item] of Object.entries(value)) {
      const json = toJson(item, depth + 1)
      if (json === undefined) return undefined
      out[key] = json
    }
    return out
  }
  return undefined
}

/**
 * A stored credential as opencode's integration API resolves it, narrowed to what the plugin may use. An OAuth
 * login's refresh token is dropped where it is read (`credentialOf` in index.ts): it never reaches this type.
 */
export type ResolvedCredential =
  | { readonly type: 'key'; readonly key: string }
  | {
      readonly type: 'oauth'
      readonly methodID: string
      readonly access: string
      /** Milliseconds since the epoch; 0 means the login does not expire. */
      readonly expires: number
      readonly metadata?: { readonly [key: string]: Json }
    }
  | { readonly type: 'external' }
  | undefined

/**
 * opencode 2.4.1's ChatGPT subscription logins of the OpenAI integration (read in the 2.4.1 bundle, plugins
 * `opencode.provider.openai` and `opencode.provider.chatgpt`):
 *
 * - "Codex browser" (`chatgpt-browser`) and "Codex device code" (`chatgpt-headless`): requests go to
 *   `https://chatgpt.com/backend-api/codex` with the access token as `Authorization: Bearer` and the account ID from
 *   the login's `metadata.accountID` in `chatgpt-account-id`.
 * - "Sign in with ChatGPT" (`chatgpt-token-sharing`): requests go to `https://api.openai.com/v1` with the access token
 *   as `Authorization: Bearer`; `metadata.clientID` and `metadata.scopes` say which client the login belongs to.
 *
 * `metadata` lists the fields the sandbox's opencode needs to behave as signed in with that login. None is secret.
 */
export interface SubscriptionMethod {
  readonly methodID: string
  readonly label: string
  /** The only host the access token may be sent to. */
  readonly host: string
  readonly metadata: readonly string[]
}

export const SUBSCRIPTION_METHODS: readonly SubscriptionMethod[] = [
  {
    methodID: 'chatgpt-browser',
    label: 'Codex browser',
    host: 'chatgpt.com',
    metadata: ['accountID'],
  },
  {
    methodID: 'chatgpt-headless',
    label: 'Codex device code',
    host: 'chatgpt.com',
    metadata: ['accountID'],
  },
  {
    methodID: 'chatgpt-token-sharing',
    label: 'Sign in with ChatGPT',
    host: 'api.openai.com',
    metadata: ['clientID', 'scopes'],
  },
]

/** The ChatGPT subscription as a thing to consent to and store, apart from the OpenAI API key. */
export const SUBSCRIPTION: {
  /** Consent key and `/farstar allow|deny` argument. */
  readonly id: string
  /** opencode's provider ID of the models the subscription serves. */
  readonly providerID: string
  readonly name: string
  /** The Farstar secret that holds the login's current access token. */
  readonly secret: string
} = {
  id: 'openai-subscription',
  providerID: 'openai',
  name: 'ChatGPT subscription',
  secret: 'opencode-openai-subscription',
}

/** What a sandbox needs to use a ChatGPT login: the current access token and the login's non-secret metadata. */
export interface SubscriptionLogin {
  readonly method: SubscriptionMethod
  readonly access: string
  /** Milliseconds since the epoch; 0 means opencode did not record an expiry. */
  readonly expires: number
  readonly metadata: { readonly [key: string]: Json }
}

/** How the sandbox reaches the model. */
export type ModelAccess =
  | { readonly kind: 'free' }
  | { readonly kind: 'key'; readonly key: string }
  | { readonly kind: 'subscription'; readonly login: SubscriptionLogin }

export function subscriptionMethod(
  methodID: string,
): SubscriptionMethod | undefined {
  return SUBSCRIPTION_METHODS.find((m) => m.methodID === methodID)
}

/** The ChatGPT login in `credential`, or undefined when it is not one opencode uses for the subscription. */
export function subscriptionFromCredential(
  credential: ResolvedCredential,
): SubscriptionLogin | undefined {
  if (credential?.type !== 'oauth') return undefined
  const method = subscriptionMethod(credential.methodID)
  if (!method || !credential.access.trim()) return undefined
  const metadata: { [key: string]: Json } = {}
  for (const key of method.metadata) {
    const value = credential.metadata?.[key]
    if (value !== undefined) metadata[key] = value
  }
  return {
    method,
    access: credential.access.trim(),
    expires: credential.expires,
    metadata,
  }
}

/** The login has expired (opencode refreshes a login before it expires; a login still expired after that is dead). */
export function loginExpired(
  login: Pick<SubscriptionLogin, 'expires'>,
  now = Date.now(),
): boolean {
  return login.expires !== 0 && login.expires <= now
}

/** What the user reads when the sandbox's token has expired. */
export const LOGIN_EXPIRED =
  'The ChatGPT login the Farstar sandbox uses has expired. Open opencode on your computer so the login refreshes, then retry.'

export function loginDead(): Problem {
  return new Problem(
    'login_expired',
    'Your ChatGPT login in opencode has expired and opencode could not refresh it. Sign in again: /connect, pick OpenAI and sign in with ChatGPT, then retry.',
  )
}

/**
 * What a failed turn of a subscription run says, or undefined when the failure has nothing to do with the login.
 * `expired`: the token behind the placeholder had expired by the time of the failure. `fresh`: opencode here has a
 * live login again and Farstar has its token, so a retry works now.
 */
export function subscriptionFailure(input: {
  readonly failure: string
  readonly expired: boolean
  readonly fresh: boolean
}): string | undefined {
  if (!input.expired && !looksLikeAuthFailure(input.failure)) return undefined
  const detail = (input.failure.split('\n')[0] ?? '').slice(0, 200)
  if (input.expired)
    return input.fresh
      ? `The ChatGPT login the Farstar sandbox used had expired while opencode on your computer could not refresh it. opencode has refreshed it now and Farstar has the new token: retry. (${detail})`
      : `${LOGIN_EXPIRED} (${detail})`
  return `The ChatGPT subscription refused the sandbox's login (${detail}). If the login expired, open opencode on your computer so the login refreshes, then retry.`
}

/**
 * Hosts a subscription sandbox may reach besides the token's host: opencode 2.4.1's model catalog, which lists the
 * models the subscription serves (`models.opencode.ai/...?include=openai-codex,openai-chatgpt`, ran it). Without it
 * the sandbox uses the catalog built into its opencode, which may lag behind the local one. It is public and gets no
 * secret.
 */
export const SUBSCRIPTION_HOSTS: readonly string[] = ['models.opencode.ai']

/** A remote failure that looks like the upstream refused the token. */
export function looksLikeAuthFailure(text: string): boolean {
  return /\b401\b|unauthori[sz]ed|invalid[_ ]token|token[^.]{0,40}expired|expired[^.]{0,40}token|authentication/i.test(
    text,
  )
}

/**
 * How the sandbox reaches the model for `entry` with `credential`, or a problem that says what the user can do. API
 * keys work for every listed provider. Of the subscription logins, only OpenAI's ChatGPT login works: the sandbox gets
 * the current access token through a secret and never the refresh token. Other subscription logins and external
 * credentials are refused.
 */
export function accessFromCredential(
  entry: ProviderEntry,
  credential: ResolvedCredential,
  now = Date.now(),
): ModelAccess {
  if (entry.keyless) return { kind: 'free' }
  if (entry.id === SUBSCRIPTION.providerID) {
    const login = subscriptionFromCredential(credential)
    if (login) {
      if (loginExpired(login, now)) throw loginDead()
      return { kind: 'subscription', login }
    }
  }
  return { kind: 'key', key: keyFromCredential(entry, credential) }
}

/**
 * Picks the API key to upload, or fails with what the user can do instead. Subscription (OAuth) logins other than
 * OpenAI's ChatGPT login (see `accessFromCredential`) are refused.
 */
export function keyFromCredential(
  entry: ProviderEntry,
  credential: ResolvedCredential,
): string {
  if (credential?.type === 'key' && credential.key.trim())
    return credential.key.trim()
  if (credential?.type === 'oauth' || credential?.type === 'external')
    throw new Problem(
      'login_unsupported',
      `Your ${entry.name} login in opencode is a subscription or account login, which Farstar sandboxes cannot use yet (its tokens cannot be shared safely). ` +
        `Use an API key instead: create one at ${entry.keyUrl}, then /connect, pick ${entry.name} and choose "API key". Supported with API keys: ${supportedList()}. Or pick one of opencode's free models, which need no key.`,
    )
  throw new Problem(
    'no_credential',
    `opencode has no ${entry.name} API key to give the sandbox. Connect one with /connect, pick ${entry.name} and choose "API key". ${CAN_RUN}`,
  )
}

export function unsupportedProvider(providerID: string): Problem {
  return new Problem(
    'provider_unsupported',
    `The model's provider "${providerID}" cannot be used in a Farstar sandbox yet. ${CAN_RUN}`,
  )
}

/** The sentence the consent question shows, once per provider (API keys). */
export function consentQuestion(entry: ProviderEntry, apiUrl: string): string {
  return (
    `To run the agent in a cloud sandbox, Farstar needs your ${entry.name} API key. ` +
    `It is stored encrypted on the Farstar server at ${apiUrl}, as a secret that is only ever sent to ${entry.host}. ` +
    `The sandbox gets a placeholder, never the key. Allow this once for ${entry.name}?`
  )
}

/** The consent question for the ChatGPT subscription, asked once and apart from the API-key questions. */
export function subscriptionQuestion(host: string, apiUrl: string): string {
  return (
    'To run the agent in a cloud sandbox with your ChatGPT subscription, Farstar needs the current access token of your ChatGPT login in opencode. ' +
    `It is stored encrypted on the Farstar server at ${apiUrl}, as a secret that is only ever sent to ${host}; the sandbox gets a placeholder. ` +
    'The refresh token never leaves this computer: opencode here keeps the login fresh and the plugin replaces the stored token when it changes. ' +
    "What the sandbox does counts against your ChatGPT plan's usage limits. Allow this once for your ChatGPT subscription?"
  )
}
