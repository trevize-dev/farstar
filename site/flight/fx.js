// Light that is not attached to a surface: beams (tracers and engine trails),
// glows (engine and eye points that stay visible however far away they are), and
// sparks (explosions, vapour, the dust of a settler being made). All additive, all
// dimmed by the same fog as the world.

import * as THREE from './vendor/three.js'
import { U, ATMOS } from './atmos.js'

// Camera-facing ribbons from a start point to an end point.
export class Beams {
  constructor(capacity) {
    this.cap = capacity
    this.n = 0
    const g = new THREE.InstancedBufferGeometry()
    g.setAttribute('position', new THREE.BufferAttribute(new Float32Array([0, -0.5, 0, 1, -0.5, 0, 1, 0.5, 0, 0, 0.5, 0]), 3))
    g.setIndex([0, 1, 2, 0, 2, 3])
    this.start = new THREE.InstancedBufferAttribute(new Float32Array(capacity * 3), 3)
    this.end = new THREE.InstancedBufferAttribute(new Float32Array(capacity * 3), 3)
    this.col = new THREE.InstancedBufferAttribute(new Float32Array(capacity * 4), 4)   // rgb, width
    for (const a of [this.start, this.end, this.col]) a.setUsage(THREE.DynamicDrawUsage)
    g.setAttribute('aStart', this.start)
    g.setAttribute('aEnd', this.end)
    g.setAttribute('aCol', this.col)
    this.uniforms = { ...U, uPix: { value: 0.001 } }
    this.mesh = new THREE.Mesh(g, new THREE.ShaderMaterial({
      uniforms: this.uniforms,
      transparent: true, depthWrite: false, blending: THREE.AdditiveBlending, side: THREE.DoubleSide,
      vertexShader: ATMOS + /* glsl */ `
        attribute vec3 aStart; attribute vec3 aEnd; attribute vec4 aCol;
        uniform float uPix;
        varying vec3 vCol; varying vec2 vQ;
        void main() {
          vec3 p = mix(aStart, aEnd, position.x);
          vec3 dir = normalize(aEnd - aStart + vec3(0.0, 1e-4, 0.0));
          vec3 toCam = cameraPosition - p;
          float dist = length(toCam);
          vec3 side = normalize(cross(dir, toCam / dist) + vec3(1e-5));
          // never thinner than about a pixel and a half, however far away
          float w = max(aCol.w, dist * uPix * 1.5);
          p += side * position.y * w;
          vQ = position.xy;
          vCol = aCol.rgb * min(1.0, aCol.w / w * 1.6) * transmit(cameraPosition, p);
          gl_Position = projectionMatrix * viewMatrix * vec4(p, 1.0);
        }`,
      fragmentShader: /* glsl */ `
        varying vec3 vCol; varying vec2 vQ;
        void main() {
          float across = 1.0 - abs(vQ.y) * 2.0;
          float along = smoothstep(0.0, 0.25, vQ.x);     // bright at the head, fading to the tail
          gl_FragColor = vec4(vCol * across * across * along, 1.0);
        }`,
    }))
    this.mesh.frustumCulled = false
    this.mesh.renderOrder = 20
  }
  begin() { this.n = 0 }
  // tail first, head second: the ribbon fades toward the tail
  add(tx, ty, tz, hx, hy, hz, r, g, b, w) {
    if (this.n >= this.cap) return
    const i = this.n++
    this.start.array.set([tx, ty, tz], i * 3)
    this.end.array.set([hx, hy, hz], i * 3)
    this.col.array.set([r, g, b, w], i * 4)
  }
  flush() {
    this.mesh.geometry.instanceCount = this.n
    this.start.needsUpdate = this.end.needsUpdate = this.col.needsUpdate = true
  }
}

// Points with a floor on their size in pixels: an engine a kilometre off is
// still a point of light.
export class Glows {
  constructor(capacity) {
    this.cap = capacity
    this.n = 0
    const g = new THREE.BufferGeometry()
    this.pos = new THREE.BufferAttribute(new Float32Array(capacity * 3), 3)
    this.col = new THREE.BufferAttribute(new Float32Array(capacity * 4), 4)   // rgb, size in metres
    this.pos.setUsage(THREE.DynamicDrawUsage); this.col.setUsage(THREE.DynamicDrawUsage)
    g.setAttribute('position', this.pos)
    g.setAttribute('aCol', this.col)
    this.uniforms = { ...U, uScale: { value: 1000 }, uPx: { value: 1 } }
    this.points = new THREE.Points(g, new THREE.ShaderMaterial({
      uniforms: this.uniforms,
      transparent: true, depthWrite: false, blending: THREE.AdditiveBlending,
      vertexShader: ATMOS + /* glsl */ `
        attribute vec4 aCol;
        uniform float uScale; uniform float uPx;
        varying vec3 vCol;
        void main() {
          vec4 mv = viewMatrix * vec4(position, 1.0);
          gl_Position = projectionMatrix * mv;
          float px = aCol.w * uScale / max(-mv.z, 0.1);
          float lo = 2.6 * uPx;
          gl_PointSize = clamp(px, lo, 220.0 * uPx);
          // below the floor, keep the same light in fewer pixels' worth of brightness
          vCol = aCol.rgb * transmit(cameraPosition, position) * clamp(px / lo, 0.25, 1.0);
        }`,
      fragmentShader: /* glsl */ `
        varying vec3 vCol;
        void main() {
          float d = length(gl_PointCoord - 0.5) * 2.0;
          float g = max(1.0 - d, 0.0);
          gl_FragColor = vec4(vCol * (g * g * g + 0.35 * g), 1.0);
        }`,
    }))
    this.points.frustumCulled = false
    this.points.renderOrder = 21
  }
  begin() { this.n = 0 }
  add(x, y, z, r, g, b, size) {
    if (this.n >= this.cap) return
    const i = this.n++
    this.pos.array.set([x, y, z], i * 3)
    this.col.array.set([r, g, b, size], i * 4)
  }
  flush() {
    this.points.geometry.setDrawRange(0, this.n)
    this.pos.needsUpdate = this.col.needsUpdate = true
  }
}

// Short-lived particles. kind 0: fire (white → orange → gone), 1: cyan, 2: smog vapour.
const KIND = [
  [[6, 5, 3.2], [3.2, 1.0, 0.15], [0.5, 0.06, 0.01]],
  [[1.5, 5, 6], [0.2, 2.2, 2.8], [0.02, 0.3, 0.5]],
  [[1.1, 0.7, 0.3], [0.8, 0.5, 0.2], [0.3, 0.18, 0.08]],
]
export class Sparks {
  constructor(capacity, glows) {
    this.cap = capacity
    this.glows = glows
    this.p = new Float32Array(capacity * 3)
    this.v = new Float32Array(capacity * 3)
    this.d = new Float32Array(capacity * 5)     // age, life, size, kind, drag
    this.live = 0
    this.head = 0
  }
  emit(x, y, z, vx, vy, vz, life, size, kind, drag = 1.5) {
    const i = this.head
    this.head = (this.head + 1) % this.cap
    this.p.set([x, y, z], i * 3)
    this.v.set([vx, vy, vz], i * 3)
    this.d.set([0, life, size, kind, drag], i * 5)
  }
  // a burst that drifts with base velocity (bx, by, bz)
  burst(x, y, z, bx, by, bz, count, speed, size, kind = 0, life = 0.7) {
    for (let i = 0; i < count; i++) {
      const u = Math.random() * 2 - 1, a = Math.random() * Math.PI * 2, s = Math.sqrt(1 - u * u)
      const sp = speed * (0.25 + 0.75 * Math.random())
      this.emit(x, y, z, bx + s * Math.cos(a) * sp, by + u * sp, bz + s * Math.sin(a) * sp, life * (0.5 + 0.8 * Math.random()), size * (0.5 + Math.random()), kind)
    }
  }
  // advance, and hand the living ones to the glow layer
  update(dt) {
    const { p, v, d, glows } = this
    for (let i = 0; i < this.cap; i++) {
      const o = i * 5
      if (d[o + 1] <= 0) continue
      d[o] += dt
      const k = d[o] / d[o + 1]
      if (k >= 1) { d[o + 1] = 0; continue }
      const j = i * 3
      p[j] += v[j] * dt; p[j + 1] += v[j + 1] * dt; p[j + 2] += v[j + 2] * dt
      if (d[o + 3] === 2) {       // vapour slows and hangs; fire keeps the speed it was thrown with
        const drag = Math.exp(-d[o + 4] * dt)
        v[j] *= drag; v[j + 1] *= drag; v[j + 2] *= drag
      }
      const c = KIND[d[o + 3]]
      const a = k < 0.25 ? c[0] : (k < 0.6 ? c[1] : c[2])
      const b = k < 0.25 ? c[1] : c[2]
      const t = k < 0.25 ? k / 0.25 : (k < 0.6 ? (k - 0.25) / 0.35 : 1)
      const fade = 1 - k
      glows.add(p[j], p[j + 1], p[j + 2], (a[0] + (b[0] - a[0]) * t) * fade, (a[1] + (b[1] - a[1]) * t) * fade, (a[2] + (b[2] - a[2]) * t) * fade, d[o + 2] * (d[o + 3] === 2 ? 1 + 3 * k : 1))
    }
  }
}
