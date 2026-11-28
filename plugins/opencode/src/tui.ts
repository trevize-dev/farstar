import { Plugin } from '@opencode/plugin/tui'
// TUI part. The TUI is bound to one server, so the sandbox's own opencode cannot be shown here; the local `cloud`
// child session mirrors it instead. This part:
//   - toasts and notifies when a run needs input, finishes or fails;
//   - asks the one-time consent question for a provider key in a dialog;
//   - adds `/farstar-runs`: pick a run, then open its child session, bring the work back, stop or end it.
import { appendFileSync } from 'node:fs'

import { Farstar, type RunView, messageOf, runViews, toRunView } from './rpc.ts'

export default Plugin.define({
  id: 'farstar.tui',
  async setup(context) {
    const logFile =
      typeof context.options.logFile === 'string'
        ? context.options.logFile
        : undefined
    const log = (...parts: unknown[]) => {
      if (!logFile) return
      try {
        appendFileSync(
          logFile,
          `${new Date().toISOString()} tui ${parts.map((p) => JSON.stringify(p)).join(' ')}\n`,
        )
      } catch {
        // Never break the TUI over a log line.
      }
    }
    const farstar = context.client.rpc(Farstar)
    const last = new Map<string, string>()

    const onRun = async (run: RunView) => {
      const before = last.get(run.name)
      last.set(run.name, run.status)
      if (before === run.status) return
      log('run', { name: run.name, status: run.status })
      const notify = async (
        message: string,
        variant: 'info' | 'success' | 'warning' | 'error',
        sound: 'question' | 'subagent_done' | 'error',
      ) => {
        context.ui.toast.show({
          title: 'Farstar',
          message,
          variant,
          ...(run.childSessionID ? { sessionID: run.childSessionID } : {}),
        })
        await context.attention.notify({
          title: 'Farstar',
          message,
          sound: { name: sound },
        })
      }
      if (run.status === 'needs_input')
        await notify(
          `${run.title} needs your input (session ${run.name})`,
          'warning',
          'question',
        )
      else if (run.status === 'idle' && before && before !== 'idle')
        await notify(`${run.title} finished`, 'success', 'subagent_done')
      else if (run.status === 'failed')
        await notify(
          `${run.title} failed: ${run.error ?? ''}`.trim(),
          'error',
          'error',
        )
      else if (run.status === 'starting' && !before)
        context.ui.toast.show({
          title: 'Farstar',
          message: `Starting a sandbox for: ${run.title}`,
          variant: 'info',
        })
    }

    const stopUpdated = farstar.events.on('updated', (event) => {
      const run = toRunView(event.data)
      if (run)
        void onRun(run).catch((error: unknown) =>
          log('notify failed', String(error)),
        )
    })

    // Output of /farstar commands (status, bring-back, ...).
    const stopNotice = farstar.events.on('notice', (event) => {
      const data: unknown = event.data
      const text: unknown = typeof data === 'object' && data !== null ? Reflect.get(data, 'text') : undefined
      if (typeof text === 'string') void context.ui.dialog.alert({ title: 'Farstar', message: text }).catch((error: unknown) => log('notice failed', String(error)))
    })

    const stopConsent = farstar.events.on('consent', (event) => {
      const data: unknown = event.data
      if (typeof data !== 'object' || data === null) return
      const provider: unknown = Reflect.get(data, 'provider')
      const question: unknown = Reflect.get(data, 'question')
      if (typeof provider !== 'string' || typeof question !== 'string') return
      void (async () => {
        const answer = await context.ui.dialog.select<boolean>({
          title: 'Farstar: share an API key?',
          options: [
            { title: 'Allow', value: true, description: question },
            { title: 'Deny', value: false },
          ],
        })
        if (answer !== undefined)
          await farstar.consent({ provider, allow: answer })
      })().catch((error: unknown) =>
        log('consent dialog failed', String(error)),
      )
    })

    const pickRun = async () => {
      const list = runViews(await farstar.runs({})).filter(
        (r) => r.status !== 'ended',
      )
      if (list.length === 0) {
        await context.ui.dialog.alert({
          title: 'Farstar',
          message:
            'No open Farstar runs. Ask for a cloud task, or /farstar <task>.',
        })
        return
      }
      const run = await context.ui.dialog.select<RunView>({
        title: 'Farstar runs',
        options: list.map((r) => ({
          title: r.title,
          value: r,
          description: `${r.name} · ${r.status}`,
        })),
      })
      if (!run) return
      type Choice = 'open' | 'bring' | 'stop' | 'end'
      const options: { title: string; value: Choice }[] = [
        { title: 'Bring the work back as a branch', value: 'bring' },
        { title: 'Stop the sandbox', value: 'stop' },
        { title: 'End: bring back, then delete the sandbox', value: 'end' },
      ]
      if (run.childSessionID) options.unshift({ title: 'Open its session', value: 'open' })
      const choice = await context.ui.dialog.select<Choice>({
        title: `${run.title} (${run.name})`,
        options,
      })
      if (choice === 'open' && run.childSessionID) {
        if (!context.ui.tabs.focus(run.childSessionID))
          context.ui.router.navigate({
            type: 'session',
            sessionID: run.childSessionID,
          })
        return
      }
      const call =
        choice === 'bring'
          ? farstar.bringBack
          : choice === 'stop'
            ? farstar.stop
            : choice === 'end'
              ? farstar.end
              : undefined
      if (!call) return
      context.ui.toast.show({
        title: 'Farstar',
        message: `${run.name}: working...`,
        variant: 'info',
      })
      const message = messageOf(await call({ name: run.name }))
      await context.ui.dialog.alert({ title: 'Farstar', message })
    }

    context.keymap.layer(() => ({
      mode: 'global',
      commands: [
        {
          id: 'farstar.runs',
          title: 'Farstar: cloud runs',
          group: 'Farstar',
          palette: true,
          slash: { name: 'farstar-runs' },
          run: () =>
            void pickRun().catch((error: unknown) =>
              log('pick failed', String(error)),
            ),
        },
      ],
    }))

    return () => {
      stopUpdated()
      stopConsent()
      stopNotice()
    }
  },
})
