import { Rpc } from '@opencode/plugin/rpc'

/** Keeps a JSON schema's literal types (what `as const` would do) for Rpc.define's inference. */
function schema<const S>(value: S): S {
  return value
}

// The `farstar` RPC: the contract between the server part and the TUI and Desktop parts. Passwords never travel in
// run views; only `endpoint` returns one, for the Desktop server list.

const run = schema({
  type: 'object',
  properties: {
    name: { type: 'string' },
    title: { type: 'string' },
    status: {
      type: 'string',
      enum: [
        'starting',
        'running',
        'needs_input',
        'idle',
        'failed',
        'stopped',
        'ended',
      ],
    },
    origin: { type: 'string' },
    model: { type: 'string' },
    childSessionID: { type: 'string' },
    parentSessionID: { type: 'string' },
    remoteSessionID: { type: 'string' },
    pending: { type: 'string' },
    error: { type: 'string' },
    branch: { type: 'string' },
    createdAt: { type: 'number' },
  },
  required: ['name', 'title', 'status'],
  additionalProperties: false,
})

const name = schema({
  type: 'object',
  properties: { name: { type: 'string' } },
  required: ['name'],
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
  },
  required: ['name', 'url', 'password'],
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
    endpoint: { input: name, output: endpoint },
    provision: { input: empty, output: endpoint },
    bringBack: { input: name, output: message },
    stop: { input: name, output: message },
    end: { input: name, output: message },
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
    start: {
      input: {
        type: 'object',
        properties: {
          task: { type: 'string' },
          parentSessionID: { type: 'string' },
        },
        required: ['task'],
        additionalProperties: false,
      },
      output: message,
    },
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
    consent: {
      schema: {
        type: 'object',
        properties: {
          provider: { type: 'string' },
          name: { type: 'string' },
          question: { type: 'string' },
        },
        required: ['provider', 'name', 'question'],
        additionalProperties: false,
      },
    },
  },
})

/** What the TUI and Desktop parts see of a run. */
export type RunView = {
  name: string
  title: string
  status:
    | 'starting'
    | 'running'
    | 'needs_input'
    | 'idle'
    | 'failed'
    | 'stopped'
    | 'ended'
  origin?: string
  model?: string
  childSessionID?: string
  parentSessionID?: string
  remoteSessionID?: string
  pending?: string
  error?: string
  branch?: string
  createdAt?: number
}

const statuses = [
  'starting',
  'running',
  'needs_input',
  'idle',
  'failed',
  'stopped',
  'ended',
]

function str(value: unknown): string | undefined {
  return typeof value === 'string' && value !== '' ? value : undefined
}

export function toRunView(value: unknown): RunView | undefined {
  if (typeof value !== 'object' || value === null) return undefined
  const get = (key: string): unknown => Reflect.get(value, key)
  const status = get('status')
  const name = str(get('name'))
  const title = get('title')
  if (
    !name ||
    typeof title !== 'string' ||
    typeof status !== 'string' ||
    !statuses.includes(status)
  )
    return undefined
  const view: RunView = { name, title, status: statusOf(status) }
  const keys: ReadonlyArray<'origin' | 'model' | 'childSessionID' | 'parentSessionID' | 'remoteSessionID' | 'pending' | 'error' | 'branch'> = [
    'origin',
    'model',
    'childSessionID',
    'parentSessionID',
    'remoteSessionID',
    'pending',
    'error',
    'branch',
  ]
  for (const key of keys) {
    const v = str(get(key))
    if (v) view[key] = v
  }
  const createdAt = get('createdAt')
  if (typeof createdAt === 'number') view.createdAt = createdAt
  return view
}

function statusOf(status: string): RunView['status'] {
  switch (status) {
    case 'starting':
    case 'running':
    case 'needs_input':
    case 'idle':
    case 'failed':
    case 'stopped':
      return status
    default:
      return 'ended'
  }
}

export function runViews(value: unknown): RunView[] {
  if (typeof value !== 'object' || value === null) return []
  const runs: unknown = Reflect.get(value, 'runs')
  return Array.isArray(runs)
    ? runs.map(toRunView).filter((r): r is RunView => r !== undefined)
    : []
}

export function messageOf(value: unknown): string {
  if (typeof value !== 'object' || value === null) return ''
  const m: unknown = Reflect.get(value, 'message')
  return typeof m === 'string' ? m : ''
}
