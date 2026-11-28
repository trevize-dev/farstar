import { mkdir, readFile, rm, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { afterAll, beforeAll, describe, expect, it } from 'vitest'

import {
  defaultSessionName,
  fetchBundle,
  normalizeRemote,
  openRepo,
  repoIdentity,
  snapshot,
} from '../src/git.ts'
import {
  bundleOutScript,
  changesScript,
  changesSummary,
  collectScript,
  importScript,
  keyValueLines,
} from '../src/scripts.ts'
import { gitIn, isolateGit, sh, tempDir } from './helpers.ts'

let restore: () => Promise<void>
let root: string
let local: string
let sandbox: string

beforeAll(async () => {
  restore = await isolateGit()
  root = await tempDir('farstar-git-')
  local = join(root, 'app')
  sandbox = join(root, 'sandbox', 'app')
  await mkdir(local, { recursive: true })
  await gitIn(local, 'init', '-q', '-b', 'main')
  await writeFile(join(local, 'README.md'), 'hello\n')
  await writeFile(join(local, '.gitignore'), '.env\n')
  await gitIn(local, 'add', '-A')
  await gitIn(local, 'commit', '-q', '-m', 'first')
  // Uncommitted work: a change, an untracked file and an ignored secret.
  await writeFile(join(local, 'README.md'), 'hello, changed\n')
  await writeFile(join(local, 'new.txt'), 'untracked\n')
  await writeFile(join(local, '.env'), 'SECRET=1\n')
})

afterAll(async () => {
  await rm(root, { recursive: true, force: true })
  await restore()
})

describe('names', () => {
  it('normalizes remotes like the CLI', () => {
    expect(normalizeRemote('git@github.com:Acme/App.git')).toBe(
      'github.com/Acme/App',
    )
    expect(normalizeRemote('https://GitHub.com/acme/app/')).toBe(
      'github.com/acme/app',
    )
    expect(normalizeRemote('/srv/repo.git')).toBe('')
  })

  it('names a session REPO-BRANCH and identifies a repository without a remote by its first commit', async () => {
    const repo = await openRepo(local)
    expect(defaultSessionName(repo)).toBe('app-main')
    expect(await repoIdentity(repo)).toMatch(/^root:[0-9a-f]{40}$/)
  })

  it('refuses a directory that is not a repository with a specific message', async () => {
    await expect(openRepo(root)).rejects.toMatchObject({ code: 'no_git' })
  })
})

describe('round trip through the sandbox scripts', () => {
  it('sends HEAD and the working tree, never ignored files, and brings new work back as a branch', async () => {
    const repo = await openRepo(local)
    const statusBefore = await gitIn(local, 'status', '--porcelain')
    const snap = await snapshot(repo)
    expect(snap.wip).toMatch(/^[0-9a-f]{40}$/)
    expect([...snap.changes].sort()).toEqual(['A\tnew.txt', 'M\tREADME.md'])
    // The user's index, working tree and refs are untouched.
    expect(await gitIn(local, 'status', '--porcelain')).toBe(statusBefore)
    expect(await gitIn(local, 'for-each-ref', 'refs/farstar/')).toBe('')

    // "Upload" and import exactly as the sandbox does.
    await mkdir(sandbox, { recursive: true })
    const bundle = join(root, 'in.bundle')
    await writeFile(bundle, snap.bundle)
    await sh(sandbox, importScript, [
      sandbox,
      bundle,
      'main',
      snap.refPrefix,
      'wip',
      'Sandbox',
      'sandbox@example.com',
    ])
    expect(await readFile(join(sandbox, 'README.md'), 'utf8')).toBe(
      'hello, changed\n',
    )
    expect(await readFile(join(sandbox, 'new.txt'), 'utf8')).toBe('untracked\n')
    await expect(readFile(join(sandbox, '.env'), 'utf8')).rejects.toThrow()
    // Uploaded changes arrive uncommitted.
    expect(await gitIn(sandbox, 'rev-parse', 'HEAD')).toBe(repo.head)

    // Nothing done in the sandbox: nothing to bring back.
    const idle = keyValueLines(
      await sh(sandbox, collectScript, [
        sandbox,
        'farstar: uncommitted',
        'S',
        's@example.com',
      ]),
    )
    expect(idle.count).toBe('0')

    // The sandbox agent works: one commit and one uncommitted change.
    await writeFile(join(sandbox, 'feature.txt'), 'feature\n')
    await gitIn(sandbox, 'add', 'feature.txt')
    await gitIn(sandbox, 'commit', '-q', '-m', 'add feature')
    await writeFile(join(sandbox, 'later.txt'), 'later\n')
    // What farstar_result reports, read without touching the sandbox's index.
    const sandboxStatus = await gitIn(sandbox, 'status', '--porcelain')
    const summary = changesSummary(await sh(sandbox, changesScript, [sandbox]))
    expect(summary).toContain('1 new commit(s).')
    // The user's own uncommitted work that was sent (README.md, new.txt) is not the sandbox's change.
    expect(summary).toMatch(/^1 new commit\(s\)\.\nChanged files \(against what was sent\):\nfeature\.txt \| 1 \+\nlater\.txt +\| 1 \+\n2 files changed, 2 insertions/)
    expect(await gitIn(sandbox, 'status', '--porcelain')).toBe(sandboxStatus)
    const kv = keyValueLines(
      await sh(sandbox, collectScript, [
        sandbox,
        'farstar: uncommitted changes from sandbox sbx1',
        'S',
        's@example.com',
      ]),
    )
    expect(kv.committed).toBe('1')
    expect(kv.count).toBe('2')
    const out = join(root, 'out.bundle')
    await sh(sandbox, bundleOutScript, [sandbox, out, 'new'])

    const branch = await fetchBundle(
      repo,
      out,
      'farstar/app-main',
      kv.head ?? '',
    )
    expect(branch).toBe('farstar/app-main')
    expect(await gitIn(local, 'show', `${branch}:feature.txt`)).toBe('feature')
    expect(await gitIn(local, 'show', `${branch}:README.md`)).toBe(
      'hello, changed',
    )
    expect(await gitIn(local, 'rev-parse', '--abbrev-ref', 'HEAD')).toBe('main')
    expect(await gitIn(local, 'status', '--porcelain')).toBe(statusBefore)

    // Fetching the same commit again is a no-op.
    expect(
      await fetchBundle(repo, out, 'farstar/app-main', kv.head ?? ''),
    ).toBe('farstar/app-main')
  })

  it('refuses a bundle that does not hold the reported commit', async () => {
    const repo = await openRepo(local)
    const out = join(root, 'out.bundle')
    await expect(
      fetchBundle(repo, out, 'farstar/other', 'f'.repeat(40)),
    ).rejects.toThrow(/not the reported|not a commit/)
    expect(await gitIn(local, 'branch', '--list', 'farstar/other')).toBe('')
  })
})
