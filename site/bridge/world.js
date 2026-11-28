// Where the ship is, where it looks, and where things in the city land on screen.
//
// Each station of the tour is a painted plate (art/). The camera looks at a
// plate through the canopy: a centre on the plate, a zoom and a roll, around
// a focus point in the middle of the canopy. Flying from one station to the
// next pushes into the plate with a speed smear, banks, sends a tower past
// close, and comes out in the next plate. The same maths places the HTML
// hotspots (docking bays, billboard panels, the relay) over the picture, so a
// click lands on what you see.
//
// All lengths here are CSS pixels; the renderers scale them to canvas pixels.

const ease = {
  in: x => x * x * x,
  out: x => 1 - (1 - x) ** 3,
  inOut: x => (x < 0.5 ? 4 * x * x * x : 1 - (-2 * x + 2) ** 3 / 2),
}
const clamp01 = x => Math.max(0, Math.min(1, x))
const smooth = (a, b, x) => { const t = clamp01((x - a) / (b - a)); return t * t * (3 - 2 * t) }
const bump = (x, a, b) => smooth(a, (a + b) / 2, x) * (1 - smooth((a + b) / 2, b, x))
const lerp = (a, b, t) => a + (b - a) * t

export const FLIGHT_SECONDS = 3.8

export function createWorld(manifest, { framing = {} } = {}) {
  const info = name => manifest[name]
  const view = { w: innerWidth, h: innerHeight, focus: [innerWidth / 2, innerHeight * 0.38], canopy: null }
  const cockpit = { scale: 1, x: 0, y: 0 }
  let cockpitAlphaBox = null // the canopy's box in cockpit pixels, found from its alpha

  // the camera on the plate being looked at, and during a flight the one being flown into
  const cam = { plate: null, cx: 0, cy: 0, zoom: 1.1, roll: 0 }
  const next = { plate: null, cx: 0, cy: 0, zoom: 1.1, roll: 0 }
  const target = { cx: 0, cy: 0, zoom: 1.1 } // where the camera eases to at rest
  let fade = 0
  let flight = null
  const fx = {
    blur: 0, haze: 0, speed: 0, shake: [0, 0],
    tower: null, traffic: null, trafficNext: 6,
    link: 0, pod: null, scan: null, warp: 0,
  }

  // the plate only has to fill the canopy: the dashboard hides the rest
  const box = () => view.canopy || { x0: 0, y0: 0, x1: view.w, y1: view.h }
  function coverScale(name) {
    const m = info(name)
    const b = box()
    return Math.max((b.x1 - b.x0) / m.width, (b.y1 - b.y0) / m.height)
  }

  // the centre that puts a plate's horizon about 62% down the canopy
  const zoomOf = (name, z) => z * (framing[name]?.zoom ?? 1)
  function home(name, zoom = 1.12) {
    const m = info(name)
    const b = box()
    const s = coverScale(name) * zoom
    const at = framing[name]?.at ?? 0.62 // how far down the canopy the horizon sits
    return { cx: m.width / 2, cy: (m.horizonY ?? 0.56) * m.height - (at - 0.5) * (b.y1 - b.y0) / s }
  }

  function clampCam(c) {
    const m = info(c.plate)
    const s = coverScale(c.plate) * c.zoom
    const [fx_, fy] = view.focus
    const b = box()
    const minX = (fx_ - b.x0) / s, maxX = m.width - (b.x1 - fx_) / s
    const minY = (fy - b.y0) / s, maxY = m.height - (b.y1 - fy) / s
    c.cx = minX > maxX ? m.width / 2 : Math.max(minX, Math.min(maxX, c.cx))
    c.cy = minY > maxY ? m.height / 2 : Math.max(minY, Math.min(maxY, c.cy))
  }

  function toScreen(c, x, y) {
    const s = coverScale(c.plate) * c.zoom
    const dx = (x - c.cx) * s, dy = (y - c.cy) * s
    const co = Math.cos(c.roll), si = Math.sin(c.roll)
    return [view.focus[0] + co * dx - si * dy, view.focus[1] + si * dx + co * dy]
  }

  function resize(w, h) {
    view.w = w
    view.h = h
    const m = info('cockpit')
    if (m) {
      // cover, kept to the bottom so the dashboard always shows
      cockpit.scale = Math.max(w / m.width, h / m.height)
      cockpit.x = (w - m.width * cockpit.scale) / 2
      cockpit.y = h - m.height * cockpit.scale
      if (cockpitAlphaBox) {
        const b = cockpitAlphaBox
        const x0 = cockpit.x + b.x0 * cockpit.scale, x1 = cockpit.x + b.x1 * cockpit.scale
        const y0 = cockpit.y + b.y0 * cockpit.scale, y1 = cockpit.y + b.y1 * cockpit.scale
        view.canopy = { x0: Math.max(0, x0), x1: Math.min(w, x1), y0: Math.max(0, y0), y1: Math.min(h, y1) }
        view.focus = [w / 2, (view.canopy.y0 + view.canopy.y1) / 2]
      }
    }
    if (cam.plate) clampCam(cam)
    if (next.plate) clampCam(next)
  }

  // Find the canopy from the cockpit's alpha: the box round the see-through part.
  function measureCockpit(bitmap) {
    const k = 200 / bitmap.width
    const cw = 200, ch = Math.max(1, Math.round(bitmap.height * k))
    const c = new OffscreenCanvas(cw, ch).getContext('2d', { willReadFrequently: true })
    c.drawImage(bitmap, 0, 0, cw, ch)
    const d = c.getImageData(0, 0, cw, ch).data
    let x0 = cw, x1 = 0, y0 = ch, y1 = 0
    for (let y = 0; y < ch; y++) for (let x = 0; x < cw; x++) {
      if (d[(y * cw + x) * 4 + 3] < 100) { x0 = Math.min(x0, x); x1 = Math.max(x1, x); y0 = Math.min(y0, y); y1 = Math.max(y1, y) }
    }
    if (x1 > x0) cockpitAlphaBox = { x0: x0 / k, x1: x1 / k, y0: y0 / k, y1: y1 / k }
    resize(view.w, view.h)
  }

  function place(name) {
    cam.plate = name
    const z0 = zoomOf(name, 1.12), z1 = zoomOf(name, 1.16)
    Object.assign(cam, home(name, z0), { zoom: z0, roll: 0 })
    Object.assign(target, home(name, z1), { zoom: z1 })
    clampCam(cam)
  }

  function flyTo(name, { direction = 1, tower = Math.random() < 0.5 ? 'a' : 'b' } = {}) {
    if (!info(name)) return Promise.resolve()
    next.plate = name
    const z = zoomOf(name, 1.1)
    Object.assign(next, home(name, z), { zoom: z, roll: 0 })
    clampCam(next)
    return new Promise(resolve => {
      flight = { t: 0, from: { ...cam }, direction, tower, resolve, towerSide: direction }
    })
  }

  function lookAt(x, y, zoom) {
    target.cx = x
    target.cy = y
    target.zoom = zoom
  }
  function lookHome() {
    if (!cam.plate) return
    const zoom = zoomOf(cam.plate, 1.16)
    Object.assign(target, home(cam.plate, zoom), { zoom })
  }

  function step(dt, time, mouse, motion) {
    if (flight) {
      flight.t += dt / FLIGHT_SECONDS
      const f = clamp01(flight.t)
      const from = flight.from
      // push in, smear, bank
      const push = ease.in(clamp01(f / 0.58))
      cam.zoom = from.zoom * (1 + 1.7 * push)
      cam.cx = lerp(from.cx, info(cam.plate).width / 2, push * 0.5)
      cam.cy = from.cy
      cam.roll = flight.direction * 0.06 * Math.sin(Math.PI * f)
      clampCam(cam)
      const g = clamp01((f - 0.42) / 0.58)
      next.zoom = zoomOf(next.plate, 1.1) * (1 + 0.06 * ease.out(g))
      next.roll = cam.roll * (1 - g)
      clampCam(next)
      fade = smooth(0.42, 0.62, f)
      fx.blur = 2.4 * bump(f, 0.05, 0.95)
      fx.haze = 0.4 * bump(f, 0.3, 0.75)
      fx.speed = bump(f, 0.0, 1.0)
      // a tower close by, rushing past on the outside of the turn
      const e = clamp01((f - 0.14) / 0.6)
      if (e > 0 && e < 1) {
        // a building a little to the side, coming out of the haze and past us
        const d = lerp(3.2, 0.3, ease.in(e))
        const side = flight.towerSide
        fx.tower = {
          which: flight.tower,
          x: view.focus[0] + side * view.w * 0.3 / d,
          y: view.focus[1] + view.h * 0.3 / d,
          h: view.h * 2.0 / d,
          a: smooth(0, 0.25, e) * (1 - smooth(0.92, 1, e)),
          mirror: side < 0 ? -1 : 1,
          blur: 60 * fx.speed / d,
        }
      } else fx.tower = null
      if (f >= 1) {
        Object.assign(cam, next)
        const z = zoomOf(cam.plate, 1.16)
        Object.assign(target, home(cam.plate, z), { zoom: z })
        next.plate = null
        fade = 0
        fx.blur = fx.haze = fx.speed = 0
        fx.tower = null
        const done = flight.resolve
        flight = null
        done()
      }
    } else if (cam.plate) {
      // at rest: drift toward the target, sway on the air, lean with the pointer
      const k = 1 - Math.exp(-dt * 1.1)
      cam.zoom += (target.zoom + (motion ? 0.012 * Math.sin(time * 0.13) : 0) - cam.zoom) * k
      const m = info(cam.plate)
      const lean = 0.012 * m.width
      cam.cx += (target.cx + mouse[0] * lean - cam.cx) * k
      cam.cy += (target.cy - mouse[1] * lean * 0.5 + (motion ? Math.sin(time * 0.47) * m.height * 0.002 : 0) - cam.cy) * k
      cam.roll += ((motion ? Math.sin(time * 0.31) * 0.004 : 0) - mouse[0] * 0.01 - cam.roll) * k
      clampCam(cam)
    }

    // engine shake, more in flight
    const amp = (fx.speed * 3.5 + 0.35) * (motion ? 1 : 0)
    fx.shake = [Math.sin(time * 37.0) * amp * 0.6 + Math.sin(time * 23.0) * amp * 0.4, Math.sin(time * 29.0 + 1.3) * amp]

    // traffic now and then, at rest
    if (!flight && motion) {
      fx.trafficNext -= dt
      if (fx.trafficNext <= 0 && !fx.traffic) {
        const dir = Math.random() < 0.5 ? 1 : -1
        fx.traffic = { t: 0, dir, w: 0.1 + Math.random() * 0.07, lift: Math.random() * 0.08 }
        fx.trafficNext = 9 + Math.random() * 9
      }
    }
    if (fx.traffic) {
      fx.traffic.t += dt / 5.5
      if (fx.traffic.t >= 1 || flight) fx.traffic = null
    }
    if (fx.pod) {
      fx.pod.t += dt / 2.6
      if (fx.pod.t >= 1) { const r = fx.pod.resolve; fx.pod = null; r() }
    }
    if (fx.scan) {
      fx.scan.t += dt / 1.5
      if (fx.scan.t >= 1) fx.scan = null
    }
  }

  // ---- what the renderers read ----------------------------------------

  function spireOf(c) {
    const s = c.plate && info(c.plate)?.spire
    return s ? toScreen(c, s.x, s.y) : null
  }

  function frame(time, weather, k, extra) {
    const W = new Float32Array(48)
    const camVec = c => [coverScale(c.plate) * c.zoom * k, c.cx, c.cy, c.roll]
    const a = cam.plate ? info(cam.plate) : { width: 1, height: 1 }
    const b = next.plate ? info(next.plate) : a
    const nb = next.plate ? next : cam
    const spire = spireOf(cam)
    const horizon = cam.plate ? toScreen(cam, 0, (a.horizonY ?? 0.56) * a.height)[1] : view.h * 0.55
    const pod = fx.pod ? podPos() : null
    const tw = fx.tower
    const tr = fx.traffic
    W.set([
      view.w * k, view.h * k, time, weather.flash,
      ...camVec(cam),
      ...(next.plate ? camVec(next) : camVec(cam)),
      a.width, a.height, fade, fx.blur,
      b.width, b.height, view.focus[0] * k, view.focus[1] * k,
      ...(spire ? [spire[0] * k, spire[1] * k, 1, fx.link] : [0, 0, 0, 0]),
      ...(pod ? [pod[0] * k, pod[1] * k, pod[2], fx.warp] : [0, 0, 0, fx.warp]),
      weather.boltX * view.w * k, weather.boltSeed, weather.bolt, fx.scan ? ease.inOut(fx.scan.t) * 1.1 - 0.05 : -1,
      fx.scan?.allowed ? 1 : 0, fx.speed, horizon * k, fx.haze,
      ...(tw ? [tw.x * k, tw.y * k, tw.h * k, tw.a] : [0, 0, 0, 0]),
      tw ? (tw.which === 'a' ? 0 : 1) : 0, tw ? tw.mirror : 1, tw ? tw.blur * k : 0, 0,
      ...(tr ? [lerp(tr.dir > 0 ? -0.2 : 1.2, tr.dir > 0 ? 1.2 : -0.2, tr.t) * view.w * k, (horizon - view.h * (0.07 + tr.lift) + Math.sin(time * 1.7) * 3) * k, tr.w * view.w * k, Math.min(1, Math.sin(Math.PI * tr.t) * 2) * 0.9] : [0, 0, 0, 0]),
    ])
    void nb
    const C = new Float32Array(16)
    C.set([
      view.w * k, view.h * k, time, weather.flash,
      cockpit.scale * k, cockpit.x * k, cockpit.y * k, extra.power,
      info('cockpit')?.width || 1, info('cockpit')?.height || 1, fx.shake[0] * k, fx.shake[1] * k,
      extra.clear, 0.85, extra.wet ?? 1, extra.warm ?? 1,
    ])
    return { plates: [cam.plate, next.plate || cam.plate], world: W, composite: C }
  }

  function podPos() {
    const p = fx.pod
    const e = ease.out(p.t)
    const end = spireOf(cam) || [view.focus[0], view.focus[1] - view.h * 0.1]
    const start = [view.w * 0.5, view.h * 0.98]
    const arc = Math.sin(Math.PI * e) * view.h * 0.08
    return [lerp(start[0], end[0], e), lerp(start[1], end[1], e) - arc, Math.sin(Math.PI * Math.min(1, p.t * 1.1)) * 1.2 + 0.2]
  }

  return {
    view, cam, fx, cockpit,
    get flying() { return !!flight },
    resize, measureCockpit, place, flyTo, lookAt, lookHome, step, frame,
    toScreen: (x, y) => toScreen(cam, x, y),
    // the cockpit's pixels to the page's: for the dashboard screens
    cockpitToScreen: (x, y) => [cockpit.x + x * cockpit.scale + fx.shake[0], cockpit.y + y * cockpit.scale + fx.shake[1]],
    launchPod: () => new Promise(resolve => { fx.pod = { t: 0, resolve } }),
    scan: allowed => { fx.scan = { t: 0, allowed } },
  }
}
