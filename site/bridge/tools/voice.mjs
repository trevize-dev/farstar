// Renders the ship computer's lines (voice/lines.json) to voice/<id>.mp3 with OpenAI TTS.
//
//   OPENAI_API_KEY=... bun tools/voice.mjs            # only lines whose file is missing
//   OPENAI_API_KEY=... bun tools/voice.mjs --all      # every line again
//   OPENAI_API_KEY=... bun tools/voice.mjs approach   # just these ids
//   ... --voice ash --out /tmp/samples                # try another voice somewhere else
//
// It also writes voice/durations.json, which the page uses to pace the captions.
import { readFile, writeFile, mkdir, access } from 'node:fs/promises'
import { execFileSync } from 'node:child_process'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const voiceDir = join(here, '..', 'voice')
const spec = JSON.parse(await readFile(join(voiceDir, 'lines.json'), 'utf8'))
const args = process.argv.slice(2)
const flag = name => { const i = args.indexOf(name); return i >= 0 ? args.splice(i, 2)[1] : null }
const all = args.includes('--all') && args.splice(args.indexOf('--all'), 1)
const voice = flag('--voice') || spec.voice
const out = flag('--out') || voiceDir
const ids = args.length ? args : Object.keys(spec.lines)
const key = process.env.OPENAI_API_KEY
if (!key) { console.error('OPENAI_API_KEY is not set'); process.exit(1) }
await mkdir(out, { recursive: true })

const exists = p => access(p).then(() => true, () => false)
for (const id of ids) {
  const text = spec.lines[id]
  if (!text) { console.error(`no line ${id}`); continue }
  const file = join(out, `${id}.mp3`)
  if (!all && args.length === 0 && await exists(file)) continue
  const res = await fetch('https://api.openai.com/v1/audio/speech', {
    method: 'POST',
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ model: spec.model, voice, input: text, instructions: spec.instructions, response_format: 'mp3' }),
  })
  if (!res.ok) { console.error(id, res.status, await res.text()); process.exit(1) }
  await writeFile(file, Buffer.from(await res.arrayBuffer()))
  console.log('wrote', file)
}

// durations, for pacing the typed captions to the speech
const durations = {}
for (const id of Object.keys(spec.lines)) {
  const file = join(out, `${id}.mp3`)
  if (!await exists(file)) continue
  try {
    durations[id] = Number(execFileSync('ffprobe', ['-v', 'error', '-show_entries', 'format=duration', '-of', 'csv=p=0', file]).toString().trim())
  } catch { /* no ffprobe: the page falls back to a reading speed */ }
}
await writeFile(join(out, 'durations.json'), JSON.stringify(durations, null, 2) + '\n')
