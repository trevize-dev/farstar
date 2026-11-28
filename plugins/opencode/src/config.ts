import { type ModelChoice, parseModelRef } from './models.ts'

// Plugin options, from opencode.json:
//
//   "plugins": [["opencode-farstar", { "apiUrl": "https://api.farstar.sh", "autoStopMinutes": 30 }]]
//
// Environment: FARSTAR_API_URL overrides the default API URL, FARSTAR_API_KEY gives a key and skips sign-in (for
// self-hosters and tests). An option wins over the environment.

export const DEFAULT_API_URL = 'https://api.farstar.sh'

export interface PluginConfig {
  readonly apiUrl: string
  /** A Farstar API key from the options or FARSTAR_API_KEY; sign-in is not needed then. */
  readonly apiKey: string | undefined
  /** Idle time after which a session's sandbox stops; 0 means never. */
  readonly autoStopMinutes: number
  /** Sandbox image (or provider template). Empty: the provider's default (boat's base image). */
  readonly image: string | undefined
  readonly connections: readonly string[]
  /** Hosts the sandbox may reach besides the model provider's, such as a package registry. */
  readonly allowHosts: readonly string[]
  /** `provider/model` for the sandbox's agent; default: the parent session's model, else opencode's default. */
  readonly model: ModelChoice | undefined
  /** Extra opencode config for the sandbox (merged into OPENCODE_CONFIG_CONTENT). */
  readonly remoteConfig: { readonly [key: string]: unknown }
  readonly logFile: string | undefined
  readonly disabled: boolean
}

function str(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() !== ''
    ? value.trim()
    : undefined
}

function strings(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((v): v is string => typeof v === 'string' && v.trim() !== '')
    : []
}

function plain(value: unknown): { [key: string]: unknown } {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
    ? { ...value }
    : {}
}

/** The plugin option `model`: `provider/model`, optionally `#variant`. */
export function parseModel(value: string | undefined): ModelChoice | undefined {
  return parseModelRef(value)
}

export function readConfig(
  options: { readonly [key: string]: unknown },
  env: { readonly [name: string]: string | undefined },
): PluginConfig {
  const minutes = options.autoStopMinutes
  return {
    apiUrl: (
      str(options.apiUrl) ??
      str(env.FARSTAR_API_URL) ??
      DEFAULT_API_URL
    ).replace(/\/+$/, ''),
    apiKey: str(options.apiKey) ?? str(env.FARSTAR_API_KEY),
    autoStopMinutes:
      typeof minutes === 'number' && Number.isFinite(minutes) && minutes >= 0
        ? Math.round(minutes)
        : 30,
    image: str(options.image),
    connections: strings(options.connections),
    allowHosts: strings(options.allowHosts),
    model: parseModel(str(options.model)),
    remoteConfig: plain(options.remoteConfig),
    logFile: str(options.logFile),
    disabled: options.disabled === true,
  }
}
