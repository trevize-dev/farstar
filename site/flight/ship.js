// The Far Star, built from primitives to match the painted ship in art/cine: a
// stubby armoured hull, an amber glass dome at the nose, two round engines that
// burn cyan. A stand-in until there is a sculpted model, but one piece of
// geometry, so every settler is an instance of exactly the same ship.
//
// Forward is -Z, up is +Y, units are metres.

import * as THREE from './vendor/three.js'
import { U, ATMOS } from './atmos.js'

const HULL = [0.115, 0.125, 0.105]
const HULL_DARK = [0.06, 0.065, 0.058]
const OCHRE = [0.42, 0.21, 0.05]
const COPPER = [0.32, 0.14, 0.05]
const NOZZLE = [0.11, 0.07, 0.04]
const GLASS = [0.05, 0.025, 0.008]
const AMBER = [1.0, 0.42, 0.07]
const CYAN = [0.25, 1.0, 1.0]

export const ENGINES = [new THREE.Vector3(-1.05, -0.1, 6.35), new THREE.Vector3(1.05, -0.1, 6.35)]
export const MUZZLE = new THREE.Vector3(0, -1.2, -5.2)

function part(geo, { p = [0, 0, 0], r = [0, 0, 0], s = [1, 1, 1], c = HULL, e = [0, 0, 0], k = 0 }) {
  if (geo.index) geo = geo.toNonIndexed()
  geo.applyMatrix4(new THREE.Matrix4().compose(new THREE.Vector3(...p), new THREE.Quaternion().setFromEuler(new THREE.Euler(...r)), new THREE.Vector3(...s)))
  const n = geo.attributes.position.count
  const col = new Float32Array(n * 3), emi = new Float32Array(n * 4)
  for (let i = 0; i < n; i++) { col.set(c, i * 3); emi.set([e[0], e[1], e[2], k], i * 4) }
  geo.setAttribute('aCol', new THREE.BufferAttribute(col, 3))
  geo.setAttribute('aEmi', new THREE.BufferAttribute(emi, 4))   // w: 1 for engine light, which follows power
  geo.deleteAttribute('uv')
  return geo
}

export function shipGeometry() {
  const box = (w, h, d) => new THREE.BoxGeometry(w, h, d)
  const cyl = (rt, rb, l, seg = 20, open = false) => new THREE.CylinderGeometry(rt, rb, l, seg, 1, open)
  const X = Math.PI / 2
  const parts = [
    part(box(4.0, 2.6, 8.0), { p: [0, 0, 0.5] }),
    part(box(3.2, 0.9, 5.0), { p: [0, 1.6, 1.5], c: HULL_DARK }),
    part(box(3.0, 0.35, 6.4), { p: [0, -1.45, 0.6], c: HULL_DARK }),
    // armour bands
    part(box(4.22, 2.82, 0.75), { p: [0, 0, -2.3], c: OCHRE }),
    part(box(4.22, 2.82, 0.75), { p: [0, 0, 3.3], c: OCHRE }),
    part(box(3.42, 1.0, 0.65), { p: [0, 1.62, -0.7], c: OCHRE }),
    part(box(4.1, 0.5, 1.2), { p: [0, 1.15, 4.1], c: OCHRE }),
    // side panels and pipes
    part(box(0.1, 1.3, 3.6), { p: [2.02, -0.5, 0.5], c: [0.15, 0.16, 0.14] }),
    part(box(0.1, 1.3, 3.6), { p: [-2.02, -0.5, 0.5], c: [0.15, 0.16, 0.14] }),
    ...[-1, 1].flatMap(s => [0.42, 0.68].map(y => part(cyl(0.09, 0.09, 4.2, 8), { p: [s * 2.07, y, 0.6], r: [X, 0, 0], c: COPPER }))),
    part(cyl(0.45, 0.45, 0.22, 16), { p: [0, 2.12, 1.2], c: HULL }),
    // the prow under the glass, and the dome itself
    part(new THREE.SphereGeometry(1.95, 24, 14), { p: [0, -0.25, -3.5], s: [1.03, 0.68, 1.25], c: HULL }),
    part(new THREE.SphereGeometry(1.8, 24, 14, 0, Math.PI * 2, 0, Math.PI * 0.62), { p: [0, 0.55, -3.3], s: [1.0, 0.86, 1.5], c: GLASS, e: AMBER.map(v => v * 0.5) }),
    part(new THREE.TorusGeometry(1.82, 0.08, 6, 24, Math.PI), { p: [0, 0.55, -3.3], r: [0, X, 0], s: [1.5, 0.87, 1.0], c: OCHRE }),
    part(new THREE.TorusGeometry(1.82, 0.08, 6, 24, Math.PI), { p: [0, 0.55, -3.4], s: [1.0, 0.87, 1.0], c: OCHRE }),
    // engines: a flared nozzle, the light inside it, and the two small pods
    ...[-1, 1].flatMap(s => [
      part(cyl(0.98, 1.2, 2.2, 22, true), { p: [s * 1.05, -0.1, 5.5], r: [X, 0, 0], c: NOZZLE }),
      part(cyl(1.22, 1.22, 0.35, 22), { p: [s * 1.05, -0.1, 4.55], r: [X, 0, 0], c: OCHRE }),
      part(new THREE.CircleGeometry(0.92, 22), { p: [s * 1.05, -0.1, 6.2], c: [0, 0, 0], e: CYAN.map(v => v * 7), k: 1 }),
      part(box(0.7, 0.6, 1.5), { p: [s * 2.2, -1.05, 4.3], c: OCHRE }),
      part(new THREE.CircleGeometry(0.17, 12), { p: [s * 2.2, -1.05, 5.06], c: [0, 0, 0], e: CYAN.map(v => v * 5), k: 1 }),
    ]),
  ]
  // merge by hand: every part is non-indexed with the same attributes
  const total = parts.reduce((a, g) => a + g.attributes.position.count, 0)
  const out = new THREE.BufferGeometry()
  for (const [name, size] of [['position', 3], ['normal', 3], ['aCol', 3], ['aEmi', 4]]) {
    const arr = new Float32Array(total * size)
    let o = 0
    for (const g of parts) { arr.set(g.attributes[name].array, o); o += g.attributes[name].array.length }
    out.setAttribute(name, new THREE.BufferAttribute(arr, size))
  }
  return out
}

// One material for the whole fleet. aGhost runs 0 → 1 as a settler is made: it
// starts as cyan scanlines and fills in until it is as solid as the original.
export function shipMaterial() {
  return new THREE.ShaderMaterial({
    uniforms: U,
    vertexShader: /* glsl */ `
      attribute vec3 aCol; attribute vec4 aEmi; attribute float aGhost; attribute float aPower;
      varying vec3 vW; varying vec3 vN; varying vec3 vCol; varying vec4 vEmi; varying float vGhost; varying float vPower; varying float vY;
      void main() {
        vec4 w = modelMatrix * instanceMatrix * vec4(position, 1.0);
        vW = w.xyz; vY = position.y;
        vN = normalize(mat3(modelMatrix * instanceMatrix) * normal);
        vCol = aCol; vEmi = aEmi; vGhost = aGhost; vPower = aPower;
        gl_Position = projectionMatrix * viewMatrix * w;
      }`,
    fragmentShader: ATMOS + /* glsl */ `
      varying vec3 vW; varying vec3 vN; varying vec3 vCol; varying vec4 vEmi; varying float vGhost; varying float vPower; varying float vY;
      void main() {
        vec3 n = normalize(vN);
        vec3 v = normalize(cameraPosition - vW);
        if (vGhost < 0.999 && fract(vY * 2.2 - uTime * 1.6) > 0.3 + 0.7 * vGhost) discard;
        float sunT = exp(-opticalDepth(vW, uSunDir, 60000.0).x);
        float ndl = max(dot(n, uSunDir), 0.0);
        float rim = pow(1.0 - max(dot(n, v), 0.0), 3.0);
        vec3 col = vCol * (uSunCol * ndl * sunT + fogColor(n, vW) * 0.5 + skyBase(n) * 0.35 * sunT);
        col += uSunCol * rim * 0.03 * sunT * max(dot(-v, uSunDir), 0.0);
        col += vEmi.rgb * mix(1.0, vPower, vEmi.a);
        vec3 holo = vec3(0.1, 0.9, 1.0) * (0.5 + 2.2 * rim);
        col = mix(holo, col, smoothstep(0.35, 1.0, vGhost));
        gl_FragColor = vec4(applyFog(col, cameraPosition, vW), 1.0);
      }`,
  })
}

// The cockpit is its own small scene, drawn over the world with its own camera,
// so it can sit centimetres from the eye while the city sits kilometres away.
// It is deliberately little: a dashboard along the bottom of the view and two
// slim pillars at its edges. The glass is the point.
export function createCockpit() {
  const scene = new THREE.Scene()
  const root = new THREE.Group()
  scene.add(root)
  const dark = new THREE.MeshStandardMaterial({ color: 0x15110d, roughness: 0.8, metalness: 0.3 })
  const frame = new THREE.MeshStandardMaterial({ color: 0x241808, roughness: 0.5, metalness: 0.65 })
  const add = (geo, mat, p, r = [0, 0, 0]) => { const m = new THREE.Mesh(geo, mat); m.position.set(...p); m.rotation.set(...r); root.add(m); return m }

  // dashboard: a long hooded console, its top edge about a fifth of the way up the view
  add(new THREE.BoxGeometry(4.6, 0.6, 0.86), dark, [0, -0.86, -0.99], [0.148, 0, 0])
  add(new THREE.BoxGeometry(4.6, 0.035, 0.05), frame, [0, -0.49, -1.38])
  add(new THREE.BoxGeometry(0.7, 0.5, 1.6), dark, [-1.7, -1.0, -0.2], [0, 0.1, 0])
  add(new THREE.BoxGeometry(0.7, 0.5, 1.6), dark, [1.7, -1.0, -0.2], [0, -0.1, 0])
  // pillars: from the corners of the dashboard up and slightly inward, out of the top of the view
  for (const s of [-1, 1]) {
    const a = new THREE.Vector3(s * 1.3, -0.5, -1.36), b = new THREE.Vector3(s * 0.8, 1.2, -0.7)
    const m = add(new THREE.CylinderGeometry(0.028, 0.036, a.distanceTo(b), 8), frame, [0, 0, 0])
    m.position.copy(a).lerp(b, 0.5)
    m.quaternion.setFromUnitVectors(new THREE.Vector3(0, 1, 0), b.clone().sub(a).normalize())
  }

  // two small screens either side of where the command line sits
  const screens = [-1, 1].map(s => {
    const canvas = document.createElement('canvas')
    canvas.width = 384; canvas.height = 160
    const tex = new THREE.CanvasTexture(canvas)
    tex.colorSpace = THREE.SRGBColorSpace
    const mat = new THREE.MeshBasicMaterial({ map: tex })
    add(new THREE.PlaneGeometry(0.44, 0.183), mat, [s * 0.8, -0.44, -1.1], [-0.3, s * -0.3, 0])
    add(new THREE.BoxGeometry(0.5, 0.24, 0.06), dark, [s * 0.8 + s * 0.012, -0.445, -1.14], [-0.3, s * -0.3, 0])
    return { ctx: canvas.getContext('2d'), tex, mat }
  })
  const dots = []
  for (let i = 0; i < 10; i++) {
    const m = new THREE.MeshBasicMaterial({ color: i % 4 === 0 ? 0x2bd9a0 : 0xd98420 })
    dots.push(add(new THREE.PlaneGeometry(0.022, 0.012), m, [(i < 5 ? -1 : 1) * (0.2 + (i % 5) * 0.07), -0.535, -1.12], [-1.2, 0, 0]))
  }

  const sun = new THREE.DirectionalLight(0xffb060, 2.2)
  const fill = new THREE.AmbientLight(0x6a4a2a, 0.5)
  const glow = new THREE.PointLight(0xffa040, 1.0, 3, 1.8)
  glow.position.set(0, -0.3, -0.75)
  scene.add(sun, sun.target, fill, glow)

  const camera = new THREE.PerspectiveCamera(60, 1, 0.05, 30)

  const panel = (sc, rows, bar, hot) => {
    const { ctx, tex } = sc
    ctx.fillStyle = '#090503'; ctx.fillRect(0, 0, 384, 160)
    ctx.font = '600 25px ui-monospace, Menlo, Consolas, monospace'
    ctx.textBaseline = 'top'
    rows.forEach(([label, value, col], i) => {
      ctx.textAlign = 'left'; ctx.fillStyle = '#8a5a26'; ctx.fillText(label, 18, 16 + i * 44)
      ctx.textAlign = 'right'; ctx.fillStyle = col; ctx.fillText(value, 366, 16 + i * 44)
    })
    if (bar !== undefined) {
      ctx.fillStyle = '#3a2410'; ctx.fillRect(18, 118, 348, 16)
      ctx.fillStyle = hot ? '#ff5a3a' : '#5ff3ff'; ctx.fillRect(18, 118, 348 * Math.min(1, bar), 16)
    }
    tex.needsUpdate = true
  }

  return {
    scene, camera, root,
    draw(s) {
      panel(screens[0], [['REACTOR', s.reactor, s.hot ? '#ff5a3a' : '#ffb347'], ['BACKLOG', s.backlog, '#ffb347']], s.bar, s.hot)
      panel(screens[1], [['SESSIONS', '', '#ffb347'], [s.sessions, '', '#5ff3ff']].map(r => [r[0], r[1], r[2]]), undefined, false)
    },
    // 0: dead, 1: lit. The world's sun comes in as a direction in the ship's own frame.
    light(power, sunLocal, sunStrength) {
      for (const sc of screens) sc.mat.color.setScalar(power)
      glow.intensity = 1.0 * power
      fill.intensity = 0.12 + 0.3 * power
      dots.forEach((d, i) => { d.visible = power > 0.5 || (power > 0.05 && i % 4 === 0) })
      sun.position.copy(sunLocal).multiplyScalar(10)
      sun.intensity = sunStrength
    },
  }
}
