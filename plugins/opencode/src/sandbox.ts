import type { Sandbox } from 'farstar'
// Everything the plugin does inside a sandbox, in the CLI's order and with its conventions (cmd_opencode.go): probe
// the sandbox, make sure git is there, send the repository as a bundle, install or reuse opencode, and run
// `opencode serve` as the agent's supervised process `opencode` on 127.0.0.1:4096 with a password kept at
// ~/.farstar/opencode/password. A session set up this way can be attached and pulled with the CLI.
import { createHash, randomBytes } from 'node:crypto'
import { createWriteStream } from 'node:fs'
import { mkdir, readFile, rename, rm, writeFile } from 'node:fs/promises'
import { homedir, tmpdir } from 'node:os'
import { dirname, join, posix } from 'node:path'

import { Problem } from './errors.ts'
import {
  type LocalRepo,
  type RepoSnapshot,
  branchLabel,
  fetchBundle,
  hasCommit,
  onFarstarBranch,
  snapshot,
  validObjectID,
} from './git.ts'
import {
  OPENCODE_PORT,
  OPENCODE_PROCESS,
  OPENCODE_RELEASE_URL,
  OPENCODE_SHA256,
  OPENCODE_USER,
  OPENCODE_VERSION,
  SCRIPT_EXIT_NO_DOWNLOAD,
  adoptScript,
  bundleOutScript,
  changesScript,
  changesSummary,
  collectScript,
  ensureToolsScript,
  findOpencodeScript,
  importScript,
  installOpencodeScript,
  keyValueLines,
  opencodeAsset,
  prepareDirScript,
  probeScript,
} from './scripts.ts'

export type Say = (line: string) => void

export class ScriptError extends Error {
  readonly exitCode: number
  constructor(exitCode: number, stdout: string, stderr: string) {
    const lines = (stderr.trim() || stdout.trim())
      .split('\n')
      .filter(Boolean)
      .slice(-4)
      .join('; ')
    super(lines || `exit code ${exitCode}`)
    this.exitCode = exitCode
  }
}

/** Runs a POSIX script with `args` as positional parameters; the arguments are never spliced into the text. */
export async function script(
  sandbox: Sandbox,
  text: string,
  args: readonly string[] = [],
  signal?: AbortSignal,
): Promise<string> {
  const result = await sandbox.exec(['sh', '-c', text, 'farstar', ...args], {
    timeout: 900,
    signal,
  })
  if (result.exitCode !== 0)
    throw new ScriptError(result.exitCode, result.stdout, result.stderr)
  return result.stdout
}

export interface SandboxFacts {
  readonly home: string
  readonly os: string
  readonly arch: string
  readonly musl: boolean
}

/** An absolute, clean path (no "..", ".", doubled or trailing slashes) without control characters, as in the CLI. */
export function cleanAbsPath(p: string): boolean {
  if (!p.startsWith('/') || /[\x00-\x1f\x7f]/.test(p)) return false
  const clean = posix.normalize(p)
  return clean === p && (p === '/' || !p.endsWith('/'))
}

export async function probe(
  sandbox: Sandbox,
  signal?: AbortSignal,
): Promise<SandboxFacts> {
  const kv = keyValueLines(await script(sandbox, probeScript, [], signal))
  const home = kv.home ?? ''
  if (!cleanAbsPath(home))
    throw new Problem(
      'sandbox',
      `Sandbox ${sandbox.id} reports no usable home directory.`,
    )
  return {
    home,
    os: kv.os ?? '',
    arch: kv.arch ?? '',
    musl: kv.libc === 'musl',
  }
}

export function stateDir(facts: SandboxFacts): string {
  return `${facts.home}/.farstar/opencode`
}

export interface SendResult {
  /** What was sent, for the progress lines. */
  readonly summary: string
}

/** Puts the repository into `dir` in the sandbox. A directory that already holds the checkout is used as it is. */
export async function sendRepo(
  sandbox: Sandbox,
  facts: SandboxFacts,
  repo: LocalRepo,
  dir: string,
  say: Say,
  signal?: AbortSignal,
): Promise<SendResult> {
  try {
    await script(sandbox, ensureToolsScript, [], signal)
  } catch (error) {
    throw new Problem(
      'sandbox',
      `The sandbox has no git and it could not be installed (${String(error instanceof Error ? error.message : error)}). Use an image with git, tar and curl.`,
    )
  }
  const state = keyValueLines(
    await script(sandbox, prepareDirScript, [dir], signal),
  ).state
  if (state === 'repo') {
    const adopted = keyValueLines(
      await script(sandbox, adoptScript, [dir, repo.head], signal),
    ).state
    if (adopted === 'foreign')
      throw new Problem(
        'sandbox',
        `${dir} in sandbox ${sandbox.id} already holds a different repository.`,
      )
    return { summary: `using the checkout already at ${dir}` }
  }
  if (state === 'occupied')
    throw new Problem(
      'sandbox',
      `${dir} in sandbox ${sandbox.id} exists and is not empty.`,
    )
  if (state !== 'created')
    throw new Problem(
      'sandbox',
      `Cannot create ${dir} in sandbox ${sandbox.id}: the sandbox user may not write there and has no passwordless sudo.`,
    )

  say('reading repository')
  const snap: RepoSnapshot = await snapshot(repo, signal)
  const bundlePath = `${stateDir(facts)}/in.bundle`
  say(
    `uploading ${byteSize(snap.bundle.byteLength)} (commit ${repo.head.slice(0, 12)}, ${snap.changes.length} uncommitted or untracked file(s); ignored files are never sent)`,
  )
  await sandbox.files.write(bundlePath, snap.bundle, { mode: 0o600, signal })
  await script(
    sandbox,
    importScript,
    [
      dir,
      bundlePath,
      branchLabel(repo),
      snap.refPrefix,
      snap.wip ? 'wip' : '',
      repo.name,
      repo.email,
    ],
    signal,
  )
  return {
    summary: `sent ${branchLabel(repo)} at ${repo.head.slice(0, 12)} with ${snap.changes.length} uncommitted file(s)`,
  }
}

function byteSize(n: number): string {
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MiB`
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KiB`
  return `${n} bytes`
}

function cacheDir(): string {
  const base =
    process.env.XDG_CACHE_HOME ||
    (process.platform === 'darwin'
      ? join(homedir(), 'Library', 'Caches')
      : join(homedir(), '.cache'))
  return join(base, 'farstar', 'opencode', OPENCODE_VERSION)
}

async function sha256File(path: string): Promise<string> {
  return createHash('sha256')
    .update(await readFile(path))
    .digest('hex')
}

/** A verified local copy of a release archive, downloaded once into the user cache directory. */
async function cachedArchive(
  asset: string,
  sum: string,
  signal?: AbortSignal,
): Promise<string> {
  const dir = cacheDir()
  const target = join(dir, asset)
  try {
    if ((await sha256File(target)) === sum) return target
  } catch {
    // Not cached yet.
  }
  await mkdir(dir, { recursive: true })
  const url = `${OPENCODE_RELEASE_URL}/v${OPENCODE_VERSION}/${asset}`
  const res = await fetch(url, { signal })
  if (!res.ok || !res.body)
    throw new Error(`downloading ${url}: HTTP ${res.status}`)
  const tmp = join(dir, `.download-${randomBytes(4).toString('hex')}`)
  const hash = createHash('sha256')
  const out = createWriteStream(tmp)
  try {
    const reader = res.body.getReader()
    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      hash.update(value)
      if (!out.write(value))
        await new Promise<void>((resolve) => out.once('drain', () => resolve()))
    }
    await new Promise<void>((resolve, reject) =>
      out.end((error?: Error | null) => (error ? reject(error) : resolve())),
    )
    const got = hash.digest('hex')
    if (got !== sum)
      throw new Error(`checksum mismatch for ${asset}: got ${got}, want ${sum}`)
    await rename(tmp, target)
    return target
  } finally {
    await rm(tmp, { force: true })
  }
}

/** Returns the path of opencode at OPENCODE_VERSION in the sandbox, installing it when missing. */
export async function ensureOpencode(
  sandbox: Sandbox,
  facts: SandboxFacts,
  say: Say,
  signal?: AbortSignal,
): Promise<string> {
  const installDir = `${facts.home}/.farstar/opencode/${OPENCODE_VERSION}`
  try {
    const found = (
      await script(
        sandbox,
        findOpencodeScript,
        [OPENCODE_VERSION, installDir],
        signal,
      )
    ).trim()
    if (found) return found
  } catch (error) {
    if (!(error instanceof ScriptError)) throw error
  }
  if (facts.os !== 'Linux')
    throw new Problem(
      'sandbox',
      `opencode can only be installed in a Linux sandbox; this one runs ${facts.os}.`,
    )
  const asset = opencodeAsset(facts.arch, facts.musl)
  const sum = asset ? OPENCODE_SHA256[asset] : undefined
  if (!asset || !sum)
    throw new Problem(
      'sandbox',
      `opencode has no build for the sandbox's architecture ${facts.arch}.`,
    )
  const archive = `${facts.home}/.farstar/opencode/${asset}`
  const install = async () =>
    (
      await script(
        sandbox,
        installOpencodeScript,
        [
          OPENCODE_VERSION,
          asset,
          sum,
          installDir,
          archive,
          OPENCODE_RELEASE_URL,
        ],
        signal,
      )
    ).trim()
  say(`installing opencode ${OPENCODE_VERSION} in the sandbox`)
  try {
    return await install()
  } catch (error) {
    if (
      !(error instanceof ScriptError) ||
      error.exitCode !== SCRIPT_EXIT_NO_DOWNLOAD
    )
      throw error
  }
  say('the sandbox cannot download opencode; uploading it from this computer')
  const local = await cachedArchive(asset, sum, signal)
  await sandbox.files.write(archive, await readFile(local), {
    mode: 0o600,
    signal,
  })
  return install()
}

export interface ServerSpec {
  readonly bin: string
  readonly dir: string
  /** Extra environment for the server: no secret values (secrets arrive as placeholders). */
  readonly env: { readonly [name: string]: string }
  readonly port?: number
}

const passwordPattern = /^[0-9a-f]{48}$/

/** The server's password, kept in the sandbox so it survives stops and plugin restarts. */
export async function serverPassword(
  sandbox: Sandbox,
  facts: SandboxFacts,
  signal?: AbortSignal,
): Promise<string> {
  const file = `${stateDir(facts)}/password`
  try {
    const existing = (await sandbox.files.readText(file, { signal })).trim()
    if (existing) {
      if (!passwordPattern.test(existing))
        throw new Problem(
          'sandbox',
          `The opencode password file ${file} in sandbox ${sandbox.id} is not one Farstar wrote.`,
        )
      return existing
    }
  } catch (error) {
    if (error instanceof Problem) throw error
  }
  const password = randomBytes(24).toString('hex')
  await sandbox.files.write(file, `${password}\n`, { mode: 0o600, signal })
  return password
}

/** Starts (or keeps) the supervised `opencode serve`. Putting the same spec again leaves a running server alone. */
export async function startServer(
  sandbox: Sandbox,
  spec: ServerSpec,
  password: string,
  signal?: AbortSignal,
): Promise<void> {
  const port = spec.port ?? OPENCODE_PORT
  const status = await sandbox.processes.put(
    OPENCODE_PROCESS,
    {
      cmd: [
        spec.bin,
        'serve',
        '--hostname',
        '127.0.0.1',
        '--port',
        String(port),
      ],
      cwd: spec.dir,
      env: { ...spec.env, OPENCODE_PASSWORD: password },
      restart: 'always',
      activity: {
        kind: 'opencode',
        url: `http://127.0.0.1:${port}`,
        username: OPENCODE_USER,
        password,
      },
    },
    { signal },
  )
  if (status.state === 'failed')
    throw new Problem(
      'sandbox',
      `opencode's server in sandbox ${sandbox.id} could not be started: ${status.error}`,
    )
}

/** Waits until the server answers through `url`, or fails with the end of its log. */
export async function waitForServer(
  sandbox: Sandbox,
  url: string,
  password: string,
  timeoutMs = 90_000,
  signal?: AbortSignal,
): Promise<void> {
  const deadline = Date.now() + timeoutMs
  const auth = `Basic ${Buffer.from(`${OPENCODE_USER}:${password}`).toString('base64')}`
  for (let tries = 1; ; tries++) {
    signal?.throwIfAborted()
    try {
      const res = await fetch(`${url}/api/info`, {
        headers: { authorization: auth },
        signal: AbortSignal.timeout(10_000),
      })
      if (res.ok) return
    } catch {
      // Not up yet.
    }
    let reason = ''
    if (Date.now() > deadline)
      reason = `did not answer within ${Math.round(timeoutMs / 1000)} s`
    else if (tries % 8 === 0) {
      const st = await sandbox.processes
        .get(OPENCODE_PROCESS)
        .catch(() => undefined)
      if (st && st.state !== 'running' && st.restarts >= 3)
        reason = 'keeps exiting'
    }
    if (reason) {
      const log = await sandbox.processes
        .logs(OPENCODE_PROCESS, { tail: 15 })
        .catch(() => '')
      throw new Problem(
        'sandbox',
        `opencode's server in sandbox ${sandbox.id} ${reason}.${log.trim() ? `\nserver log:\n${log.trim()}` : ''}`,
      )
    }
    await new Promise((resolve) => setTimeout(resolve, 250))
  }
}

export interface Pulled {
  /** Empty when the sandbox had nothing new. */
  readonly branch: string
  readonly commits: number
  readonly committedUncommitted: boolean
}

/** Brings the sandbox's work back as local branch `branch` (or `branch-N`), as `farstar pull` does. */
export async function bringBack(
  sandbox: Sandbox,
  facts: SandboxFacts,
  repo: LocalRepo,
  dir: string,
  branch: string,
  signal?: AbortSignal,
): Promise<Pulled> {
  const kv = keyValueLines(
    await script(
      sandbox,
      collectScript,
      [
        dir,
        `farstar: uncommitted changes from sandbox ${sandbox.id}`,
        repo.name,
        repo.email,
      ],
      signal,
    ),
  )
  const base = kv.base ?? ''
  const head = kv.head ?? ''
  const count = Number.parseInt(kv.count ?? '0', 10) || 0
  if (!validObjectID(base) || !validObjectID(head))
    throw new Error(
      'the sandbox checkout reported commits that are not commit IDs',
    )
  if (count === 0 || (await onFarstarBranch(repo, head)))
    return { branch: '', commits: 0, committedUncommitted: false }
  const mode = (await hasCommit(repo, base)) ? 'new' : 'full'
  const remote = `${stateDir(facts)}/out.bundle`
  await script(sandbox, bundleOutScript, [dir, remote, mode], signal)
  const scratch = join(
    tmpdir(),
    `farstar-bundle-${randomBytes(6).toString('hex')}`,
  )
  await mkdir(scratch, { recursive: true })
  try {
    const local = join(scratch, 'out.bundle')
    await mkdir(dirname(local), { recursive: true })
    await writeFile(local, await sandbox.files.read(remote, { signal }))
    const name = await fetchBundle(repo, local, branch, head)
    await sandbox.files.remove(remote).catch(() => {})
    return {
      branch: name,
      commits: count,
      committedUncommitted: kv.committed === '1',
    }
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

/** What the sandbox changed since the repository arrived, as a short summary. Reads only. */
export async function changes(sandbox: Sandbox, dir: string, signal?: AbortSignal): Promise<string> {
  return changesSummary(await script(sandbox, changesScript, [dir], signal))
}
