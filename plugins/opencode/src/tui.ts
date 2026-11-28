import { Plugin } from '@opencode/plugin/tui'
// TUI part. The terminal UI is bound to one server and a plugin cannot add or switch servers, so the sandbox's own
// opencode session cannot be shown here: `/farstar open NAME` prints the command that opens it from a second
// terminal (the server part writes that text). This part only:
//   - shows the output of /farstar commands;
//   - toasts and notifies when a delegated task needs input, finishes or fails.
import { appendFileSync } from 'node:fs'

import { Farstar, type RunView, toRunView } from './rpc.ts'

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
      if (before === run.status || run.origin === 'desktop') return
      log('run', { name: run.name, status: run.status })
      const notify = async (
        message: string,
        variant: 'info' | 'success' | 'warning' | 'error',
        sound: 'question' | 'subagent_done' | 'error',
      ) => {
        context.ui.toast.show({ title: 'Farstar', message, variant })
        await context.attention.notify({
          title: 'Farstar',
          message,
          sound: { name: sound },
        })
      }
      if (run.status === 'needs_input')
        await notify(
          `${run.title} waits for you in its session: /farstar open ${run.name}`,
          'warning',
          'question',
        )
      else if (run.status === 'idle' && before === 'running')
        await notify(
          `${run.title} finished (${run.name})`,
          'success',
          'subagent_done',
        )
      else if (run.status === 'failed')
        await notify(
          `${run.title} failed: ${run.error ?? ''}`.trim(),
          'error',
          'error',
        )
    }

    const stopUpdated = farstar.events.on('updated', (event) => {
      const run = toRunView(event.data)
      if (run)
        void onRun(run).catch((error: unknown) =>
          log('notify failed', String(error)),
        )
    })

    // Output of /farstar commands (status, open, bring-back, ...).
    const stopNotice = farstar.events.on('notice', (event) => {
      const data: unknown = event.data
      const text: unknown =
        typeof data === 'object' && data !== null
          ? Reflect.get(data, 'text')
          : undefined
      if (typeof text === 'string')
        void context.ui.dialog
          .alert({ title: 'Farstar', message: text })
          .catch((error: unknown) => log('notice failed', String(error)))
    })

    return () => {
      stopUpdated()
      stopNotice()
    }
  },
})
