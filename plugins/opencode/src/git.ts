// The local side of moving a repository into a sandbox and the work back out, ported from the Go CLI
// (internal/cli/opencode_repo.go). Going in: a git bundle of HEAD plus one extra commit that records the working tree
// (`git add -A` in a private index, so tracked changes and untracked files, never ignored ones), under two temporary
// refs. Coming back: the sandbox bundles its new commits, which are fetched into a local branch without touching the
// working tree, the index or the current branch.
import { spawn } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { copyFile, mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { basename, isAbsolute, join } from 'node:path'

import { Problem } from './errors.ts'
import { SANDBOX_REF_OUT } from './scripts.ts'

export interface RunResult {
  readonly stdout: Buffer
  readonly stderr: string
  readonly code: number
}

/** Runs a program without a shell. The child gets this process's environment plus `env`. */
export function run(
  command: string,
  args: readonly string[],
  options: {
    cwd: string
    env?: { readonly [name: string]: string }
    signal?: AbortSignal
  },
): Promise<RunResult> {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, {
      cwd: options.cwd,
      env: options.env ? { ...process.env, ...options.env } : process.env,
      signal: options.signal,
      stdio: ['ignore', 'pipe', 'pipe'],
    })
    const out: Buffer[] = []
    const err: Buffer[] = []
    child.stdout.on('data', (chunk: Buffer) => out.push(chunk))
    child.stderr.on('data', (chunk: Buffer) => err.push(chunk))
    child.on('error', reject)
    child.on('close', (code) =>
      resolve({
        stdout: Buffer.concat(out),
        stderr: Buffer.concat(err).toString('utf8'),
        code: code ?? -1,
      }),
    )
  })
}

async function git(
  cwd: string,
  args: readonly string[],
  env?: { readonly [name: string]: string },
  signal?: AbortSignal,
): Promise<string> {
  const result = await run('git', args, { cwd, env, signal })
  if (result.code !== 0)
    throw new Error(
      `git ${args[0] ?? ''}: ${result.stderr.trim() || `exit code ${result.code}`}`,
    )
  return result.stdout.toString('utf8').trim()
}

async function gitOK(
  cwd: string,
  args: readonly string[],
): Promise<string | undefined> {
  const result = await run('git', args, { cwd })
  return result.code === 0 ? result.stdout.toString('utf8').trim() : undefined
}

export interface LocalRepo {
  /** Top of the working tree. */
  readonly root: string
  /** Full ID of the commit HEAD points at. */
  readonly head: string
  /** Checked-out branch, empty when HEAD is detached. */
  readonly branch: string
  /** Committer identity; never empty. */
  readonly name: string
  readonly email: string
}

/** Describes the repository that contains `directory`, or fails with a message the user can act on. */
export async function openRepo(directory: string): Promise<LocalRepo> {
  if (process.platform === 'win32')
    throw new Problem(
      'windows',
      'Farstar sandboxes need the repository path to exist in a Linux sandbox, which a Windows path cannot. Windows is not supported yet.',
    )
  const root = await gitOK(directory, ['rev-parse', '--show-toplevel'])
  if (!root)
    throw new Problem(
      'no_git',
      `This project (${directory}) is not a git repository. Farstar sends the repository to the sandbox with git: run "git init" and make a first commit.`,
    )
  const head = await gitOK(root, [
    'rev-parse',
    '-q',
    '--verify',
    'HEAD^{commit}',
  ])
  if (!head)
    throw new Problem(
      'no_commits',
      'The repository has no commits yet, so there is nothing to send to a sandbox. Make a first commit.',
    )
  const branch =
    (await gitOK(root, ['symbolic-ref', '-q', '--short', 'HEAD'])) ?? ''
  return {
    root,
    head,
    branch,
    name: (await gitOK(root, ['config', 'user.name'])) || 'Farstar',
    email: (await gitOK(root, ['config', 'user.email'])) || 'farstar@localhost',
  }
}

/** The checked-out branch, or `detached-<commit>`. */
export function branchLabel(repo: LocalRepo): string {
  return repo.branch || `detached-${repo.head.slice(0, 7)}`
}

const nameUnsafe = /[^A-Za-z0-9._-]+/g
const sessionNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$/

/** REPO-BRANCH, as the CLI names sessions. */
export function defaultSessionName(repo: LocalRepo): string {
  let name = `${basename(repo.root)}-${branchLabel(repo)}`
    .replace(nameUnsafe, '-')
    .replace(/^[-._]+|[-._]+$/g, '')
  if (name.length > 50) name = name.slice(0, 50).replace(/[-._]+$/, '')
  return name && sessionNameRE.test(name) ? name : 'session'
}

/** `base`, or `base` with a numeric suffix. */
export function sessionNameCandidate(base: string, n: number): string {
  if (n <= 1) return base
  const suffix = `-${n}`
  return `${base.slice(0, 63 - suffix.length)}${suffix}`
}

/** Origin as host/path (`github.com/acme/app`), or `root:<first commit>` without a remote. As in the CLI. */
export async function repoIdentity(repo: LocalRepo): Promise<string> {
  const remote = await gitOK(repo.root, ['remote', 'get-url', 'origin'])
  if (remote) {
    const id = normalizeRemote(remote)
    if (id) return id
  }
  const roots = await gitOK(repo.root, ['rev-list', '--max-parents=0', 'HEAD'])
  const list = roots ? roots.split(/\s+/).filter(Boolean) : []
  return `root:${list.at(-1) ?? repo.head}`
}

export function normalizeRemote(raw: string): string {
  const text = raw.trim()
  let host = ''
  let path = ''
  const scp = /^(?:[^@/]+@)?([^:/]+):(.+)$/.exec(text)
  try {
    const url = new URL(text)
    if (url.host) {
      host = url.hostname
      path = url.pathname
    }
  } catch {
    // Not a URL; maybe scp-like.
  }
  if (!host && scp && !text.startsWith('/')) {
    host = scp[1] ?? ''
    path = scp[2] ?? ''
  }
  path = path.replace(/^\/+|\/+$/g, '').replace(/\.git$/, '')
  if (!host || !path) return ''
  return `${host.toLowerCase()}/${path}`
}

export interface RepoSnapshot {
  readonly base: string
  /** Commit holding the uncommitted and untracked changes; empty when there are none. */
  readonly wip: string
  /** `git diff --name-status` lines of the changes. */
  readonly changes: readonly string[]
  /** Namespace of the temporary refs, with a trailing slash. */
  readonly refPrefix: string
  readonly bundle: Buffer
}

/**
 * Bundles HEAD and the working tree for upload. The user's index and working tree are only read; the snapshot adds
 * objects and, for the duration of the call, refs under refs/farstar/tmp/.
 */
export async function snapshot(
  repo: LocalRepo,
  signal?: AbortSignal,
): Promise<RepoSnapshot> {
  const refPrefix = `refs/farstar/tmp/${randomBytes(6).toString('hex')}/`
  const refs: string[] = []
  try {
    const { wip, changes } = await workingTreeCommit(repo, signal)
    const named: ReadonlyArray<readonly [string, string]> = [
      ['base', repo.head],
      ['wip', wip],
    ]
    for (const [name, commit] of named) {
      if (!commit) continue
      await git(
        repo.root,
        ['update-ref', `${refPrefix}${name}`, commit],
        undefined,
        signal,
      )
      refs.push(`${refPrefix}${name}`)
    }
    const result = await run('git', ['bundle', 'create', '-', ...refs], {
      cwd: repo.root,
      signal,
    })
    if (result.code !== 0)
      throw new Error(`git bundle: ${result.stderr.trim()}`)
    return { base: repo.head, wip, changes, refPrefix, bundle: result.stdout }
  } finally {
    for (const ref of refs)
      await run('git', ['update-ref', '-d', ref], { cwd: repo.root })
  }
}

async function workingTreeCommit(
  repo: LocalRepo,
  signal?: AbortSignal,
): Promise<{ wip: string; changes: string[] }> {
  const scratch = await mkdtemp(join(tmpdir(), 'farstar-index-'))
  try {
    const index = join(scratch, 'index')
    const env = {
      GIT_INDEX_FILE: index,
      GIT_AUTHOR_NAME: repo.name,
      GIT_AUTHOR_EMAIL: repo.email,
      GIT_COMMITTER_NAME: repo.name,
      GIT_COMMITTER_EMAIL: repo.email,
    }
    // A copy of the real index keeps its stat cache, so only changed files are read again.
    let seeded = false
    const indexPath = await gitOK(repo.root, [
      'rev-parse',
      '--git-path',
      'index',
    ])
    if (indexPath) {
      try {
        await copyFile(
          isAbsolute(indexPath) ? indexPath : join(repo.root, indexPath),
          index,
        )
        seeded = true
      } catch {
        // No index yet: start from HEAD.
      }
    }
    if (!seeded) await git(repo.root, ['read-tree', repo.head], env, signal)
    await git(repo.root, ['add', '-A'], env, signal)
    const tree = await git(repo.root, ['write-tree'], env, signal)
    if (tree === (await git(repo.root, ['rev-parse', `${repo.head}^{tree}`])))
      return { wip: '', changes: [] }
    const wip = await git(
      repo.root,
      [
        'commit-tree',
        tree,
        '-p',
        repo.head,
        '-m',
        'farstar: uncommitted changes',
      ],
      env,
      signal,
    )
    const out = await git(repo.root, [
      'diff',
      '--name-status',
      '--no-renames',
      repo.head,
      wip,
    ])
    return { wip, changes: out ? out.split('\n') : [] }
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

const objectIDPattern = /^[0-9a-f]{40}([0-9a-f]{24})?$/

/** Commit IDs read from the sandbox are untrusted: only full object names go to the local git. */
export function validObjectID(id: string): boolean {
  return objectIDPattern.test(id)
}

export async function hasCommit(repo: LocalRepo, id: string): Promise<boolean> {
  if (!validObjectID(id)) return false
  return (
    (await run('git', ['cat-file', '-e', `${id}^{commit}`], { cwd: repo.root }))
      .code === 0
  )
}

async function branchCommit(repo: LocalRepo, branch: string): Promise<string> {
  return (
    (await gitOK(repo.root, [
      'rev-parse',
      '-q',
      '--verify',
      `refs/heads/${branch}^{commit}`,
    ])) ?? ''
  )
}

/** Whether a commit is already on a local `farstar/*` branch. */
export async function onFarstarBranch(
  repo: LocalRepo,
  id: string,
): Promise<boolean> {
  if (!(await hasCommit(repo, id))) return false
  const out = await gitOK(repo.root, [
    'branch',
    '--list',
    'farstar/*',
    '--contains',
    id,
  ])
  return Boolean(out)
}

/**
 * Fetches the bundle's refs/farstar/out into `branch` and returns the branch's name. Never forces: the branch is
 * created or fast-forwarded; otherwise, and when it is checked out, the next free `-N` name is used. The branch must
 * end at `want`, or it is put back and the fetch fails.
 */
export async function fetchBundle(
  repo: LocalRepo,
  bundle: string,
  branch: string,
  want: string,
): Promise<string> {
  if (!validObjectID(want))
    throw new Error(
      `the sandbox reported "${want.slice(0, 80)}" as its commit, which is not a commit ID`,
    )
  let lastError: Error | undefined
  for (let i = 1; i <= 50; i++) {
    const name = i > 1 ? `${branch}-${i}` : branch
    const before = await branchCommit(repo, name)
    if (before === want) return name
    const result = await run(
      'git',
      [
        'fetch',
        '--quiet',
        '--no-tags',
        bundle,
        `${SANDBOX_REF_OUT}:refs/heads/${name}`,
      ],
      { cwd: repo.root },
    )
    if (result.code === 0) {
      const got = await branchCommit(repo, name)
      if (got !== want) {
        if (before)
          await run('git', ['update-ref', `refs/heads/${name}`, before], {
            cwd: repo.root,
          })
        else
          await run('git', ['update-ref', '-d', `refs/heads/${name}`], {
            cwd: repo.root,
          })
        throw new Error(
          `the bundle from the sandbox holds commit ${got.slice(0, 12)}, not the reported ${want.slice(0, 12)}; branch ${name} was left as it was`,
        )
      }
      return name
    }
    lastError = new Error(`git fetch: ${result.stderr.trim()}`)
    if (!(await branchCommit(repo, name)) && name !== repo.branch) break
  }
  throw lastError ?? new Error('git fetch failed')
}

/** Number of commits on `branch` that HEAD does not have, for the "review" hint. */
export async function commitsAhead(
  repo: LocalRepo,
  branch: string,
): Promise<number> {
  const out = await gitOK(repo.root, [
    'rev-list',
    '--count',
    `HEAD..refs/heads/${branch}`,
  ])
  return out ? Number.parseInt(out, 10) || 0 : 0
}
