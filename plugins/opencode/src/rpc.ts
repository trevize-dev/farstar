import { Rpc } from '@opencode/plugin/rpc'

/** Keeps a JSON schema's literal types (what `as const` would do) for Rpc.define's inference. */
function schema<const S>(value: S): S {
  return value
}

// The `farstar` RPC: the contract between the server part and the TUI and Desktop parts. Passwords never travel in
// run views; only `endpoint` and `provision` return a session token for the remote server, for the Desktop server
// list. Methods that can fail for a reason the user must read return it as `problem` instead of throwing, so that
// the message arrives as written.

const STATUSES = schema(['starting', 'running', 'needs_input', 'idle', 'failed', 'stopped', 'ended'])

const run = schema({
  type: 'object',
  properties: {
    name: { type: 'string' },
    title: { type: 'string' },
    status: { type: 'string', enum: [...STATUSES] },
    origin: { type: 'string' },
    model: { type: 'string' },
    directory: { type: 'string' },
    localSessionID: { type: 'string' },
    remoteSessionID: { type: 'string' },
    pending: { type: 'string' },
    error: { type: 'string' },
    branch: { type: 'string' },
    hidden: { type: 'boolean' },
    createdAt: { type: 'number' },
  },
  required: ['name', 'title', 'status'],
  additionalProperties: false,
})

const problem = schema({
  type: 'object',
  properties: { code: { type: 'string' }, message: { type: 'string' } },
  required: ['code', 'message'],
  additionalProperties: false,
})

const name = schema({
  type: 'object',
  properties: { name: { type: 'string' } },
  required: ['name'],
  additionalProperties: false,
})
/** Where and with which model "New Farstar sandbox" starts (`localSessionID`, `model`, `sessionModel`: 0.3.0). */
const newSandbox = schema({
  type: 'object',
  properties: {
    directory: { type: 'string' },
    /** The local session that was open when the entry was picked. */
    localSessionID: { type: 'string' },
    /** The model the user picked in the dialog, `provider/model[#variant]`. */
    model: { type: 'string' },
    /** What the open session's model picker shows. */
    sessionModel: { type: 'string' },
  },
  additionalProperties: false,
})
const empty = schema({ type: 'object', additionalProperties: false })
const message = schema({
  type: 'object',
  properties: { message: { type: 'string' } },
  required: ['message'],
  additionalProperties: false,
})
const endpoint = schema({
  type: 'object',
  properties: {
    name: { type: 'string' },
    url: { type: 'string' },
    password: { type: 'string' },
    remoteSessionID: { type: 'string' },
    problem,
  },
  additionalProperties: false,
})

export const Farstar = Rpc.define({
  id: 'farstar',
  methods: {
    runs: {
      input: empty,
      output: {
        type: 'object',
        properties: { runs: { type: 'array', items: run } },
        required: ['runs'],
        additionalProperties: false,
      },
    },
    /** Connects to a run's server; `resume` starts a stopped sandbox (the user picked the entry). */
    endpoint: {
      input: {
        type: 'object',
        properties: { name: { type: 'string' }, resume: { type: 'boolean' } },
        required: ['name'],
        additionalProperties: false,
      },
      output: endpoint,
    },
    /** What "New Farstar sandbox" would do in `directory`: sign-in, repository, model and consent, checked. */
    prepare: {
      input: newSandbox,
      output: {
        type: 'object',
        properties: {
          repository: { type: 'string' },
          provider: { type: 'string' },
          providerName: { type: 'string' },
          model: { type: 'string' },
          consent: { type: 'string', enum: ['allow', 'deny', 'ask'] },
          question: { type: 'string' },
          /** Title of the consent dialog (0.3.0); older servers leave it out. */
          consentTitle: { type: 'string' },
          /** What to say when the user said no before (0.3.0). */
          denied: { type: 'string' },
          /** Where the model came from: argument, option, session or default (0.3.0). */
          source: { type: 'string' },
          /** How the sandbox reaches the model: free, key or subscription (0.3.0). */
          access: { type: 'string' },
          /** The models a sandbox can run now, for the model choice (0.3.0). */
          models: {
            type: 'array',
            items: {
              type: 'object',
              properties: {
                model: { type: 'string' },
                name: { type: 'string' },
                access: { type: 'string' },
              },
              required: ['model', 'name', 'access'],
              additionalProperties: false,
            },
          },
          autoStopMinutes: { type: 'number' },
          problem,
        },
        additionalProperties: false,
      },
    },
    provision: { input: newSandbox, output: endpoint },
    consent: {
      input: {
        type: 'object',
        properties: {
          provider: { type: 'string' },
          allow: { type: 'boolean' },
        },
        required: ['provider', 'allow'],
        additionalProperties: false,
      },
      output: message,
    },
    /** A Desktop window opened the session that `/farstar open` asked for. */
    opened: { input: name, output: message },
    /** Leaves the run out of the Desktop server list (the user removed its entry). */
    forget: { input: name, output: message },
    bringBack: { input: name, output: message },
    stop: { input: name, output: message },
    end: { input: name, output: message },
  },
  events: {
    updated: { schema: run },
    notice: {
      schema: {
        type: 'object',
        properties: { sessionID: { type: 'string' }, text: { type: 'string' } },
        required: ['sessionID', 'text'],
        additionalProperties: false,
      },
    },
    /** `/farstar open NAME`, typed in local session `sessionID`. */
    open: {
      schema: {
        type: 'object',
        properties: { name: { type: 'string' }, sessionID: { type: 'string' }, directory: { type: 'string' } },
        required: ['name', 'sessionID', 'directory'],
        additionalProperties: false,
      },
    },
  },
})

export type RunStatusView = (typeof STATUSES)[number]

/** What the TUI and Desktop parts see of a run. */
export type RunView = {
  name: string
  title: string
  status: RunStatusView
  origin?: string
  model?: string
  directory?: string
  localSessionID?: string
  remoteSessionID?: string
  pending?: string
  error?: string
  branch?: string
  hidden?: boolean
  createdAt?: number
}

export interface ProblemView {
  readonly code: string
  readonly message: string
}

function str(value: unknown): string | undefined {
  return typeof value === 'string' && value !== '' ? value : undefined
}

function get(value: unknown, key: string): unknown {
  return typeof value === 'object' && value !== null
    ? Reflect.get(value, key)
    : undefined
}

function statusOf(value: unknown): RunStatusView | undefined {
  return STATUSES.find((s) => s === value)
}

export function toRunView(value: unknown): RunView | undefined {
  const status = statusOf(get(value, 'status'))
  const name = str(get(value, 'name'))
  const title = get(value, 'title')
  if (!name || typeof title !== 'string' || !status) return undefined
  const view: RunView = { name, title, status }
  const keys: ReadonlyArray<
    | 'origin'
    | 'model'
    | 'directory'
    | 'localSessionID'
    | 'remoteSessionID'
    | 'pending'
    | 'error'
    | 'branch'
  > = [
    'origin',
    'model',
    'directory',
    'localSessionID',
    'remoteSessionID',
    'pending',
    'error',
    'branch',
  ]
  for (const key of keys) {
    const v = str(get(value, key))
    if (v) view[key] = v
  }
  if (get(value, 'hidden') === true) view.hidden = true
  const createdAt = get(value, 'createdAt')
  if (typeof createdAt === 'number') view.createdAt = createdAt
  return view
}

export function runViews(value: unknown): RunView[] {
  const runs = get(value, 'runs')
  return Array.isArray(runs)
    ? runs.map(toRunView).filter((r): r is RunView => r !== undefined)
    : []
}

export function messageOf(value: unknown): string {
  return str(get(value, 'message')) ?? ''
}

export function problemOf(value: unknown): ProblemView | undefined {
  const p = get(value, 'problem')
  const code = str(get(p, 'code'))
  const msg = str(get(p, 'message'))
  return code && msg ? { code, message: msg } : undefined
}

export interface EndpointView {
  readonly name: string
  readonly url: string
  readonly password: string
  readonly remoteSessionID?: string
}

/** A usable endpoint from `endpoint` or `provision`, or the problem the user must read. */
export function endpointOf(value: unknown): EndpointView | ProblemView {
  const p = problemOf(value)
  if (p) return p
  const nm = str(get(value, 'name'))
  const url = str(get(value, 'url'))
  const password = str(get(value, 'password'))
  if (!nm || !url || !password)
    return {
      code: 'other',
      message: 'Farstar returned no address for the sandbox.',
    }
  const remote = str(get(value, 'remoteSessionID'))
  return {
    name: nm,
    url,
    password,
    ...(remote ? { remoteSessionID: remote } : {}),
  }
}

export function isProblem<T extends object>(value: T | ProblemView): value is ProblemView {
  return 'code' in value
}

export interface Prepared {
  readonly repository: string
  readonly provider: string
  readonly providerName: string
  readonly model: string
  readonly consent: 'allow' | 'deny' | 'ask'
  readonly question: string
  /** Title of the consent dialog; empty from a 0.2 server part. */
  readonly consentTitle: string
  /** What to say when consent was denied before; empty from a 0.2 server part. */
  readonly denied: string
  /** Where the model came from: argument, option, session or default; empty from a 0.2 server part. */
  readonly source: string
  /** How the sandbox reaches the model: free, key or subscription; empty from a 0.2 server part. */
  readonly access: string
  /** The models a sandbox can run now; empty from a 0.2 server part. */
  readonly models: readonly RunnableModel[]
  readonly autoStopMinutes: number
}

/** A model "New Farstar sandbox" can start with. */
export interface RunnableModel {
  readonly model: string
  readonly name: string
  readonly access: string
}

function runnableOf(value: unknown): RunnableModel[] {
  if (!Array.isArray(value)) return []
  return value.flatMap((item: unknown) => {
    const model = str(get(item, 'model'))
    if (!model) return []
    return [{ model, name: str(get(item, 'name')) ?? model, access: str(get(item, 'access')) ?? '' }]
  })
}

/** The answer of `prepare`, or the problem the user must read. */
export function preparedOf(value: unknown): Prepared | ProblemView {
  const p = problemOf(value)
  if (p) return p
  const provider = str(get(value, 'provider'))
  const consent = get(value, 'consent')
  if (!provider || (consent !== 'allow' && consent !== 'deny' && consent !== 'ask'))
    return { code: 'other', message: 'Farstar could not check this repository.' }
  const minutes = get(value, 'autoStopMinutes')
  return {
    repository: str(get(value, 'repository')) ?? '',
    provider,
    providerName: str(get(value, 'providerName')) ?? provider,
    model: str(get(value, 'model')) ?? '',
    consent,
    question: str(get(value, 'question')) ?? '',
    consentTitle: str(get(value, 'consentTitle')) ?? '',
    denied: str(get(value, 'denied')) ?? '',
    source: str(get(value, 'source')) ?? '',
    access: str(get(value, 'access')) ?? '',
    models: runnableOf(get(value, 'models')),
    autoStopMinutes: typeof minutes === 'number' ? minutes : 30,
  }
}

export function isPrepared(value: Prepared | ProblemView): value is Prepared {
  return 'consent' in value
}
