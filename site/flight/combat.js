// The Backlog, and the guns pointed at it. Bugs hold station in front of the Far
// Star (in its frame, like the settlers), so the fight stays in view while the
// whole formation flies. Every tracer is a real shot at a real target: it lands,
// the bug loses a point, and at zero it bursts.

import * as THREE from './vendor/three.js'
import { U, ATMOS } from './atmos.js'
import { MUZZLE } from './ship.js'

const MAX_BUGS = 720
const MAX_TRACERS = 1400
const AIM_COS = Math.cos(2.4 * Math.PI / 180)       // what the reticle itself can hit
const SWEEP_COS = Math.cos(8 * Math.PI / 180)       // what the settlers pick from around it

function bugGeometry() {
  const parts = []
  const put = (geo, p, r, s, eye = 0) => {
    geo = geo.index ? geo.toNonIndexed() : geo
    geo.applyMatrix4(new THREE.Matrix4().compose(new THREE.Vector3(...p), new THREE.Quaternion().setFromEuler(new THREE.Euler(...r)), new THREE.Vector3(...s)))
    geo.computeVertexNormals()
    geo.setAttribute('aEye', new THREE.BufferAttribute(new Float32Array(geo.attributes.position.count).fill(eye), 1))
    geo.deleteAttribute('uv')
    parts.push(geo)
  }
  put(new THREE.OctahedronGeometry(1, 1), [0, 0, 0.6], [0, 0, 0], [1.7, 1.0, 3.1])           // abdomen
  put(new THREE.OctahedronGeometry(1, 0), [0, 0.1, -2.6], [0, 0, 0], [1.0, 0.75, 1.3])       // head
  put(new THREE.OctahedronGeometry(1, 0), [0, 0.2, -3.5], [0, 0, 0], [0.34, 0.26, 0.3], 1)   // the one red eye
  for (const s of [-1, 1]) {
    for (let i = 0; i < 3; i++) {
      const z = -1.2 + i * 1.5
      put(new THREE.BoxGeometry(0.22, 0.22, 3.4), [s * 2.2, 0.5, z], [0, s * (1.15 + i * 0.12), s * -0.5], [1, 1, 1])
      put(new THREE.BoxGeometry(0.16, 0.16, 3.2), [s * 3.9, -0.7, z + (i - 1) * 0.6], [0, s * 1.3, s * 0.9], [1, 1, 1])
    }
    put(new THREE.BoxGeometry(0.2, 0.2, 1.8), [s * 0.55, -0.1, -4.1], [0, s * -0.35, 0], [1, 1, 1])  // mandibles
  }
  const total = parts.reduce((a, g) => a + g.attributes.position.count, 0)
  const out = new THREE.BufferGeometry()
  for (const [name, size] of [['position', 3], ['normal', 3], ['aEye', 1]]) {
    const arr = new Float32Array(total * size)
    let o = 0
    for (const g of parts) { arr.set(g.attributes[name].array, o); o += g.attributes[name].array.length }
    out.setAttribute(name, new THREE.BufferAttribute(arr, size))
  }
  return out
}

export function createCombat(glows, beams, sparks, audio) {
  const geo = bugGeometry()
  const hit = new THREE.InstancedBufferAttribute(new Float32Array(MAX_BUGS), 1)
  hit.setUsage(THREE.DynamicDrawUsage)
  geo.setAttribute('aHit', hit)
  const mesh = new THREE.InstancedMesh(geo, new THREE.ShaderMaterial({
    uniforms: U,
    vertexShader: /* glsl */ `
      attribute float aEye; attribute float aHit;
      varying vec3 vW; varying vec3 vN; varying float vEye; varying float vHit;
      void main() {
        vec4 w = modelMatrix * instanceMatrix * vec4(position, 1.0);
        vW = w.xyz; vEye = aEye; vHit = aHit;
        vN = normalize(mat3(modelMatrix * instanceMatrix) * normal);
        gl_Position = projectionMatrix * viewMatrix * w;
      }`,
    fragmentShader: ATMOS + /* glsl */ `
      varying vec3 vW; varying vec3 vN; varying float vEye; varying float vHit;
      void main() {
        vec3 n = normalize(vN);
        vec3 v = normalize(cameraPosition - vW);
        float sunT = exp(-opticalDepth(vW, uSunDir, 60000.0).x);
        float rim = pow(1.0 - max(dot(n, v), 0.0), 4.0);
        // black, with a hard glint where the sun grazes the shell
        vec3 col = vec3(0.012) * (uSunCol * max(dot(n, uSunDir), 0.0) * sunT + skyBase(n) * 0.6);
        col += uSunCol * rim * 0.035 * sunT;
        col += vec3(6.0, 0.25, 0.1) * vEye;
        col += vec3(5.0, 3.0, 1.5) * vHit;
        gl_FragColor = vec4(applyFog(col, cameraPosition, vW), 1.0);
      }`,
  }), MAX_BUGS)
  mesh.frustumCulled = false
  mesh.count = 0

  const bugs = []
  for (let i = 0; i < MAX_BUGS; i++) bugs.push({ alive: false, hp: 0, local: new THREE.Vector3(), anchor: new THREE.Vector3(), pos: new THREE.Vector3(), phase: 0, scale: 1, flash: 0, rate: 1 })
  let living = 0

  const tracers = []
  for (let i = 0; i < MAX_TRACERS; i++) tracers.push({ on: false, x: 0, y: 0, z: 0, tx: 0, ty: 0, tz: 0, bug: -1, t: 0, dur: 0, kind: 0 })
  let tHead = 0

  const m = new THREE.Matrix4(), q = new THREE.Quaternion(), face = new THREE.Quaternion().setFromAxisAngle(new THREE.Vector3(0, 1, 0), Math.PI)
  const wob = new THREE.Quaternion(), e = new THREE.Euler(), sc = new THREE.Vector3(), v = new THREE.Vector3(), w = new THREE.Vector3()
  const sweep = []            // indices of bugs near the aim, refreshed every frame
  const state = { aimed: -1, kills: 0, onKill: null }

  function spawn(count, { hp = 1, wide = 520, tall = 210, near = 260, far = 950, scale = 1 } = {}) {
    let made = 0
    for (let i = 0; i < MAX_BUGS && made < count; i++) {
      const b = bugs[i]
      if (b.alive) continue
      b.alive = true; b.hp = hp; b.flash = 0
      b.phase = Math.random() * 6.28
      b.rate = 0.55 + Math.random() * 0.6
      b.scale = scale * (0.8 + Math.random() * 0.7)
      const depth = near + Math.random() * (far - near)
      const spread = depth / far
      b.anchor.set((Math.random() * 2 - 1) * wide * (0.35 + 0.65 * spread), (Math.random() * 2 - 1) * tall * (0.4 + 0.6 * spread) + 30, -depth)
      // they arrive from far ahead and above, out of the dark world's sky
      b.local.set(b.anchor.x * 2.5 + (Math.random() - 0.5) * 900, b.anchor.y + 500 + Math.random() * 900, -3200 - Math.random() * 2600)
      made++; living++
    }
    return made
  }

  function kill(i, rig) {
    const b = bugs[i]
    if (!b.alive) return
    b.alive = false; living--
    state.kills++
    const n = living > 150 ? 7 : 14
    sparks.burst(b.pos.x, b.pos.y, b.pos.z, rig.vel.x, rig.vel.y, rig.vel.z, n, 85 * b.scale, 5.5 * b.scale, 0, 0.75)
    sparks.emit(b.pos.x, b.pos.y, b.pos.z, rig.vel.x, rig.vel.y, rig.vel.z, 0.16, 46 * b.scale, 0)      // the flash
    audio.boom(b.scale, b.pos, rig)
    if (state.onKill) state.onKill(b)
  }

  // kind 0: the Far Star's own gun (amber), 1: a settler's (cyan)
  function fire(from, bugIndex, point, kind) {
    const tr = tracers[tHead]
    tHead = (tHead + 1) % MAX_TRACERS
    tr.on = true; tr.kind = kind; tr.bug = bugIndex; tr.t = 0
    tr.x = from.x; tr.y = from.y; tr.z = from.z
    const target = bugIndex >= 0 ? bugs[bugIndex].pos : point
    tr.tx = target.x; tr.ty = target.y; tr.tz = target.z
    tr.dur = Math.max(0.07, from.distanceTo(target) / 2600)
  }

  return {
    mesh, bugs, state, spawn, fire,
    get living() { return living },
    clear() { for (const b of bugs) b.alive = false; living = 0; for (const t of tracers) t.on = false; mesh.count = 0 },

    // find what the reticle is on, and what is near it for the settlers to share out
    pick(origin, dir) {
      let best = -1, bestCos = AIM_COS
      sweep.length = 0
      for (let i = 0; i < MAX_BUGS; i++) {
        const b = bugs[i]
        if (!b.alive) continue
        v.subVectors(b.pos, origin)
        const d = v.length()
        if (d > 2600) continue
        const c = v.dot(dir) / d
        if (c > bestCos) { bestCos = c; best = i }
        if (c > SWEEP_COS && sweep.length < 160) sweep.push(i)
      }
      state.aimed = best
      return best
    },
    // a target for a settler: something near where the pilot is looking
    share() { return sweep.length ? sweep[(Math.random() * sweep.length) | 0] : -1 },

    update(dt, t, rig) {
      // bugs
      let n = 0
      for (let i = 0; i < MAX_BUGS; i++) {
        const b = bugs[i]
        if (!b.alive) continue
        v.copy(b.anchor)
        v.x += Math.sin(t * b.rate + b.phase) * 34
        v.y += Math.cos(t * b.rate * 1.3 + b.phase * 2.0) * 22
        v.z += Math.sin(t * b.rate * 0.7 + b.phase * 3.0) * 40
        b.local.lerp(v, 1 - Math.exp(-dt * 0.9))
        b.pos.copy(b.local).applyQuaternion(rig.quat).add(rig.pos)
        b.flash = Math.max(0, b.flash - dt * 7)
        wob.setFromEuler(e.set(Math.sin(t * 2 * b.rate + b.phase) * 0.25, Math.sin(t * b.rate + b.phase) * 0.3, Math.cos(t * 1.7 * b.rate + b.phase) * 0.35))
        q.copy(rig.quat).multiply(face).multiply(wob)
        m.compose(b.pos, q, sc.setScalar(b.scale * 1.9))
        mesh.setMatrixAt(n, m)
        hit.array[n] = b.flash
        glows.add(b.pos.x, b.pos.y, b.pos.z, 3.0, 0.14, 0.06, 2.4 * b.scale)
        n++
      }
      mesh.count = n
      mesh.instanceMatrix.needsUpdate = true
      hit.needsUpdate = true

      // tracers: each is a short streak running from where it was fired to where its target is now
      for (const tr of tracers) {
        if (!tr.on) continue
        tr.t += dt
        tr.x += rig.vel.x * dt; tr.y += rig.vel.y * dt; tr.z += rig.vel.z * dt
        const alive = tr.bug >= 0 && bugs[tr.bug].alive
        if (alive) { const p = bugs[tr.bug].pos; tr.tx = p.x; tr.ty = p.y; tr.tz = p.z }
        else { tr.tx += rig.vel.x * dt; tr.ty += rig.vel.y * dt; tr.tz += rig.vel.z * dt }
        const u = tr.t / tr.dur
        if (u >= 1) {
          tr.on = false
          if (alive) {
            const b = bugs[tr.bug]
            b.hp--; b.flash = 1
            if (b.hp <= 0) kill(tr.bug, rig)
            else sparks.burst(b.pos.x, b.pos.y, b.pos.z, rig.vel.x, rig.vel.y, rig.vel.z, 3, 40, 2.2, 0, 0.3)
          }
          continue
        }
        const dx = tr.tx - tr.x, dy = tr.ty - tr.y, dz = tr.tz - tr.z
        const len = Math.hypot(dx, dy, dz)
        const u0 = Math.max(0, u - 95 / len)
        const c = tr.kind ? [0.35, 2.6, 3.2] : [3.4, 1.7, 0.45]
        beams.add(tr.x + dx * u0, tr.y + dy * u0, tr.z + dz * u0, tr.x + dx * u, tr.y + dy * u, tr.z + dz * u, c[0], c[1], c[2], tr.kind ? 0.55 : 0.75)
      }
    },
    muzzle(ship, rig, out) { return out.copy(MUZZLE).applyQuaternion(rig.quat).add(ship.pos) },
  }
}
