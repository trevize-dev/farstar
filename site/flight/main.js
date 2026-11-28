// The flight, acts 0 to 2. This file owns the renderer, the Far Star's motion,
// the cameras and the guns; story.js decides what happens when.
//
//   atmos.js   sky, smog and the fog every material shares
//   city.js    the towers, beacons and the sign
//   ship.js    the Far Star's geometry, material and cockpit
//   fleet.js   the Far Star and its settlers as one instanced mesh
//   combat.js  the bugs and the tracers
//   fx.js      beams, glows and sparks
//   post.js    light shafts, bloom and the grade
//   ui.js      captions, command line, counters (DOM)
//   audio.js   synthesised sound
//   story.js   the script

import * as THREE from './vendor/three.js'
import { U, createSky, createSmogTop, ATMOS } from './atmos.js'
import { createCity } from './city.js'
import { createCockpit } from './ship.js'
import { createFleet } from './fleet.js'
import { createCombat } from './combat.js'
import { Beams, Glows, Sparks } from './fx.js'
import { createPost } from './post.js'
import { createUI } from './ui.js'
import { createAudio } from './audio.js'
import { prepare, runStory } from './story.js'

const params = new URLSearchParams(location.search)
const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches
const canvas = document.getElementById('stage')

let renderer
try {
  renderer = new THREE.WebGLRenderer({ canvas, antialias: false, powerPreference: 'high-performance' })
  if (!renderer.capabilities.isWebGL2) throw new Error('WebGL 2 required')
} catch (err) {
  document.getElementById('start').hidden = true
  document.getElementById('fallback').hidden = false
  throw err
}
renderer.toneMapping = THREE.NoToneMapping
renderer.autoClear = true

const audio = createAudio()
const ui = createUI(audio)

// ── the world ────────────────────────────────────────────────────────────────
const scene = new THREE.Scene()
const camera = new THREE.PerspectiveCamera(60, 1, 2, 120000)
scene.add(createSky(), createSmogTop())
const city = createCity()
scene.add(city.group)

// the dark world the first settlers are sent to, and the relay ring: both far
// enough away to be part of the sky, so they ride along with the camera
const far = new THREE.Group()
scene.add(far)
const worldU = { ...U, uLit: { value: 0 }, uReveal: { value: 0 } }
const darkWorld = new THREE.Mesh(new THREE.SphereGeometry(7200, 48, 32), new THREE.ShaderMaterial({
  uniforms: worldU, transparent: true, depthWrite: false,
  vertexShader: /* glsl */ `varying vec3 vN; varying vec3 vW; void main() { vN = normalize(mat3(modelMatrix) * normal); vec4 w = modelMatrix * vec4(position, 1.0); vW = w.xyz; gl_Position = projectionMatrix * viewMatrix * w; }`,
  fragmentShader: ATMOS + /* glsl */ `
    uniform float uLit; uniform float uReveal; varying vec3 vN; varying vec3 vW;
    void main() {
      vec3 n = normalize(vN);
      vec3 v = normalize(cameraPosition - vW);
      float day = smoothstep(-0.05, 0.35, dot(n, uSunDir));
      float seams = fbm(n.xy * 6.0 + n.z * 3.0);
      vec3 col = vec3(0.012, 0.012, 0.016) + vec3(0.5, 0.22, 0.07) * day * (0.4 + 0.6 * seams);
      // the infestation: dull red veins on the night side, until the world is lit
      float veins = smoothstep(0.62, 0.7, fbm(n.zy * 9.0 + 4.0)) * (1.0 - day);
      col += mix(vec3(0.5, 0.03, 0.01), vec3(1.6, 0.95, 0.4), uLit) * veins * (0.6 + uLit);
      // one foundation: a warm point of light facing home
      col += vec3(9.0, 5.0, 1.8) * uLit * smoothstep(0.985, 0.999, dot(n, normalize(vec3(0.25, -0.2, 1.0))));
      col += vec3(0.2, 0.35, 0.6) * pow(1.0 - max(dot(n, v), 0.0), 5.0) * 0.4;
      gl_FragColor = vec4(applyFog(col, cameraPosition, vW), uReveal);
    }`,
}))
darkWorld.position.set(-9000, 30000, -62000)
const ring = new THREE.Mesh(new THREE.TorusGeometry(26000, 170, 6, 180), new THREE.ShaderMaterial({
  uniforms: worldU, transparent: true, depthWrite: false,
  vertexShader: /* glsl */ `varying vec3 vN; varying vec3 vW; void main() { vN = normalize(mat3(modelMatrix) * normal); vec4 w = modelMatrix * vec4(position, 1.0); vW = w.xyz; gl_Position = projectionMatrix * viewMatrix * w; }`,
  fragmentShader: ATMOS + /* glsl */ `
    uniform float uReveal; varying vec3 vN; varying vec3 vW;
    void main() {
      float ndl = max(dot(normalize(vN), uSunDir), 0.0);
      vec3 col = vec3(0.16, 0.15, 0.14) * (uSunCol * ndl * 0.5 + 0.15);
      gl_FragColor = vec4(applyFog(col, cameraPosition, vW), uReveal);
    }`,
}))
ring.position.set(16000, 34000, -70000)
ring.rotation.set(1.25, 0.35, 0.1)
far.add(darkWorld, ring)
darkWorld.renderOrder = ring.renderOrder = -5

const glows = new Glows(9000)
const beams = new Beams(2000)
const sparks = new Sparks(5200, glows)
scene.add(beams.mesh, glows.points)
const fleet = createFleet(80, glows, beams, sparks)
scene.add(fleet.mesh)
const combat = createCombat(glows, beams, sparks, audio)
scene.add(combat.mesh)
const cockpit = createCockpit()
const post = createPost(renderer, scene, camera, cockpit)

// ── state ────────────────────────────────────────────────────────────────────
const G = {
  t: 0, dt: 0,
  auto: params.has('auto'),
  rig: {
    pos: new THREE.Vector3(0, 950, 300), quat: new THREE.Quaternion(), vel: new THREE.Vector3(),
    speed: 30, speedTarget: 30, pitch: 0, pitchTarget: 0, alt: 950, roll: 0, lane: 0,
  },
  view: 'ext', shot: null, shotT: 0,
  fov: 60, fovTarget: 60,
  aim: new THREE.Vector2(0, 0.05), mouse: { x: innerWidth / 2, y: innerHeight / 2 },
  aimDir: new THREE.Vector3(0, 0, -1),
  firing: false, canFire: false, autoFire: false, useHeat: false, heat: 0, lockedUntil: 0, overheats: 0, fireAt: 0,
  canLaunch: false, launching: false, launchAt: 0,
  enginePower: 1, cockpitPower: 1, trail: 0.09,
  shake: 0, kick: 0, dim: 0, flash: 0, exposure: 1, rays: 0.9, bloom: 0.5,
  intensity: 0,
  waiters: [],
}
// story time: these resolve from the frame loop, so a hidden tab pauses the script too
G.wait = secs => new Promise(resolve => G.waiters.push({ at: G.t + secs, resolve }))
G.until = (test, timeout = 1e9) => new Promise(resolve => G.waiters.push({ at: G.t + timeout, test, resolve }))

const S = { G, THREE, U, ui, audio, city, fleet, combat, cockpit, sparks, post, camera, worldU }
if (params.has('debug')) window.__flight = S

// ── input ────────────────────────────────────────────────────────────────────
function pointer(x, y) {
  G.mouse.x = x; G.mouse.y = y
  G.aim.set((x / innerWidth) * 2 - 1, -((y / innerHeight) * 2 - 1))
}
addEventListener('pointermove', e => pointer(e.clientX, e.clientY))
canvas.addEventListener('pointerdown', e => { pointer(e.clientX, e.clientY); G.firing = true })
addEventListener('pointerup', () => { G.firing = false; G.launching = false })
addEventListener('blur', () => { G.firing = false; G.launching = false })
addEventListener('keydown', e => {
  if (ui.typing) return
  if (e.code === 'Space') { G.launching = true; e.preventDefault() }
})
addEventListener('keyup', e => { if (e.code === 'Space') G.launching = false })
ui.el.launch.addEventListener('pointerdown', e => { G.launching = true; e.preventDefault() })
document.getElementById('t-sound').addEventListener('click', e => e.currentTarget.setAttribute('aria-pressed', audio.toggle()))
document.getElementById('again').addEventListener('click', () => location.reload())

// ── size and resolution ──────────────────────────────────────────────────────
let ratio = Math.min(devicePixelRatio || 1, params.has('lo') ? 1 : 1.5)
const ratioMax = Math.min(devicePixelRatio || 1, 2)
function resize() {
  const w = innerWidth, h = innerHeight
  renderer.setPixelRatio(ratio)
  renderer.setSize(w, h, false)
  camera.aspect = cockpit.camera.aspect = w / h
  post.resize(w, h, ratio)
  city.setPixelRatio(ratio)
  glows.uniforms.uPx.value = ratio
}
addEventListener('resize', resize)
resize()
// hold the frame rate by trading resolution: checked once a second
let frames = 0, acc = 0
function adapt(dt) {
  frames++; acc += dt
  if (acc < 1) return
  const fps = frames / acc
  frames = 0; acc = 0
  const next = fps < 48 ? Math.max(0.6, ratio - 0.15) : (fps > 58 && ratio < ratioMax ? Math.min(ratioMax, ratio + 0.1) : ratio)
  if (Math.abs(next - ratio) > 0.01 && !params.has('fixed')) { ratio = next; resize() }
}

// ── the frame ────────────────────────────────────────────────────────────────
const e = new THREE.Euler(), look = new THREE.Quaternion(), lookSm = new THREE.Vector2(), v = new THREE.Vector3(), w = new THREE.Vector3()
const fwd = new THREE.Vector3(), sunLocal = new THREE.Vector3(), inv = new THREE.Quaternion(), headLocal = new THREE.Vector3(0, 0.95, -2.7)
const ease = (rate, dt) => 1 - Math.exp(-rate * dt)

function updateRig(dt) {
  const r = G.rig
  r.speed += (r.speedTarget - r.speed) * ease(0.7, dt)
  if (r.alt !== null) r.pitchTarget = THREE.MathUtils.clamp((r.alt - r.pos.y) * 0.0024, -0.3, 0.72)
  r.pitch += (r.pitchTarget - r.pitch) * ease(1.1, dt)
  // the stick: a little lateral drift and bank toward where the pilot is looking
  const wantX = G.view === 'cockpit' ? G.aim.x * r.lane : 0
  const dx = (wantX - r.pos.x) * ease(0.6, dt)
  r.roll += ((G.view === 'cockpit' ? -G.aim.x * 0.16 : 0) - r.roll) * ease(2, dt)
  r.quat.setFromEuler(e.set(r.pitch, 0, r.roll, 'YXZ'))
  fwd.set(0, Math.sin(r.pitch), -Math.cos(r.pitch))
  r.vel.copy(fwd).multiplyScalar(r.speed)
  r.vel.x += dx / Math.max(dt, 1e-4)
  r.pos.addScaledVector(r.vel, dt)
}

function updateCamera(dt) {
  G.fov += (G.fovTarget - G.fov) * ease(1.6, dt)
  const amp = reduced ? 0 : G.shake + G.kick
  G.kick *= Math.exp(-dt * 5)
  const sx = (Math.random() - 0.5) * amp, sy = (Math.random() - 0.5) * amp
  if (G.view === 'cockpit') {
    lookSm.x += (-G.aim.x * 0.2 - lookSm.x) * ease(5, dt)
    lookSm.y += (G.aim.y * 0.13 - lookSm.y) * ease(5, dt)
    look.setFromEuler(e.set(lookSm.y + sy * 0.012, lookSm.x + sx * 0.012, 0, 'YXZ'))
    camera.position.copy(headLocal).applyQuaternion(G.rig.quat).add(G.rig.pos)
    camera.quaternion.copy(G.rig.quat).multiply(look)
    camera.fov = G.fov
    // inside, the frame stays with the ship while the head turns and rattles
    cockpit.camera.quaternion.copy(look)
    cockpit.camera.position.set(sx * 0.006, sy * 0.006, 0)
    cockpit.camera.fov = G.fov
    cockpit.camera.updateProjectionMatrix()
  } else if (G.shot) {
    G.shotT += dt
    G.shot(camera, G, G.shotT)
    camera.rotateX(sy * 0.004); camera.rotateY(sx * 0.004)
  }
  camera.updateProjectionMatrix()
  camera.updateMatrixWorld()
  post.inside.enabled = G.view === 'cockpit'
  far.position.copy(camera.position)
  // the sky's furniture belongs to the air above: it fades in as the camera leaves the smog
  worldU.uReveal.value = THREE.MathUtils.smoothstep(camera.position.y, 2350, 2950)
  U.uWrap.value.x = camera.position.z
}

const muzzle = new THREE.Vector3(), point = new THREE.Vector3()
function updateGuns(dt) {
  // where the pilot is aiming, as a ray into the world
  if (G.autoFire) {
    // the wide shots fire on their own, into the thick of it
    G.aimDir.set(Math.sin(G.t * 0.9) * 0.12, 0.03 + Math.sin(G.t * 1.3) * 0.04, -1).normalize().applyQuaternion(G.rig.quat)
    v.copy(G.rig.pos)
  } else {
    G.aimDir.set(G.aim.x, G.aim.y, 0.5).unproject(camera).sub(camera.position).normalize()
    v.copy(camera.position)
  }
  const target = combat.pick(v, G.aimDir)
  const live = G.canFire && (G.firing || G.autoFire || G.auto)
  const locked = G.t < G.lockedUntil
  if (G.useHeat) G.heat = Math.max(0, G.heat - dt * (locked ? 0.7 : 0.3))
  else G.heat = 0
  if (!live) return

  // the Far Star's own gun
  if (!locked && G.t >= G.fireAt) {
    G.fireAt = G.t + 0.105
    combat.muzzle(fleet.ships[0], G.rig, muzzle)
    point.copy(v).addScaledVector(G.aimDir, 1500)
    combat.fire(muzzle, target, point, 0)
    audio.laser(true)
    G.kick = Math.max(G.kick, 0.25)
    if (G.useHeat) {
      G.heat += 0.062
      if (G.heat >= 1) { G.lockedUntil = G.t + 1.7; G.overheats++; G.kick = 1.2 }
    }
  }
  // every settler fires when the pilot fires
  for (let i = 1; i < fleet.ships.length; i++) {
    const s = fleet.ships[i]
    if (s.ghost < 1 || G.t < s.fireAt) continue
    s.fireAt = G.t + 0.2 + Math.random() * 0.12
    combat.muzzle(s, G.rig, muzzle)
    point.copy(s.pos).addScaledVector(G.aimDir, 1500)
    combat.fire(muzzle, combat.share(), point, 1)
    if (Math.random() < 0.3) audio.laser(false, Math.max(-1, Math.min(1, s.slot.x / 200)))
  }
}

function updateLaunch() {
  if (!G.canLaunch || !(G.launching || G.auto) || G.t < G.launchAt) return
  G.launchAt = G.t + 0.085
  if (fleet.add()) { audio.chime(fleet.count); G.kick = Math.max(G.kick, 0.2) }
}

let last = performance.now()
function frame(now) {
  requestAnimationFrame(frame)
  const dt = Math.min(0.05, (now - last) / 1000)
  last = now
  const live = G.running
  if (live) { G.t += dt; adapt(dt) }
  G.dt = dt
  U.uTime.value += dt

  // the script
  for (let i = G.waiters.length - 1; i >= 0; i--) {
    const wt = G.waiters[i]
    if (G.t >= wt.at || (wt.test && wt.test())) { G.waiters.splice(i, 1); wt.resolve() }
  }
  if (G.auto && ui.typing && !G.autoRun) { G.autoRun = setTimeout(() => { G.autoRun = 0; ui.runPrompt() }, 900) }

  // behind the title the ship holds still and the opening shot holds its first frame
  if (live) updateRig(dt)
  updateCamera(live ? dt : 0)

  glows.begin(); beams.begin()
  updateLaunch()
  fleet.update(dt, G.t, G.rig, G.enginePower, G.view === 'cockpit', G.rig.speed * G.trail)
  updateGuns(dt)
  combat.update(dt, G.t, G.rig)
  sparks.update(dt)
  glows.flush(); beams.flush()

  // lens
  const tan = Math.tan(camera.fov * Math.PI / 360)
  const hpx = innerHeight * ratio
  glows.uniforms.uScale.value = hpx / (2 * tan)
  beams.uniforms.uPix.value = (2 * tan) / hpx
  inv.copy(G.rig.quat).invert()
  cockpit.light(G.cockpitPower, sunLocal.copy(U.uSunDir.value).applyQuaternion(inv), 2.4 * Math.exp(-Math.max(0, 2700 - G.rig.pos.y) * 0.0012) + 0.25)
  post.aim(U.uSunDir.value, G.rays)
  post.bloom.strength = G.bloom
  post.grade.uTime.value = G.t
  post.grade.uExposure.value = G.exposure
  post.grade.uDim.value = G.dim
  post.grade.uFlash.value = G.flash
  G.flash *= Math.exp(-dt * 4)

  // the bits of the interface that follow the action
  const fighting = G.canFire && G.view === 'cockpit'
  ui.reticle(G.mouse.x, G.mouse.y, fighting, combat.state.aimed >= 0, fleet.count > 0)
  ui.heat(G.heat, G.t < G.lockedUntil, fighting && G.useHeat)
  ui.stats({ settlers: fleet.count, kills: combat.state.kills })
  ui.launchButton(G.canLaunch)
  G.intensity += ((fighting || G.autoFire ? Math.min(1, 0.45 + combat.living / 300) : (G.rig.pos.y > 2700 ? 0.25 : 0)) - G.intensity) * ease(1, dt)
  audio.update(Math.min(1, G.rig.speed / 330) * G.enginePower, G.intensity)

  post.render(dt)
}

// compile everything behind the title, then wait for the pilot
G.running = false
prepare(S)
renderer.compile(scene, camera)
requestAnimationFrame(frame)
ui.ready()
const begin = G.auto ? Promise.resolve() : ui.begin()
begin.then(() => {
  if (!G.auto) audio.start()
  ui.show()
  G.running = true
  runStory(S, Number(params.get('act') || 0))
})
