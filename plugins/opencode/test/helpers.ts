import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { run } from '../src/git.ts'

/** Git with no user or system configuration, so signing or hooks of this machine never apply. */
export async function isolateGit(): Promise<() => Promise<void>> {
  const dir = await mkdtemp(join(tmpdir(), 'farstar-gitcfg-'))
  const saved = { global: process.env.GIT_CONFIG_GLOBAL, nosystem: process.env.GIT_CONFIG_NOSYSTEM }
  process.env.GIT_CONFIG_GLOBAL = join(dir, 'gitconfig')
  process.env.GIT_CONFIG_NOSYSTEM = '1'
  return async () => {
    if (saved.global === undefined) delete process.env.GIT_CONFIG_GLOBAL
    else process.env.GIT_CONFIG_GLOBAL = saved.global
    if (saved.nosystem === undefined) delete process.env.GIT_CONFIG_NOSYSTEM
    else process.env.GIT_CONFIG_NOSYSTEM = saved.nosystem
    await rm(dir, { recursive: true, force: true })
  }
}

export async function sh(cwd: string, script: string, args: readonly string[] = []): Promise<string> {
  const result = await run('sh', ['-c', script, 'farstar', ...args], { cwd })
  if (result.code !== 0) throw new Error(`script failed (${result.code}): ${result.stderr}`)
  return result.stdout.toString('utf8')
}

export async function gitIn(cwd: string, ...args: string[]): Promise<string> {
  const result = await run('git', args, { cwd, env: { GIT_AUTHOR_NAME: 'T', GIT_AUTHOR_EMAIL: 't@example.com', GIT_COMMITTER_NAME: 'T', GIT_COMMITTER_EMAIL: 't@example.com' } })
  if (result.code !== 0) throw new Error(`git ${args.join(' ')}: ${result.stderr}`)
  return result.stdout.toString('utf8').trim()
}

export async function tempDir(prefix: string): Promise<string> {
  return mkdtemp(join(tmpdir(), prefix))
}
