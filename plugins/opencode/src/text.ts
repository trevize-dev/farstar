// What the user and the local agent read: tool results, status lines and how to open a remote session. Pure
// functions of a run, so that the wording can be tested without a sandbox.
import type { Waited } from './runs.ts'
import type { RunRecord } from './runs.ts'

export function shortTitle(task: string): string {
  const line = task.trim().split('\n')[0] ?? ''
  return line.length > 60 ? `${line.slice(0, 57)}...` : line || 'Farstar task'
}

export function age(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.round(s / 60)}m`
  if (s < 48 * 3600) return `${Math.round(s / 3600)}h`
  return `${Math.round(s / 86400)}d`
}

/** The name of the run's entry in OpenCode Desktop's server list. */
export function entryName(run: Pick<RunRecord, 'title'>): string {
  return `☁ ${run.title}`
}

/** How the user opens the remote session, in Desktop and in the terminal UI. */
export function howToOpen(run: Pick<RunRecord, 'name' | 'title'>): string {
  return (
    `To open it: in OpenCode Desktop pick "${entryName(run)}" (Farstar) in the server list, or type /farstar open ${run.name}; ` +
    `in the terminal UI, /farstar open ${run.name} prints the command for a second terminal.`
  )
}

function footer(run: Pick<RunRecord, 'name'>): string {
  return `/farstar bring-back ${run.name} fetches the work as branch farstar/${run.name}; /farstar end ${run.name} also deletes the sandbox.`
}

/** The result of `farstar_delegate` (and the report after a `/farstar` task), for the agent and the user. */
export function waitedText(
  run: Pick<RunRecord, 'name' | 'title' | 'changes'>,
  waited: Waited,
): string {
  switch (waited.kind) {
    case 'done':
      return [
        waited.text,
        '',
        '---',
        `Farstar session ${run.name} finished.`,
        run.changes ? `Changes in the sandbox: ${run.changes}` : '',
        howToOpen(run),
        footer(run),
      ]
        .filter((line, i) => i < 3 || line !== '')
        .join('\n')
    case 'failed':
      return `The remote agent in Farstar session ${run.name} failed: ${waited.text}\n${howToOpen(run)}`
    case 'input':
      return (
        `The remote agent in Farstar session ${run.name} stopped to wait for the user: ${waited.pending.text}. ` +
        `It cannot be answered from here. Tell the user to open the session and answer there. ${howToOpen(run)} ` +
        `Afterwards, farstar_status or farstar_result with name "${run.name}" shows how it went.`
      )
    case 'running':
      return (
        `Farstar session ${run.name} is still working on "${run.title}". The user is notified when it finishes. ` +
        `Check back with farstar_status or farstar_result with name "${run.name}". ${howToOpen(run)}`
      )
  }
}

function stateText(run: RunRecord): string {
  switch (run.status) {
    case 'starting':
      return 'starting'
    case 'running':
      return 'working'
    case 'needs_input':
      return `waiting for the user (${run.pending || 'a prompt in the session'})`
    case 'idle':
      return run.task ? 'finished' : 'ready'
    case 'failed':
      return `failed: ${run.error || run.result || 'unknown error'}`
    case 'stopped':
      return 'sandbox stopped (opening the session starts it again)'
    case 'ended':
      return 'ended'
  }
}

/** One line about a run, for `farstar_status` and `/farstar status`. */
export function runLine(run: RunRecord, now: number, extra = ''): string {
  const model = run.model ? `, ${run.model}${run.access === 'subscription' ? ' (ChatGPT subscription)' : ''}` : ''
  return `- ${run.name}: ${stateText(run)}, ${age(now - run.createdAt)} old${model} — ${run.title}${extra ? ` (${extra})` : ''}`
}

/** What `farstar_result` returns. */
export function resultText(
  run: RunRecord,
  result: { text: string; changes: string; fresh: boolean },
): string {
  if (run.status === 'running' || run.status === 'starting')
    return `Farstar session ${run.name} has not finished yet (${stateText(run)}). ${howToOpen(run)}`
  if (run.status === 'needs_input')
    return `Farstar session ${run.name} is waiting for the user: ${run.pending}. Tell the user to open the session and answer there. ${howToOpen(run)}`
  const lines = [
    run.status === 'failed' || (run.status === 'stopped' && run.error)
      ? `The remote agent in ${run.name} failed: ${run.error || result.text || 'unknown error'}`
      : result.text
        ? `Final answer of the remote agent in ${run.name}:\n\n${result.text}`
        : `The remote agent in ${run.name} left no answer.`,
    '',
    `Changes in the sandbox: ${result.changes || 'unknown (the sandbox is stopped and no summary was recorded)'}`,
  ]
  if (!result.fresh && run.status === 'stopped')
    lines.push('(Recorded when it finished; the sandbox is stopped now.)')
  lines.push(footer(run))
  return lines.join('\n')
}

/** What a second terminal runs to open a run's session, in the terminal UI. */
export function attachText(
  run: Pick<RunRecord, 'name' | 'repoRoot'>,
  attach: { url: string; tokenFile: string; sessionID: string },
): string {
  const q = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`
  return (
    `The terminal UI cannot switch to another server from a plugin, so ${run.name}'s session cannot open here. ` +
    'Run this in a second terminal; it works while this opencode is running (the session token is in a private file, ' +
    'not on screen):\n\n' +
    `  cd ${q(run.repoRoot)} && OPENCODE_PASSWORD="$(cat ${q(attach.tokenFile)})" opencode --server ${attach.url} --session ${attach.sessionID}\n\n` +
    `With the farstar CLI installed, farstar attach ${run.name} does the same.`
  )
}

export function pulledText(
  name: string,
  pulled: { branch: string; commits: number } | undefined,
): string {
  return !pulled || !pulled.branch
    ? `${name}: no new work to bring back.`
    : `${name}: ${pulled.commits} commit(s) on branch ${pulled.branch}. Review: git log --stat HEAD..${pulled.branch}. Your working tree was not changed.`
}
