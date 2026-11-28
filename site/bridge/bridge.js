// The bridge: loading, the frame loop, the weather, and the flight plan.
//
// Six stations, each a painted plate of the city (art/). The ship flies between
// them (world.js); at each one the ship computer speaks (voice/), the canopy's
// HUD marks what to look at, and the dashboard's centre screen is where you act.
// Every feature is something you do to the world: dock at a provider's bay,
// launch a sandbox along the rail to the relay, light up the atrium's eight
// billboards, send a request through the gate.

import { createAudio } from './audio.js'
import { createGpu } from './gpu.js'
import { createFlat } from './flat.js'
import { createWorld, FLIGHT_SECONDS } from './world.js'

const $ = id => document.getElementById(id)
const params = new URLSearchParams(location.search)
const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches
const audio = createAudio()
const wait = ms => new Promise(r => setTimeout(r, ms))
let motion = !reduced

// ---- small DOM helper ----------------------------------------------------------

function h(tag, props = {}, ...kids) {
  const el = document.createElement(tag)
  for (const [k, v] of Object.entries(props)) {
    if (k === 'class') el.className = v
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v)
    else if (v === true) el.setAttribute(k, '')
    else if (v !== false && v != null) el.setAttribute(k, v)
  }
  for (const kid of kids.flat()) if (kid != null) el.append(kid)
  return el
}

// ---- state ---------------------------------------------------------------------------

const SANDBOX = 'sbx_7fk2q9'
const state = { provider: null, launched: false, station: -1, busy: false, power: 0, powerTo: 0, clear: 0, clearTo: 0 }
const weather = { flash: 0, bolt: 0, boltX: 0.5, boltSeed: 0, next: 5 + Math.random() * 4, strokes: [] }
let world = null
let renderer = null
let manifest = null
let lines = {}

// ---- captions, in step with the voice -----------------------------------------------------

let typing = 0
let sayGen = 0
async function say(id, text = lines[id] || '') {
  const el = $('caption')
  const gen = ++sayGen
  clearInterval(typing)
  const seconds = await audio.say(id)
  if (gen !== sayGen) return // a newer line took over while this one loaded
  if (!motion) { el.textContent = text; return }
  const total = Math.max(seconds * 0.9, text.length * 0.032)
  const started = performance.now()
  el.textContent = ''
  typing = setInterval(() => {
    const k = Math.min(1, (performance.now() - started) / 1000 / total)
    el.textContent = text.slice(0, Math.ceil(text.length * k))
    if (k >= 1) clearInterval(typing)
  }, 30)
}

// ---- the centre screen's console -------------------------------------------------------------

let deckGen = 0
function terminal({ input = false, onCommand } = {}) {
  const out = h('div', { class: 'term', role: 'log', 'aria-label': 'Console' })
  const field = h('input', { 'aria-label': 'Type a command', autocomplete: 'off', spellcheck: 'false', placeholder: 'type help' })
  const el = h('div', {}, out)
  if (input) {
    el.append(h('label', { class: 'term__in' }, h('span', {}, '$'), field))
    field.addEventListener('keydown', e => {
      e.stopPropagation()
      if (e.key !== 'Enter') { if (e.key.length === 1) audio.tick(); return }
      const cmd = field.value.trim()
      field.value = ''
      if (!cmd) return
      line([['c', '$ '], ['', cmd]])
      onCommand?.(cmd)
    })
  }
  function line(parts) {
    const row = h('div')
    for (const [cls, text] of parts) row.append(cls ? h('span', { class: cls }, text) : text)
    out.append(row)
    out.scrollTop = out.scrollHeight
  }
  const gen = deckGen
  async function play(rows, gap = 240) {
    for (const r of rows) {
      if (gen !== deckGen) return
      // a row is a string, one [class, text] part, or a list of parts
      line(typeof r === 'string' ? [['', r]] : typeof r[0] === 'string' ? [r] : r)
      audio.blip()
      await wait(motion ? gap : 0)
    }
  }
  return { el, line, play, field, clear: () => { out.textContent = '' } }
}

// ---- the stations ------------------------------------------------------------------------------

const PROVIDERS = [
  { name: 'DAYTONA', note: 'your Daytona account', cmd: 'farstar connections add my-daytona --provider daytona --credential api_key=@daytona.key' },
  { name: 'E2B', note: 'your E2B account', cmd: 'farstar connections add my-e2b --provider e2b --credential api_key=@e2b.key' },
  { name: 'DOCKER', note: 'your own machine', cmd: 'farstar local start   # adds your Docker by itself' },
]

const SYSTEMS = [
  ['commands', 'COMMANDS', 'exec', 'Run a command, get its output and exit code.', [`$ farstar exec ${SANDBOX} -- uname -a`, ['ok', 'Linux sbx 6.8.0 x86_64 GNU/Linux'], ['c', 'exit 0']]],
  ['files', 'FILES', 'fs', 'Read and write files in the sandbox.', ['write /work/hello.txt  12 B', ['ok', 'read  /work/hello.txt  "hello, pilot"']]],
  ['terminals', 'TERMINALS', 'pty', 'An interactive terminal session.', ['pty 120x32 · resize · reconnect', ['ok', 'root@sbx:/work# _']]],
  ['ports', 'PORTS', 'fwd', 'Reach a port a process listens on.', ['forward localhost:5173 → sandbox:5173', ['ok', 'listening']]],
  ['previews', 'PREVIEWS', 'url', 'Share a URL that serves a port.', ['preview 5173', ['ok', `https://5173-${SANDBOX}.preview.example.com`]]],
  ['desktop', 'DESKTOP', 'vnc', "Watch and use the sandbox's desktop.", ['desktop stream 1280x800', ['ok', 'connected']]],
  ['tunnel', 'TUNNEL', 'tun', 'Work with the sandbox as if it were local.', ['tunnel up', ['ok', 'sandbox reachable from localhost']]],
  ['secrets', 'SECRETS', 'proxy', 'Real secrets never enter the sandbox.', ['env OPENAI_API_KEY=fs_placeholder_…', ['ok', 'swapped at the proxy, allowed hosts only']]],
]

// a corner-bracket target on something in the city
function target({ x, y, size = 70, label, note, left = false, onClick, lock = false }) {
  const el = h(onClick ? 'button' : 'div', {
    class: `target${left ? ' left' : ''}${onClick ? '' : ' static'}${lock ? ' lock' : ''}`,
    type: onClick ? 'button' : null,
    onclick: onClick,
  }, h('i'), h('span', { class: 'tag' }, label, note ? h('small', {}, note) : null))
  el.style.setProperty('--s', `${size}px`)
  return { el: h('div', { class: 'spot' }, el), x, y, button: el }
}

const STATIONS = [
  {
    id: 'approach', name: 'APPROACH', sub: 'THE RELAY', plate: 'plate-approach',
    spots: m => [target({ x: m.spire.x, y: m.spire.y + (m.horizonY * m.height - m.spire.y) * 0.3, size: 54, label: 'RELAY', note: 'agents dial out to it', lock: true })],
    center: () => [
      h('h2', {}, 'FARSTAR'),
      h('p', {}, 'The session layer for any sandbox: one agent, relay and secret proxy, on whichever provider you already use, with your own keys.'),
      h('p', { class: 'sub' }, 'Open source · Apache-2.0 · by Trevize · early development'),
    ],
  },
  {
    id: 'docks', name: 'DOCKS', sub: 'CONNECT A PROVIDER', plate: 'plate-docks',
    ready: () => !!state.provider,
    spots: m => m.bays.map((b, i) => target({
      x: b.x, y: b.y, size: 96, label: PROVIDERS[i].name, note: PROVIDERS[i].note, left: i === 2,
      onClick: () => dock(i),
    })),
    center: () => {
      const term = terminal()
      current.term = term
      if (state.provider) term.line([['ok', `docked · ${state.provider.name}`]])
      return [
        h('h2', {}, 'CONNECT A PROVIDER'),
        h('div', { class: 'row' }, PROVIDERS.map((p, i) => h('button', { class: 'btn', type: 'button', onclick: () => dock(i) }, p.name))),
        term.el,
      ]
    },
  },
  {
    id: 'launch', name: 'LAUNCH', sub: 'CREATE A SANDBOX', plate: 'plate-launch',
    ready: () => state.launched,
    spots: m => [target({ x: m.spire.x, y: m.spire.y + (m.horizonY * m.height - m.spire.y) * 0.3, size: 54, label: 'RELAY', note: state.launched ? 'link established' : 'waiting for an agent', lock: true })],
    center: () => {
      const term = terminal()
      current.term = term
      const btn = h('button', { class: 'btn primary', type: 'button', onclick: () => launch(btn) }, state.launched ? 'LAUNCHED' : 'LAUNCH SANDBOX')
      if (state.launched) term.line([['ok', `${SANDBOX} · relay ⇄ agent`]])
      return [h('h2', {}, 'CREATE A SANDBOX'), h('div', { class: 'row' }, btn), term.el]
    },
  },
  {
    id: 'core', name: 'THE CORE', sub: 'EIGHT SYSTEMS', plate: 'plate-core', hudMid: true, // between the billboard rows
    spots: m => m.screens.slice(0, SYSTEMS.length).map((s, i) => {
      const [, name, tag, desc] = SYSTEMS[i]
      const el = h('button', { class: 'panel', type: 'button', 'aria-pressed': 'false', onclick: () => system(i, el) },
        h('em', {}, tag), h('b', {}, name), h('small', {}, desc))
      return { el, corners: s.corners }
    }),
    center: () => {
      const term = terminal({ input: true, onCommand: c => runCommand(term, c) })
      current.term = term
      term.line([['c', 'touch a panel, or type a command. try help']])
      return [term.el]
    },
  },
  {
    id: 'checkpoint', name: 'THE GATE', sub: 'SECRET PROXY', plate: 'plate-checkpoint',
    spots: () => [target({ x: 836, y: 330, size: 80, label: 'EGRESS PROXY', note: 'swaps secrets, allowed hosts only', lock: true })],
    center: () => {
      const sb = h('span', {}, 'placeholder')
      const px = h('span', {}, 'proxy')
      const host = h('span', {}, 'host')
      current.wire = { px, host }
      return [
        h('h2', {}, 'SECRET PROXY'),
        h('div', { class: 'wire' }, sb, h('i', {}, '→'), px, h('i', {}, '→'), host),
        h('div', { class: 'row' },
          h('button', { class: 'btn', type: 'button', onclick: () => send('api.openai.com', true) }, 'CALL api.openai.com'),
          h('button', { class: 'btn', type: 'button', onclick: () => send('exfil.example', false) }, 'CALL exfil.example')),
      ]
    },
  },
  {
    id: 'edge', name: 'ABOVE THE CLOUDS', sub: 'QUICKSTART', plate: 'plate-edge', warm: 0.6,
    center: () => {
      const cmds = ['curl -fsSL https://farstar.sh/install | sh', 'farstar create --image debian:stable-slim', 'farstar exec ID -- uname -a', 'farstar opencode']
      const engage = h('button', { class: 'btn primary', type: 'button', onclick: () => jump(engage) }, 'ENGAGE')
      const copy = h('button', { class: 'btn', type: 'button', onclick: () => { navigator.clipboard?.writeText(cmds.join('\n')); copy.textContent = 'COPIED'; audio.blip() } }, 'COPY')
      return [
        h('p', { class: 'sub' }, h('span', { class: 'flag' }, 'UNRELEASED'), 'build from source until releases are out'),
        h('div', { class: 'term' }, cmds.map(c => h('div', {}, h('span', { class: 'c' }, '$ '), c))),
        h('div', { class: 'row' }, engage, copy,
          h('a', { class: 'btn', href: 'https://github.com/trevize-dev/farstar' }, 'GITHUB'),
          h('a', { class: 'btn', href: '/' }, 'MANUAL')),
      ]
    },
  },
]

const current = { spots: [], term: null, wire: null }
const done = new Set()

// ---- what the pilot does at each station ---------------------------------------------------

function dock(i) {
  if (state.busy) return
  const p = PROVIDERS[i]
  state.provider = p
  const bay = manifest['plate-docks'].bays[i]
  world.lookAt(bay.x, bay.y - 30, 1.75)
  audio.dock()
  current.spots.forEach((s, j) => s.button?.classList.toggle('on', j === i))
  current.term?.clear()
  current.term?.play([['c', `$ ${p.cmd}`], ['ok', `docked · ${p.name} · ${p.note}`]], 300)
  telemetry('tm-prov', p.name, true)
  say('docked')
  markDone()
}

async function launch(btn) {
  if (state.launched || state.busy) return
  state.busy = true
  btn.disabled = true
  route()
  const where = state.provider?.name || 'DOCKER'
  audio.launch()
  const flying = world.launchPod()
  const term = current.term
  await term.play([
    ['c', '$ farstar create --image debian:stable-slim'],
    ['', `creating in your ${where} account…`],
    ['', 'uploading farstar-agent (linux/amd64)'],
    ['', 'agent started · dialing out to relay…'],
  ], 560)
  await flying
  state.launched = true
  state.busy = false
  btn.textContent = 'LAUNCHED'
  world.fx.link = 1
  audio.link()
  term.play([['ok', 'link established · relay ⇄ agent'], ['ok', SANDBOX]])
  telemetry('tm-sbx', SANDBOX, true)
  telemetry('tm-link', 'ONLINE', true)
  const relay = current.spots[0]?.button?.querySelector('small')
  if (relay) relay.textContent = 'link established'
  say('launched')
  markDone()
}

function system(i, el) {
  const [id, , , desc, out] = SYSTEMS[i]
  for (const s of current.spots) s.el.setAttribute('aria-pressed', String(s.el === el))
  audio.select()
  current.term.clear()
  current.term.line([['c', desc]])
  current.term.play(out, 200)
  say(`sys-${id}`)
}

function send(host, allowed) {
  const { px, host: hostEl } = current.wire
  for (const n of [px, hostEl]) n.classList.remove('hot', 'red')
  hostEl.textContent = host
  px.textContent = allowed ? 'real key' : 'no swap'
  px.classList.add(allowed ? 'hot' : 'red')
  hostEl.classList.add(allowed ? 'hot' : 'red')
  world.scan(allowed)
  if (allowed) audio.link()
  else audio.deny()
  say(allowed ? 'allowed' : 'denied')
  markDone()
}

async function jump(btn) {
  if (state.busy) return
  state.busy = true
  btn.disabled = true
  route()
  audio.jump()
  const t0 = performance.now()
  await new Promise(resolve => {
    const tick = () => {
      const t = (performance.now() - t0) / 1000
      world.fx.warp = t < 3.4 ? Math.min(1, (t / 3.4) ** 2) : Math.max(0, 1 - (t - 3.4) / 1.2)
      if (t < 4.6) requestAnimationFrame(tick)
      else { world.fx.warp = 0; resolve() }
    }
    tick()
  })
  state.busy = false
  btn.disabled = false
  say('arrived')
  markDone()
}

function runCommand(term, cmd) {
  const c = cmd.replace(/\s+/g, ' ')
  if (c === 'help') {
    term.play([['c', 'try:'], `farstar exec ${SANDBOX} -- ls /`, `farstar exec ${SANDBOX} -- echo $OPENAI_API_KEY`, 'farstar ls', 'ssh sandbox', 'clear'], 50)
  } else if (c === 'clear') term.clear()
  else if (/^farstar (ls|list)/.test(c)) {
    term.play(state.launched ? [['ok', `${SANDBOX}  RUNNING  ${(state.provider?.name || 'docker').toLowerCase()}  debian:stable-slim`]] : [['c', 'no sandboxes: launch one at LAUNCH']])
  } else if (/^farstar exec \S+ -- /.test(c)) {
    if (!state.launched) { term.play([['bad', 'no sandbox in flight. launch one first.']]); return }
    const inner = c.split(' -- ')[1]
    const outs = {
      'uname -a': [['ok', 'Linux sbx 6.8.0 x86_64 GNU/Linux']],
      'ls /': [['ok', 'bin boot dev etc home lib opt proc root run srv tmp usr var work']],
      whoami: [['ok', 'root']],
      pwd: [['ok', '/work']],
      'echo $OPENAI_API_KEY': [['ok', 'fs_placeholder_9c1e…'], ['c', 'a placeholder: the real key never came aboard']],
    }
    term.play([...(outs[inner] || [['c', `(simulated) ${inner}: ok`]]), ['c', 'exit 0']], 110)
  } else if (/^(ssh|nc|telnet)\b/.test(c)) {
    term.play([['bad', 'refused: nothing connects in. the agent dials out to the relay.']])
  } else term.play([['bad', `unknown: ${c}`], ['c', 'type help']])
}

// ---- moving between stations ----------------------------------------------------------------

function markDone() { done.add(state.station); route() }

function route() {
  const items = $('route').children
  for (let i = 0; i < items.length; i++) {
    if (i === state.station) items[i].setAttribute('aria-current', 'step')
    else items[i].removeAttribute('aria-current')
    items[i].classList.toggle('done', done.has(i) && i !== state.station)
  }
  const st = STATIONS[state.station]
  $('back').disabled = state.station <= 0 || state.busy
  $('next').disabled = state.station >= STATIONS.length - 1 || state.busy
  $('next').textContent = st?.ready && !st.ready() ? 'SKIP ›' : 'FLY ›'
}

async function go(i, { first = false } = {}) {
  if (i < 0 || i >= STATIONS.length || i === state.station || state.busy || world.flying) return
  const from = state.station
  if (from >= 0 && !STATIONS[from].ready) done.add(from)
  deckGen++
  state.busy = true
  state.station = i
  const st = STATIONS[i]
  clearSpots()
  clearInterval(typing)
  sayGen++
  $('caption').textContent = ''
  $('hud-title').classList.add('out')
  $('scr-center').replaceChildren()
  route()
  if (first || !motion) {
    world.place(st.plate)
  } else {
    $('transit').hidden = false
    $('transit-to').textContent = `→ ${st.name}`
    const dir = i > from ? 1 : -1
    audio.roar(FLIGHT_SECONDS)
    audio.whoosh(FLIGHT_SECONDS * 0.5, dir)
    world.lookHome()
    await world.flyTo(st.plate, { direction: dir })
    $('transit').hidden = true
  }
  state.busy = false
  $('st-no').textContent = String(i + 1).padStart(2, '0')
  $('st-name').textContent = st.name
  $('st-sub').textContent = st.sub
  $('hud-title').classList.remove('out')
  document.body.classList.toggle('hud-mid', !!st.hudMid)
  $('scr-center').replaceChildren(...st.center())
  showSpots(st)
  route()
  say(st.id)
}

function clearSpots() {
  for (const s of current.spots) s.el.remove()
  current.spots = []
  current.term = null
  current.wire = null
}

function showSpots(st) {
  if (!st.spots) return
  current.spots = st.spots(manifest[st.plate])
  for (const s of current.spots) $('hotspots').append(s.el)
  placeSpots()
}

// A CSS matrix3d that maps a w x h box onto four screen corners (TL, TR, BR, BL).
function quad(w, hgt, [[x0, y0], [x1, y1], [x2, y2], [x3, y3]]) {
  const dx1 = x1 - x2, dx2 = x3 - x2, dx3 = x0 - x1 + x2 - x3
  const dy1 = y1 - y2, dy2 = y3 - y2, dy3 = y0 - y1 + y2 - y3
  const den = dx1 * dy2 - dx2 * dy1 || 1e-9
  const g = (dx3 * dy2 - dx2 * dy3) / den
  const k = (dx1 * dy3 - dx3 * dy1) / den
  const a = x1 - x0 + g * x1, b = x3 - x0 + k * x3
  const d = y1 - y0 + g * y1, e = y3 - y0 + k * y3
  return `matrix3d(${a / w},${d / w},0,${g / w},${b / hgt},${e / hgt},0,${k / hgt},0,0,1,0,${x0},${y0},0,1)`
}

function placeSpots() {
  for (const s of current.spots) {
    if (s.corners) {
      // inset a little, so the glow sits inside the painted frame
      const pts = s.corners.map(([x, y]) => world.toScreen(x, y))
      const cx = pts.reduce((a, p) => a + p[0], 0) / 4, cy = pts.reduce((a, p) => a + p[1], 0) / 4
      const inset = pts.map(([x, y]) => [cx + (x - cx) * 0.94, cy + (y - cy) * 0.9])
      s.el.style.transform = quad(200, 100, inset)
    } else {
      const [x, y] = world.toScreen(s.x, s.y)
      s.el.style.transform = `translate(${x.toFixed(1)}px, ${y.toFixed(1)}px) translate(-50%, -50%)`
    }
  }
}

// ---- layout: the HUD on the canopy, the CRTs on the painted screens ------------------------------

// Things pinned to the city are masked by the cockpit itself, so they pass
// behind the struts and the frame: the mask is the cockpit's alpha, inverted.
let maskUrl = ''
function cockpitMask(bitmap) {
  const w = 836, hh = Math.round(bitmap.height * w / bitmap.width)
  const c = document.createElement('canvas')
  c.width = w
  c.height = hh
  const g = c.getContext('2d', { willReadFrequently: true })
  g.drawImage(bitmap, 0, 0, w, hh)
  const img = g.getImageData(0, 0, w, hh)
  const d = img.data
  for (let i = 0; i < d.length; i += 4) { d[i + 3] = 255 - d[i + 3]; d[i] = d[i + 1] = d[i + 2] = 255 }
  g.putImageData(img, 0, 0)
  maskUrl = c.toDataURL('image/png')
}

function layout() {
  world.resize(innerWidth, innerHeight)
  const c = world.view.canopy || { x0: 0, y0: 0, x1: innerWidth, y1: innerHeight * 0.6 }
  const top = Math.max(c.y0, 40)
  const hud = $('hud').style
  hud.left = `${c.x0}px`
  hud.top = `${top}px`
  hud.width = `${c.x1 - c.x0}px`
  hud.height = `${c.y1 - top}px`
  const spots = $('hotspots').style
  if (maskUrl) {
    const ck = world.cockpit
    const m = manifest.cockpit
    spots.setProperty('mask-image', `url(${maskUrl})`)
    spots.setProperty('-webkit-mask-image', `url(${maskUrl})`)
    for (const pre of ['', '-webkit-']) {
      spots.setProperty(`${pre}mask-size`, `${m.width * ck.scale}px ${m.height * ck.scale}px`)
      spots.setProperty(`${pre}mask-position`, `${ck.x}px ${ck.y}px`)
      spots.setProperty(`${pre}mask-repeat`, 'no-repeat')
    }
  }
  const screens = manifest.cockpit.screens || []
  const rects = screens.map(s => {
    const [x0, y0] = world.cockpitToScreen(s.x, s.y)
    const [x1, y1] = world.cockpitToScreen(s.x + s.w, s.y + s.h)
    return { x: x0 - world.fx.shake[0], y: y0 - world.fx.shake[1], w: x1 - x0, h: y1 - y0 }
  })
  const centre = rects[1]
  const compact = rects.length < 3 || centre.w < 280 || rects.some(r => r.x < 0 || r.x + r.w > innerWidth || r.y + r.h > innerHeight)
  document.body.classList.toggle('compact', compact)
  ;['scr-left', 'scr-center', 'scr-right'].forEach((id, i) => {
    const s = $(id).style
    if (compact || !rects[i]) { s.left = s.top = s.width = s.height = ''; return }
    const r = rects[i]
    s.left = `${r.x}px`
    s.top = `${r.y}px`
    s.width = `${r.w}px`
    s.height = `${r.h}px`
  })
  if (!compact) document.documentElement.style.setProperty('--u', `${Math.max(9, Math.min(15, centre.w / 36)).toFixed(1)}px`)
  resizeCanvas()
}

// ---- telemetry on the left screen ---------------------------------------------------------------

function telemetry(id, text, ok) {
  const el = $(id)
  el.textContent = text
  el.className = ok ? 'ok' : 'off'
}
let teleClock = 0
let speed = 0
function telemetryTick(dt, t) {
  teleClock -= dt
  speed += ((world.flying ? 940 : 14) - speed) * (1 - Math.exp(-dt * 1.6))
  if (teleClock > 0) return
  teleClock = 0.15
  $('tm-spd').textContent = `${Math.round(speed + Math.sin(t * 3) * 2)} KM/H`
  $('tm-alt').textContent = `${Math.round(312 + Math.sin(t * 0.4) * 6 + (world.flying ? 40 : 0))} M`
  $('tm-hdg').textContent = `${String(Math.round((42 + Math.max(0, state.station) * 37 + (world.cam.roll || 0) * 300 + 360) % 360)).padStart(3, '0')}°`
  for (const bar of document.querySelectorAll('.bars i')) bar.style.setProperty('--h', `${15 + Math.random() * (world.flying ? 85 : 45)}%`)
}

// ---- weather -------------------------------------------------------------------------------------

function weatherTick(dt) {
  weather.next -= dt
  if (weather.next <= 0) strike()
  weather.flash *= Math.exp(-dt * 9)
  weather.bolt *= Math.exp(-dt * 7)
  for (const s of weather.strokes) {
    s.at -= dt
    if (s.at <= 0 && !s.done) {
      s.done = true
      weather.flash = Math.max(weather.flash, s.k)
      if (s.bolt) weather.bolt = 1.4
    }
  }
  weather.strokes = weather.strokes.filter(s => !s.done)
}
function strike(near = Math.random()) {
  weather.next = 8 + Math.random() * 14
  const above = STATIONS[state.station]?.id === 'edge'
  const bolt = near < 0.55 && !above
  if (bolt) { weather.boltX = 0.15 + Math.random() * 0.7; weather.boltSeed = Math.random() }
  const n = 2 + Math.floor(Math.random() * 3)
  for (let i = 0; i < n; i++) weather.strokes.push({ at: i * (0.06 + Math.random() * 0.12), k: (1 - i * 0.18) * (0.5 + 0.5 * (1 - near)) * (above ? 0.5 : 1), bolt: bolt && i === 0 })
  audio.thunder(near)
}

// ---- frame loop -------------------------------------------------------------------------------------

const canvas = $('stage')
let scale = 1
let slow = 0
let last = performance.now()
let time = 0
const mouse = [0, 0]
const mouseTo = [0, 0]

function resizeCanvas() {
  const dpr = Math.min(devicePixelRatio || 1, 1.5)
  let w = innerWidth * dpr * scale
  let hh = innerHeight * dpr * scale
  const k = Math.min(1, Math.sqrt(3.6e6 / (w * hh)))
  w = Math.max(2, Math.floor(w * k))
  hh = Math.max(2, Math.floor(hh * k))
  if (canvas.width !== w || canvas.height !== hh) { canvas.width = w; canvas.height = hh }
}

function frame(now) {
  const dt = Math.min(0.1, (now - last) / 1000)
  last = now
  if (motion) time += dt
  const ease = r => 1 - Math.exp(-dt * r)
  state.power += (state.powerTo - state.power) * ease(1.4)
  state.clear += (state.clearTo - state.clear) * ease(0.7)
  mouse[0] += (mouseTo[0] - mouse[0]) * ease(2)
  mouse[1] += (mouseTo[1] - mouse[1]) * ease(2)
  world.step(dt, time, motion ? mouse : [0, 0], motion)
  if (motion && state.clearTo > 0) weatherTick(dt)
  else { weather.flash = 0; weather.bolt = 0 }
  if (dt > 0.034) slow++
  else slow = Math.max(0, slow - 0.25)
  if (slow > 24 && scale > 0.55) { scale -= 0.1; slow = 0; resizeCanvas() }

  const st = STATIONS[state.station]
  const k = canvas.width / innerWidth
  if (renderer && !renderer.lost && world.cam.plate) {
    renderer.draw(canvas.width, canvas.height, world.frame(time, weather, k, { power: state.power, clear: state.clear, warm: st?.warm ?? 1 }), { clear: state.clear })
  }
  if (current.spots.length) {
    placeSpots()
    $('hotspots').style.opacity = world.flying ? '0' : '1'
  }
  if (!document.body.classList.contains('compact')) $('dash').style.transform = `translate(${world.fx.shake[0].toFixed(1)}px, ${world.fx.shake[1].toFixed(1)}px)`
  if (state.powerTo > 0) telemetryTick(dt, time)
  requestAnimationFrame(frame)
}

// ---- loading and power up ---------------------------------------------------------------------------

async function loadImage(name) {
  const res = await fetch(`art/${manifest[name].file}`)
  if (!res.ok) throw new Error(`${name}: ${res.status}`)
  const bitmap = await createImageBitmap(await res.blob(), { premultiplyAlpha: 'none', colorSpaceConversion: 'none' })
  renderer.upload(name, bitmap)
  if (name === 'cockpit') { world.measureCockpit(bitmap); cockpitMask(bitmap); layout() }
  return bitmap
}

let powered = false
async function powerUp() {
  if (powered) return
  powered = true
  audio.start()
  audio.powerUp()
  audio.preloadVoices(Object.keys(lines))
  $('boot').classList.add('off')
  setTimeout(() => { $('boot').hidden = true }, 1900)
  const quick = params.has('awake') || !motion
  state.powerTo = 1
  await wait(quick ? 0 : 900)
  $('topbar').hidden = false
  $('dash').hidden = false
  layout()
  say('online')
  await wait(quick ? 0 : 1200)
  audio.shutter()
  state.clearTo = 1
  await wait(quick ? 0 : 2600)
  $('hud').hidden = false
  if (motion) strike(0.2)
  go(0, { first: true })
}

function controls() {
  const flip = (id, fn) => $(id).addEventListener('click', e => {
    const on = e.currentTarget.getAttribute('aria-pressed') !== 'true'
    e.currentTarget.setAttribute('aria-pressed', String(on))
    fn(on)
  })
  flip('t-sound', on => audio.setEnabled(on))
  flip('t-voice', on => audio.setVoice(on))
  flip('t-motion', on => { motion = on })
  $('t-motion').setAttribute('aria-pressed', String(motion))
  // fullscreen: the button or F; the browser's own Escape leaves it
  const fullscreen = () => {
    if (document.fullscreenElement) document.exitFullscreen?.()
    else document.documentElement.requestFullscreen?.({ navigationUI: 'hide' }).catch(() => {})
  }
  $('t-full').addEventListener('click', fullscreen)
  document.addEventListener('fullscreenchange', () => $('t-full').setAttribute('aria-pressed', String(!!document.fullscreenElement)))
  if (!document.documentElement.requestFullscreen) $('t-full').hidden = true
  STATIONS.forEach((s, i) => $('route').append(h('li', { tabindex: '0', onclick: () => go(i), onkeydown: e => { if (e.key === 'Enter') go(i) } }, `${String(i + 1).padStart(2, '0')} ${s.name}`)))
  $('back').addEventListener('click', () => go(state.station - 1))
  $('next').addEventListener('click', () => go(state.station + 1))
  addEventListener('resize', () => { if (world && manifest) layout() })
  addEventListener('pointermove', e => { mouseTo[0] = (e.clientX / innerWidth - 0.5) * 2; mouseTo[1] = (e.clientY / innerHeight - 0.5) * -2 })
  addEventListener('keydown', e => {
    if (e.target instanceof HTMLInputElement) return
    if (!powered && (e.key === 'Enter' || e.key === ' ') && !$('power').disabled) { e.preventDefault(); powerUp(); return }
    if (!powered) return
    if (e.key === 'ArrowRight') go(state.station + 1)
    if (e.key === 'ArrowLeft') go(state.station - 1)
    if (e.key === 'l') strike(Math.random() * 0.4)
    if (e.key === 'f') $('t-full').click()
  })
  document.addEventListener('visibilitychange', () => audio.suspend(document.hidden))
  $('power').addEventListener('click', powerUp)
  setInterval(() => {
    const d = new Date()
    $('clock').textContent = `2087·${String(d.getMonth() + 1).padStart(2, '0')}·${String(d.getDate()).padStart(2, '0')} ${d.toTimeString().slice(0, 8)}`
  }, 1000)
}

async function main() {
  controls()
  ;[manifest, lines] = await Promise.all([
    fetch('art/manifest.json').then(r => r.json()),
    fetch('voice/lines.json').then(r => r.json()).then(j => j.lines).catch(() => ({})),
  ])
  // where each plate's horizon sits in the canopy, so the relay's tip stays in view
  world = createWorld(manifest, {
    framing: {
      'plate-approach': { at: 0.8 },
      'plate-launch': { at: 0.78 },
      'plate-core': { at: 0.64, zoom: 0.87 }, // all eight billboards in view
    },
  })
  resizeCanvas()
  if (!params.has('canvas2d')) {
    try { renderer = await createGpu(canvas) } catch (err) { console.warn('bridge: no WebGPU', err) }
  }
  if (!renderer) renderer = createFlat(canvas, world)
  document.documentElement.dataset.renderer = renderer.kind
  layout()
  // the cockpit and the first plate before anything else
  await Promise.all([loadImage('cockpit'), loadImage('plate-approach')])
  world.place('plate-approach')
  requestAnimationFrame(t => { last = t; frame(t) })
  $('power').disabled = false
  $('power-label').textContent = 'POWER UP'
  const rest = Object.keys(manifest).filter(n => n !== 'cockpit' && n !== 'plate-approach')
  Promise.all(rest.map(n => loadImage(n).catch(err => console.warn('bridge:', err))))
  if (params.has('awake')) powerUp()
}

main()
