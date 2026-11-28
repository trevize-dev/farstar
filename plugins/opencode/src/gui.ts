// Desktop part (OpenCode Desktop only; built into dist/gui-experimental.cjs by `bun run build:gui`). The GUI plugin
// API is experimental, so this part is kept apart from everything else and every call is guarded: a failure here can
// only cost the Desktop extras, never the tools, the commands or the TUI.
//
// Each Farstar run is a server entry: the sandbox's own opencode server, reached through a local port forward that
// the server part keeps open, authenticated with a pairing session token (never the server's own password, and never
// shown). Opening the entry shows the remote opencode natively: its sessions, model picker, history and permission
// prompts. "New Farstar sandbox" creates a sandbox only when the user picks it.
//
// Entry states: `stopped` (the sandbox is stopped, or this app has not connected yet: picking the entry starts it),
// `starting` (connecting or creating), `ready`, `failed` (the reason is on the entry's cover and in a toast).
import {
  Command,
  MenuItem,
  Plugin,
  Server,
  type ServerEntry,
  TitlebarItem,
} from '@opencode/plugin/gui'
import { createEffect, createSignal } from 'solid-js'

import { type Conn, entryState, listedRuns } from './entries.ts'
import {
  Farstar,
  type ProblemView,
  type RunView,
  endpointOf,
  isProblem,
  preparedOf,
  runViews,
  toRunView,
} from './rpc.ts'

export default Plugin.define({
  setup(ctx) {
    const [runs, setRuns] = createSignal<readonly RunView[]>([])
    const [loaded, setLoaded] = createSignal(false)
    const [conns, setConns] = createSignal<{ readonly [name: string]: Conn }>(
      {},
    )
    const [fresh, setFresh] = createSignal<Conn>({ state: 'stopped' })
    const guard = (what: string, fn: () => void) => {
      try {
        fn()
      } catch (error) {
        console.warn(`farstar: ${what} failed`, error)
      }
    }
    const farstar = () => ctx.client.rpc(Farstar)
    const serverKey = (name: string) => `${ctx.id}:${name}`
    const setConn = (name: string, conn: Conn | undefined) =>
      setConns((all) => {
        const next = { ...all }
        if (conn) next[name] = conn
        else delete next[name]
        return next
      })
    const upsert = (run: RunView) =>
      setRuns((list) => {
        const next = [...list.filter((r) => r.name !== run.name), run]
        remember(next)
        return next
      })
    const runNamed = (name: string) => runs().find((r) => r.name === name)
    const where = (run: RunView | undefined) =>
      run?.directory ? { location: { directory: run.directory } } : {}
    const fail = (title: string, problem: ProblemView) =>
      guard('toast', () =>
        ctx.toast.show({
          variant: 'error',
          title,
          description: problem.message,
        }),
      )

    /** Connects this window to a run's server. `resume` starts a stopped sandbox: only when the user asked. */
    const connectRun = async (
      name: string,
      resume: boolean,
    ): Promise<boolean> => {
      const run = runNamed(name)
      setConn(name, { state: 'starting' })
      try {
        const ep = endpointOf(
          await farstar().endpoint({ name, resume }, where(run)),
        )
        if (isProblem(ep)) {
          if (ep.code === 'stopped' && !resume) setConn(name, undefined)
          else {
            setConn(name, { state: 'failed', reason: ep.message })
            if (resume) fail(`Farstar: ${run?.title ?? name}`, ep)
          }
          return false
        }
        setConn(name, { state: 'ready', url: ep.url, password: ep.password })
        return true
      } catch (error) {
        const reason = error instanceof Error ? error.message : String(error)
        setConn(name, { state: 'failed', reason })
        if (resume)
          fail(`Farstar: ${run?.title ?? name}`, {
            code: 'other',
            message: reason,
          })
        return false
      }
    }

    // The last list this window saw, without secrets: when the server part cannot answer at startup, the entries
    // stay listed (stopped) instead of the host forgetting them and closing their tabs.
    const CACHE = 'farstar.runs.v1'
    const cached = (): RunView[] => {
      try {
        return runViews({
          runs: JSON.parse(globalThis.localStorage?.getItem(CACHE) ?? '[]'),
        })
      } catch {
        return []
      }
    }
    const remember = (list: readonly RunView[]) => {
      try {
        globalThis.localStorage?.setItem(
          CACHE,
          JSON.stringify(listedRuns(list)),
        )
      } catch {
        // A cache only.
      }
    }

    const load = async () => {
      // The server part loads lazily after the app starts; give it a few tries before falling back to the cache.
      for (let attempt = 0; attempt < 8; attempt++) {
        try {
          const list = runViews(await farstar().runs({}))
          setRuns(list)
          remember(list)
          setLoaded(true)
          // After the app (or its server) restarted: reconnect what runs, without starting stopped sandboxes.
          for (const run of listedRuns(list))
            if (
              run.status !== 'stopped' &&
              run.status !== 'starting' &&
              !conns()[run.name]
            )
              void connectRun(run.name, false)
          return
        } catch (error) {
          console.warn('farstar: listing runs failed', error)
          await new Promise((resolve) =>
            setTimeout(resolve, Math.min(4000, 500 * 2 ** attempt)),
          )
        }
      }
      setRuns(cached())
      setLoaded(true)
    }
    void load()

    // Notifications for delegated tasks; a click opens the remote session.
    const seen = new Map<string, string>()
    const notify = (run: RunView) =>
      guard('notification', () => {
        const before = seen.get(run.name)
        seen.set(run.name, run.status)
        if (
          before === run.status ||
          run.origin === 'desktop' ||
          before === undefined
        )
          return
        const title =
          run.status === 'needs_input'
            ? `${run.title} needs your input`
            : run.status === 'idle' && before === 'running'
              ? `${run.title} finished`
              : run.status === 'failed'
                ? `${run.title} failed`
                : ''
        if (!title) return
        const variant = run.status === 'failed' ? 'error' : 'default'
        ctx.toast.show({
          variant,
          title,
          ...(run.error ? { description: run.error } : {}),
        })
        void ctx.attention.notify({
          title,
          ...(run.pending ? { message: run.pending } : {}),
          id: `${run.name}:${run.status}:${Date.now() >> 16}`,
          variant,
          ...(run.remoteSessionID
            ? {
                session: {
                  server: serverKey(run.name),
                  id: run.remoteSessionID,
                },
              }
            : {}),
        })
      })

    const stops: Array<() => void> = []
    guard('events', () => {
      stops.push(
        farstar().events.on('updated', (event) => {
          const run = toRunView(event.data)
          if (!run) return
          const before = runNamed(run.name)
          if (!before) seen.set(run.name, run.status)
          upsert(run)
          notify(run)
          // The sandbox stopped (idle) or the session ended: this window's connection is gone with it.
          if (run.status === 'stopped' || run.status === 'ended')
            setConn(run.name, undefined)
          // A run delegated from this machine got its remote session: connect, so its entry is ready.
          else if (run.remoteSessionID && !conns()[run.name])
            void connectRun(run.name, false)
        }),
      )
      stops.push(
        farstar().events.on('notice', (event) => {
          const text =
            typeof event.data.text === 'string' ? event.data.text : ''
          if (text)
            guard('notice', () =>
              ctx.toast.show({
                variant: 'default',
                title: 'Farstar',
                description: text,
                duration: 10_000,
              }),
            )
        }),
      )
      // `/farstar open NAME` in a session this window shows: open the run's session as a tab.
      stops.push(
        farstar().events.on('open', (event) => {
          const name =
            typeof event.data.name === 'string' ? event.data.name : ''
          const sessionID =
            typeof event.data.sessionID === 'string' ? event.data.sessionID : ''
          // The ack goes to the plugin instance that waits for it: the one of the command's location.
          const directory =
            typeof event.data.directory === 'string' ? event.data.directory : ''
          if (!name || !ctx.sessions.list().some((s) => s.id === sessionID))
            return
          void (async () => {
            await farstar()
              .opened({ name }, directory ? { location: { directory } } : {})
              .catch(() => undefined)
            const run =
              runNamed(name) ??
              runViews(await farstar().runs({})).find((r) => r.name === name) ??
              undefined
            if (!run?.remoteSessionID) return
            upsert({ ...run, hidden: false })
            if (
              conns()[name]?.state !== 'ready' &&
              !(await connectRun(name, true))
            )
              return
            ctx.tabs.open(
              { server: serverKey(name), id: run.remoteSessionID },
              { focus: true },
            )
          })().catch((error: unknown) =>
            console.warn('farstar: open failed', error),
          )
        }),
      )
    })

    /** The repository for a new sandbox: the routed session's project, else one the user types. */
    const chooseDirectory = async (): Promise<string | undefined> => {
      const current = ctx.sessions.current()
      const here = current?.listedProject?.worktree ?? current?.directory
      if (here) return here
      const last = runs().find((r) => r.directory)?.directory
      const typed = () =>
        ctx.dialogs.prompt({
          title: 'New Farstar sandbox',
          description: 'Path of the local git repository the sandbox should get.',
          placeholder: '/path/to/repository',
          ...(last ? { value: last } : {}),
          submit: 'Continue',
        })
      // The projects opencode already knows, newest first; only git repositories can be sent to a sandbox.
      const projects = await ctx.client.project
        .list()
        .then((list) =>
          list
            .filter((project) => project.vcs && project.canonical !== '/')
            .sort((x, y) => y.time.active - x.time.active),
        )
        .catch(() => [])
      if (projects.length === 0) return typed()
      const OTHER = ''
      const picked = await ctx.dialogs.select({
        title: 'Repository for the Farstar sandbox',
        placeholder: 'Search projects',
        ...(last && projects.some((p) => p.canonical === last)
          ? { current: last }
          : {}),
        options: [
          ...projects.map((project) => ({
            title:
              project.name ||
              project.canonical.split('/').filter(Boolean).pop() ||
              project.canonical,
            value: String(project.canonical),
            description: String(project.canonical),
            group: 'Projects',
          })),
          {
            title: 'Other folder…',
            value: OTHER,
            description: 'Type the path of a git repository',
            group: 'Other',
          },
        ],
      })
      if (picked === undefined) return undefined
      return picked === OTHER ? typed() : picked
    }

    /**
     * The local session open when the entry is picked, and the model its picker shows: the sandbox runs that model
     * unless the plugin option says otherwise. A session on a Farstar sandbox's own server is not a local session.
     */
    const openSession = (): { localSessionID?: string; sessionModel?: string } => {
      const current = ctx.sessions.current()
      if (!current || current.server.id.startsWith(`${ctx.id}:`)) return {}
      const picked = ctx.screen.current()?.composer.model()
      return {
        localSessionID: current.id,
        ...(picked
          ? {
              sessionModel: `${picked.providerID}/${picked.modelID}${picked.variant ? `#${picked.variant}` : ''}`,
            }
          : {}),
      }
    }

    const accessLabel = (access: string): string =>
      access === 'subscription'
        ? 'ChatGPT subscription'
        : access === 'free'
          ? 'free model'
          : access === 'key'
            ? 'API key'
            : ''

    /** "New Farstar sandbox": checks, asks, creates the sandbox, lists it and opens its session. */
    const provision = async (): Promise<boolean> => {
      const directory = await chooseDirectory()
      if (!directory) return false
      const location = { location: { directory } }
      const session = openSession()
      let prepared = preparedOf(
        await farstar().prepare({ directory, ...session }, location),
      )
      if (isProblem(prepared)) {
        await ctx.dialogs.alert({
          title: 'Farstar',
          description: prepared.message,
        })
        return false
      }
      // The model: the session's (or the plugin option's), which the user may change among those a sandbox can run.
      let model = prepared.model
      if (prepared.models.length > 1) {
        const current = prepared.model
        const source =
          prepared.source === 'option'
            ? 'plugin option'
            : prepared.source === 'session'
              ? 'this session'
              : 'default'
        const picked = await ctx.dialogs.select({
          title: 'Model for the Farstar sandbox',
          placeholder: 'Search models',
          current,
          options: [
            ...prepared.models.filter((m) => m.model === current),
            ...prepared.models.filter((m) => m.model !== current),
          ].map((m) => ({
            title: m.model === current ? `${m.name} (${source})` : m.name,
            value: m.model,
            description: `${m.model} · ${accessLabel(m.access)}`,
            group: m.model === current ? 'Current' : accessLabel(m.access) || 'Other',
          })),
        })
        if (picked === undefined) return false
        if (picked !== current) {
          model = picked
          prepared = preparedOf(
            await farstar().prepare(
              { directory, ...session, model: picked },
              location,
            ),
          )
          if (isProblem(prepared)) {
            await ctx.dialogs.alert({
              title: 'Farstar',
              description: prepared.message,
            })
            return false
          }
        }
      }
      const { provider, providerName, autoStopMinutes: minutes } = prepared
      if (prepared.consent === 'deny') {
        await ctx.dialogs.alert({
          title: 'Farstar',
          description:
            prepared.denied ||
            `You chose not to give Farstar your ${providerName} API key, so a sandbox cannot reach the model. /farstar allow ${provider} changes that.`,
        })
        return false
      }
      if (prepared.consent === 'ask') {
        const allow = await ctx.dialogs.confirm({
          title:
            prepared.consentTitle ||
            `Share your ${providerName} API key with Farstar?`,
          description: prepared.question,
          confirm: 'Allow',
        })
        await farstar().consent({ provider, allow }, location)
        if (!allow) return false
      }
      const ok = await ctx.dialogs.confirm({
        title: 'Start a Farstar sandbox?',
        description:
          `A cloud sandbox gets a copy of ${prepared.repository || directory} and runs opencode with ${prepared.model || 'your model'}${prepared.access ? ` (${accessLabel(prepared.access)})` : ''}. ` +
          (prepared.access === 'subscription' ? "Its model use counts against your ChatGPT plan's limits. " : '') +
          'It runs on your own boat account and costs money while it runs; ' +
          (minutes
            ? `it stops by itself after ${minutes} minutes idle.`
            : 'it never stops by itself (autoStopMinutes is 0).'),
        confirm: 'Start sandbox',
      })
      if (!ok) return false
      setFresh({ state: 'starting' })
      const toast = ctx.toast.show({
        variant: 'loading',
        title: 'Starting a Farstar sandbox…',
        persistent: true,
      })
      try {
        const ep = endpointOf(
          await farstar().provision(
            {
              directory,
              ...(session.localSessionID
                ? { localSessionID: session.localSessionID }
                : {}),
              model,
            },
            location,
          ),
        )
        if (isProblem(ep)) {
          setFresh({ state: 'failed', reason: ep.message })
          fail('Farstar sandbox failed', ep)
          return false
        }
        setFresh({ state: 'stopped' })
        const listed = runViews(await farstar().runs({})).find(
          (r) => r.name === ep.name,
        )
        upsert(
          listed ?? {
            name: ep.name,
            title: 'Farstar sandbox',
            status: 'idle',
            origin: 'desktop',
            directory,
            ...(ep.remoteSessionID
              ? { remoteSessionID: ep.remoteSessionID }
              : {}),
          },
        )
        setConn(ep.name, { state: 'ready', url: ep.url, password: ep.password })
        const sessionID = ep.remoteSessionID
        if (sessionID)
          queueMicrotask(() =>
            guard('open tab', () =>
              ctx.tabs.open(
                { server: serverKey(ep.name), id: sessionID },
                { focus: true },
              ),
            ),
          )
        ctx.toast.show({
          variant: 'success',
          title: `Farstar sandbox ${ep.name} is ready`,
        })
        // The new sandbox is its own entry; this one stays the "new" button.
        return false
      } finally {
        toast.dismiss()
      }
    }

    /** What the routed session shows while its entry is not ready. */
    const cover = (
      conn: () => Conn | undefined,
      run: () => RunView | undefined,
    ) => {
      const box = document.createElement('div')
      box.style.cssText =
        'display:flex;flex-direction:column;align-items:center;justify-content:center;gap:8px;height:100%;padding:24px;text-align:center;opacity:0.85'
      const head = document.createElement('div')
      head.style.fontWeight = '600'
      const body = document.createElement('div')
      body.style.maxWidth = '36em'
      box.append(head, body)
      createEffect(
        () => ({ c: conn(), r: run() }),
        ({ c, r }) => {
          const state = r ? entryState(r, c) : (c?.state ?? 'stopped')
          head.textContent =
            state === 'starting'
              ? 'Starting the Farstar sandbox…'
              : state === 'failed'
                ? 'The Farstar sandbox could not be reached'
                : 'The Farstar sandbox is stopped'
          body.textContent =
            state === 'failed'
              ? (c?.reason ?? r?.error ?? 'Unknown error.')
              : state === 'starting'
                ? 'This takes a moment when the sandbox was stopped.'
                : 'Open this server again to start it. Its disk and sessions are kept.'
        },
      )
      return box
    }

    // Ways to start a sandbox that do not depend on finding the entry in the server list: a titlebar button, the
    // command palette (and `/farstar-new` in the composer) and the Add server menu. All run the same flow.
    const startNew = () => {
      if (fresh().state === 'starting') return
      void provision().catch((error: unknown) => {
        const message = error instanceof Error ? error.message : String(error)
        setFresh({ state: 'failed', reason: message })
        fail('Farstar sandbox failed', { code: 'other', message })
      })
    }
    guard('titlebar', () =>
      ctx.add(
        TitlebarItem,
        (): TitlebarItem => ({
          id: 'new',
          label: 'Farstar sandbox',
          title: 'Start a session in a new Farstar cloud sandbox',
          icon: 'cloud-upload',
          busy: fresh().state === 'starting',
          run: startNew,
        }),
      ),
    )
    guard('command', () =>
      ctx.add(Command, {
        id: 'new',
        title: 'New Farstar sandbox session',
        description: 'Run a session for this project in a cloud sandbox',
        keywords: 'farstar cloud sandbox remote boat',
        group: 'Farstar',
        section: 'session',
        slash: { name: 'farstar-new' },
        featured: true,
        run: startNew,
      }),
    )
    guard('add server menu', () =>
      ctx.add(MenuItem, {
        menu: 'server.add',
        id: 'new',
        title: 'New Farstar sandbox',
        run: startNew,
      }),
    )

    guard('server list', () =>
      ctx.add(
        Server,
        (): Server => ({
          ready: loaded(),
          entries: [
            ...listedRuns(runs()).map((run): ServerEntry => {
              const conn = conns()[run.name]
              const state = entryState(run, conn)
              return {
                id: run.name,
                name: `☁ ${run.title}`,
                label: 'Farstar',
                state,
                ...(state === 'ready' && conn?.url
                  ? {
                      http: {
                        url: conn.url,
                        ...(conn.password ? { password: conn.password } : {}),
                      },
                    }
                  : {}),
                connect: () => connectRun(run.name, true),
                // The forward or the sandbox went away. Never starts a stopped sandbox: that waits for the user.
                reconnect: async (signal) => {
                  const ep = endpointOf(
                    await farstar().endpoint(
                      { name: run.name, resume: false },
                      { ...where(run), signal },
                    ),
                  )
                  if (isProblem(ep)) {
                    setConn(
                      run.name,
                      ep.code === 'stopped'
                        ? undefined
                        : { state: 'failed', reason: ep.message },
                    )
                    throw new Error(ep.message)
                  }
                  setConn(run.name, {
                    state: 'ready',
                    url: ep.url,
                    password: ep.password,
                  })
                  return { url: ep.url, password: ep.password }
                },
                // The user removed the entry: list it no more. The session and its sandbox stay (/farstar end ends them).
                remove: async () => {
                  setRuns((list) =>
                    list.map((r) =>
                      r.name === run.name ? { ...r, hidden: true } : r,
                    ),
                  )
                  setConn(run.name, undefined)
                  await farstar()
                    .forget({ name: run.name }, where(run))
                    .catch(() => undefined)
                },
                cover: () =>
                  cover(
                    () => conns()[run.name],
                    () => runNamed(run.name),
                  ),
              }
            }),
          ],
        }),
      ),
    )

    return () => {
      for (const stop of stops) stop()
    }
  },
})
