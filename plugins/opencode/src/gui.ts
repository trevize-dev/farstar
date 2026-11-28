// Desktop part (OpenCode Desktop only; built into dist/gui-experimental.cjs by `bun run build:gui`). It is an
// experimental extra and kept apart from everything else: every call is guarded, so a failure here can only cost
// the Desktop extras, never the cloud subagent, the commands or the TUI.
//
// - "New Farstar sandbox" is a server entry that is `stopped` until the user opens it: only then is a sandbox
//   created, with the repository and its opencode server (`connect()`), and the entry becomes that server.
// - Each run that has a remote session is listed as a server, reached through the plugin's local forward with the
//   server's password; it is connected lazily too, so listing costs nothing.
// - Notifications when a run needs input, finishes or fails.
import { Plugin, Server, type ServerState } from '@opencode/plugin/gui'
import { createSignal } from 'solid-js'

import { Farstar, type RunView, runViews, toRunView } from './rpc.ts'

const NEW_ENTRY = 'new'

interface Endpoint {
  readonly url: string
  readonly password: string
}

function endpointOf(
  value: unknown,
): (Endpoint & { name: string; remoteSessionID?: string }) | undefined {
  if (typeof value !== 'object' || value === null) return undefined
  const name: unknown = Reflect.get(value, 'name')
  const url: unknown = Reflect.get(value, 'url')
  const password: unknown = Reflect.get(value, 'password')
  const remote: unknown = Reflect.get(value, 'remoteSessionID')
  if (
    typeof name !== 'string' ||
    typeof url !== 'string' ||
    typeof password !== 'string'
  )
    return undefined
  return {
    name,
    url,
    password,
    ...(typeof remote === 'string' && remote
      ? { remoteSessionID: remote }
      : {}),
  }
}

const READY: ServerState = 'ready'
const STOPPED: ServerState = 'stopped'

export default Plugin.define({
  setup(ctx) {
    const [runs, setRuns] = createSignal<readonly RunView[]>([])
    const [loaded, setLoaded] = createSignal(false)
    const [endpoints, setEndpoints] = createSignal<{
      readonly [name: string]: Endpoint
    }>({})
    const [provisioned, setProvisioned] = createSignal<
      (Endpoint & { name: string }) | undefined
    >(undefined)
    const guard = (what: string, fn: () => void) => {
      try {
        fn()
      } catch (error) {
        console.warn(`farstar: ${what} failed`, error)
      }
    }

    const farstar = () => ctx.client.rpc(Farstar)
    const upsert = (run: RunView) =>
      setRuns((list) => [...list.filter((r) => r.name !== run.name), run])

    void farstar()
      .runs({})
      .then((result: unknown) => setRuns(runViews(result)))
      .catch((error: unknown) =>
        console.warn('farstar: listing runs failed', error),
      )
      .finally(() => setLoaded(true))

    const seen = new Map<string, string>()
    const onRun = (run: RunView) =>
      guard('notification', () => {
        upsert(run)
        const before = seen.get(run.name)
        seen.set(run.name, run.status)
        if (before === run.status) return
        const title =
          run.status === 'needs_input'
            ? `${run.title} needs your input`
            : run.status === 'idle' && before
              ? `${run.title} finished`
              : run.status === 'failed'
                ? `${run.title} failed`
                : ''
        if (!title) return
        ctx.toast.show({
          variant: run.status === 'failed' ? 'error' : 'default',
          title,
        })
        void ctx.attention.notify({
          title,
          id: `${run.name}:${run.status}`,
          variant: run.status === 'failed' ? 'error' : 'default',
        })
      })
    let stopUpdated: () => void = () => {}
    guard('events', () => {
      stopUpdated = farstar().events.on('updated', (event) => {
        const run = toRunView(event.data)
        if (run) onRun(run)
      })
    })

    guard('notices', () => {
      const stop = farstar().events.on('notice', (event) => {
        const data: unknown = event.data
        const text: unknown = typeof data === 'object' && data !== null ? Reflect.get(data, 'text') : undefined
        if (typeof text === 'string') guard('notice', () => ctx.toast.show({ variant: 'default', title: 'Farstar', description: text }))
      })
      const previous = stopUpdated
      stopUpdated = () => {
        previous()
        stop()
      }
    })

    const connectRun = async (name: string): Promise<boolean> => {
      try {
        const ep = endpointOf(await farstar().endpoint({ name }))
        if (!ep) return false
        setEndpoints((all) => ({
          ...all,
          [name]: { url: ep.url, password: ep.password },
        }))
        return true
      } catch (error) {
        console.warn('farstar: connecting to the sandbox failed', error)
        return false
      }
    }

    guard('server list', () =>
      ctx.add(
        Server,
        (): Server => ({
          ready: loaded(),
          entries: [
            ...runs()
              .filter((run) => run.remoteSessionID && run.status !== 'ended')
              .map((run) => {
                const ep = endpoints()[run.name]
                return {
                  id: run.name,
                  name: `☁ ${run.title}`,
                  label: 'Farstar',
                  state: ep ? READY : STOPPED,
                  ...(ep
                    ? { http: { url: ep.url, password: ep.password } }
                    : {}),
                  connect: () => connectRun(run.name),
                  reconnect: async () => {
                    await connectRun(run.name)
                    const next = endpoints()[run.name]
                    if (!next)
                      throw new Error('the sandbox could not be reached')
                    return next
                  },
                }
              }),
            {
              id: NEW_ENTRY,
              name: 'New Farstar sandbox',
              label: 'Farstar',
              state: provisioned() ? READY : STOPPED,
              ...(provisioned()
                ? {
                    http: {
                      url: provisioned()?.url ?? '',
                      password: provisioned()?.password,
                    },
                  }
                : {}),
              // Only now is a sandbox created: listing the entry costs nothing.
              connect: async () => {
                try {
                  const ep = endpointOf(await farstar().provision({}))
                  if (!ep) return false
                  setProvisioned(ep)
                  return true
                } catch (error) {
                  ctx.toast.show({
                    variant: 'error',
                    title: `Farstar: ${error instanceof Error ? error.message : String(error)}`,
                  })
                  return false
                }
              },
            },
          ],
        }),
      ),
    )

    return () => stopUpdated()
  },
})
