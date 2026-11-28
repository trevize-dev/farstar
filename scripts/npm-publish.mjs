#!/usr/bin/env node
// Publishes one npm package from this repository if its version is not on
// the registry yet. Used by .github/workflows/publish.yml; also fine to run
// by hand, where npm asks for a one-time password when the account needs
// one.
//
//   node scripts/npm-publish.mjs <package dir> [--dry-run]
//
// The packages are Bun workspace members and depend on each other with the
// `workspace:` protocol. `bun pm pack` writes the real version range into
// the tarball, so nothing in the working copy is edited.
import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, readdirSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'

const args = process.argv.slice(2)
const dryRun = args.includes('--dry-run')
const dir = args.find((a) => !a.startsWith('--'))
if (!dir) {
  console.error('usage: npm-publish.mjs <package dir> [--dry-run]')
  process.exit(2)
}

const cwd = resolve(dir)
const pkg = JSON.parse(readFileSync(join(cwd, 'package.json'), 'utf8'))

function published(name, version) {
  try {
    const out = execFileSync('npm', ['view', `${name}@${version}`, 'version'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    })
    return out.trim() === version
  } catch (err) {
    const text = `${err.stdout ?? ''}${err.stderr ?? ''}`
    if (text.includes('E404')) return false
    throw err
  }
}

if (published(pkg.name, pkg.version)) {
  console.log(`${pkg.name}@${pkg.version} is already published: nothing to do`)
  process.exit(0)
}

// Build what the package ships.
for (const script of ['build', 'build:gui']) {
  if (pkg.scripts?.[script])
    execFileSync('bun', ['run', script], { cwd, stdio: 'inherit' })
}

const out = mkdtempSync(join(tmpdir(), 'farstar-pack-'))
try {
  execFileSync('bun', ['pm', 'pack', '--destination', out], {
    cwd,
    stdio: 'inherit',
  })
  const tarball = readdirSync(out).find((f) => f.endsWith('.tgz'))
  if (!tarball) throw new Error('bun pm pack wrote no tarball')

  const cmd = ['publish', join(out, tarball), '--access', 'public']
  if (dryRun) cmd.push('--dry-run')
  console.log(
    `publishing ${pkg.name}@${pkg.version}${dryRun ? ' (dry run)' : ''}`,
  )
  execFileSync('npm', cmd, { cwd, stdio: 'inherit' })
} finally {
  rmSync(out, { recursive: true, force: true })
}
