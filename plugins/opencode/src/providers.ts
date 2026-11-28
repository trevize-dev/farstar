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

/** A stored credential as opencode's integration API resolves it. */
export type ResolvedCredential =
  | { readonly type: 'key'; readonly key: string }
  | { readonly type: 'oauth' }
  | { readonly type: 'external' }
  | undefined

/**
 * Picks the API key to upload, or fails with what the user can do instead. Subscription (OAuth) logins are refused:
 * their refresh tokens rotate and must not be copied anywhere.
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
        `Use an API key instead: create one at ${entry.keyUrl}, then /connect, pick ${entry.name} and choose "API key". Supported with API keys: ${supportedList()}.`,
    )
  throw new Problem(
    'no_credential',
    `opencode has no ${entry.name} API key to give the sandbox. Connect one with /connect, pick ${entry.name} and choose "API key".`,
  )
}

export function unsupportedProvider(providerID: string): Problem {
  return new Problem(
    'provider_unsupported',
    `The model's provider "${providerID}" cannot be used in a Farstar sandbox yet. Pick a model from ${supportedList()} with an API key, or set the plugin option "model".`,
  )
}

/** The sentence the consent question shows, once per provider. */
export function consentQuestion(entry: ProviderEntry, apiUrl: string): string {
  return (
    `To run the agent in a cloud sandbox, Farstar needs your ${entry.name} API key. ` +
    `It is stored encrypted on the Farstar server at ${apiUrl}, as a secret that is only ever sent to ${entry.host}. ` +
    `The sandbox gets a placeholder, never the key. Allow this once for ${entry.name}?`
  )
}
