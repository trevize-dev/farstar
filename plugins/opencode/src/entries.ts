// The Desktop server entries' state, as pure functions of the runs and this window's connections (tested without a
// Desktop app).
import type { RunView } from './rpc.ts'

/** The state of a server entry, as the GUI registry spells it. */
export type EntryState = 'stopped' | 'starting' | 'auth' | 'ready' | 'failed' | 'incompatible'

/** This window's connection to a run's server. */
export interface Conn {
  readonly state: EntryState
  readonly url?: string
  readonly password?: string
  readonly reason?: string
}

/** The server entry state of a run, from what the server part knows and this window's connection. */
export function entryState(
  run: Pick<RunView, 'status' | 'remoteSessionID'>,
  conn: Conn | undefined,
): EntryState {
  if (conn?.state === 'ready' && conn.url) return 'ready'
  if (conn?.state === 'starting') return 'starting'
  if (conn?.state === 'failed') return 'failed'
  if (run.status === 'starting') return 'starting'
  if (run.status === 'failed' && !run.remoteSessionID) return 'failed'
  return 'stopped'
}

/** Runs that have a server entry: everything with a remote session that has not ended or been removed by the user. */
export function listedRuns(runs: readonly RunView[]): RunView[] {
  return runs.filter(
    (run) =>
      run.status !== 'ended' &&
      !run.hidden &&
      (run.remoteSessionID || run.status === 'starting'),
  )
}

