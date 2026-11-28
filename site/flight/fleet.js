// The fleet: the Far Star and every settler, as instances of one ship. Settlers
// live in the Far Star's own frame (they hold formation on it), so the rig can
// climb, bank and accelerate and they simply come along.

import * as THREE from './vendor/three.js'
import { shipGeometry, shipMaterial, ENGINES } from './ship.js'

const GOLDEN = 2.39996

// where settler k flies: the first on the wing, the rest in a wide flattened
// spiral ahead, which leaves the middle of the view clear for the reticle
export function slot(k, out = new THREE.Vector3()) {
  if (k === 1) return out.set(24, -3, -34)
  const a = k * GOLDEN, r = 36 + 11.5 * Math.sqrt(k)
  return out.set(Math.cos(a) * r * 1.9, Math.sin(a) * r * 0.6 + 5, -(48 + k * 5.5))
}

export function createFleet(max, glows, beams, sparks) {
  const geo = shipGeometry()
  const ghost = new THREE.InstancedBufferAttribute(new Float32Array(max).fill(1), 1)
  const power = new THREE.InstancedBufferAttribute(new Float32Array(max).fill(1), 1)
  ghost.setUsage(THREE.DynamicDrawUsage); power.setUsage(THREE.DynamicDrawUsage)
  geo.setAttribute('aGhost', ghost)
  geo.setAttribute('aPower', power)
  const mesh = new THREE.InstancedMesh(geo, shipMaterial(), max)
  mesh.frustumCulled = false
  mesh.count = 1

  // ships[0] is the Far Star itself
  const ships = [{ local: new THREE.Vector3(), slot: new THREE.Vector3(), pos: new THREE.Vector3(), ghost: 1, phase: 0, fireAt: 0 }]
  const m = new THREE.Matrix4(), q = new THREE.Quaternion(), roll = new THREE.Quaternion()
  const one = new THREE.Vector3(1, 1, 1), zero = new THREE.Vector3(0, 0, 0)
  const v = new THREE.Vector3(), back = new THREE.Vector3(), fwd = new THREE.Vector3(0, 0, -1)

  return {
    mesh, ships,
    get count() { return ships.length - 1 },
    add() {
      if (ships.length >= max) return null
      const k = ships.length
      const s = { local: new THREE.Vector3(k % 2 ? 3 : -3, 0, 2), slot: slot(k), pos: new THREE.Vector3(), ghost: 0, phase: Math.random() * 6.28, fireAt: 0 }
      ships.push(s)
      return s
    },
    reset() { ships.length = 1 },
    // rig: { pos, quat, speed }, power: engine light 0..1, hideSelf: true in the cockpit
    update(dt, t, rig, enginePower, hideSelf, trail) {
      back.set(0, 0, 1).applyQuaternion(rig.quat)
      mesh.count = ships.length
      for (let i = 0; i < ships.length; i++) {
        const s = ships[i]
        if (i > 0) {
          const wasGhost = s.ghost < 1
          s.ghost = Math.min(1, s.ghost + dt / 0.9)
          s.local.lerp(s.slot, 1 - Math.exp(-dt * 1.7))
          v.copy(s.local)
          v.y += Math.sin(t * 0.7 + s.phase) * 1.2
          v.x += Math.cos(t * 0.5 + s.phase * 1.7) * 1.0
          s.pos.copy(v).applyQuaternion(rig.quat).add(rig.pos)
          // dust of light while it is being made
          if (wasGhost && Math.random() < 0.6) sparks.burst(s.pos.x, s.pos.y, s.pos.z, rig.vel.x, rig.vel.y, rig.vel.z, 1, 14, 0.7, 1, 0.5)
          roll.setFromAxisAngle(fwd, Math.sin(t * 0.6 + s.phase) * 0.06 + (s.slot.x - s.local.x) * 0.004)
          q.copy(rig.quat).multiply(roll)
        } else {
          s.pos.copy(rig.pos)
          q.copy(rig.quat)
        }
        m.compose(s.pos, q, i === 0 && hideSelf ? zero : one)
        mesh.setMatrixAt(i, m)
        ghost.array[i] = s.ghost
        const p = (i === 0 ? enginePower : Math.max(0.15, s.ghost)) * (0.9 + 0.1 * Math.sin(t * 31 + i))
        power.array[i] = p
        if (i === 0 && hideSelf) continue
        for (const e of ENGINES) {
          v.copy(e).applyQuaternion(q).add(s.pos)
          glows.add(v.x, v.y, v.z, 0.1 * p, 1.4 * p, 1.8 * p, 3.6)
          const len = trail * p
          if (len > 1) beams.add(v.x + back.x * len, v.y + back.y * len, v.z + back.z * len, v.x, v.y, v.z, 0.12 * p, 0.9 * p, 1.1 * p, 1.1)
        }
      }
      mesh.instanceMatrix.needsUpdate = true
      ghost.needsUpdate = power.needsUpdate = true
    },
  }
}
