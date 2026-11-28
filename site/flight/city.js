// The full city: a few thousand slab towers either side of one canyon, drawn as
// instanced boxes. They are meant to read as silhouettes, so there is almost no
// surface detail: a faint window grid, a few red beacons, and the fog does the rest.
// The towers repeat every uWrap.y metres along the canyon, so it never ends.

import * as THREE from './vendor/three.js'
import { U, ATMOS } from './atmos.js'

export const CANYON = 190           // half-width kept clear, metres
const CELL = 520
const COLS = 14                     // either side of the canyon
const PERIOD = U.uWrap.value.y

function rng(seed) { return () => ((seed = (seed * 16807) % 2147483647) / 2147483647) }

const TOWER_VS = /* glsl */ `
  attribute float aSeed;
  varying vec3 vW;
  varying vec3 vN;
  varying vec3 vNo;
  varying vec3 vO;
  varying float vSeed;
  void main() {
    mat4 im = instanceMatrix;
    #ifndef NO_WRAP
    im[3].z = wrapZ(im[3].z);
    #endif
    vec3 sc = vec3(length(im[0].xyz), length(im[1].xyz), length(im[2].xyz));
    vO = position * sc;
    vNo = normal;
    vSeed = aSeed;
    vec4 w = modelMatrix * im * vec4(position, 1.0);
    vW = w.xyz;
    vN = normalize(mat3(im) * normal);
    gl_Position = projectionMatrix * viewMatrix * w;
  }`

const TOWER_FS = /* glsl */ `
  varying vec3 vW;
  varying vec3 vN;
  varying vec3 vNo;
  varying vec3 vO;
  varying float vSeed;
  void main() {
    vec3 an = abs(vNo);
    vec3 n = normalize(vN);
    bool roof = an.y > 0.5;
    vec2 uv = an.x > 0.5 ? vO.zy : vO.xy;

    // structure: a darker band every few dozen floors, so the eye can count scale
    float band = roof ? 0.0 : smoothstep(0.90, 0.94, fract(uv.y / 86.0 + vSeed));
    vec3 albedo = vec3(0.026, 0.021, 0.017) * (1.0 - 0.45 * band) * (0.8 + 0.4 * hash11(vSeed * 7.3));

    // sunlight only reaches what stands clear of the smog
    float sunT = exp(-opticalDepth(vW, uSunDir, 60000.0).x);
    float ndl = max(dot(n, uSunDir), 0.0);
    vec3 col = albedo * (uSunCol * ndl * sunT * 1.4 + fogColor(n, vW) * 0.22 + skyBase(n) * 0.10 * sunT);

    // windows: a sparse grid, with whole floors that are lit or dark
    if (!roof) {
      vec2 cell = uv / vec2(6.0, 4.2);
      vec2 id = floor(cell);
      vec2 f = fract(cell);
      float floorLit = step(0.72, hash21(vec2(id.y * 0.37, vSeed * 91.0)));
      float h = hash21(id + vSeed * 53.0);
      float lit = step(0.955 - 0.16 * floorLit, h);
      float px = max(fwidth(cell.x), fwidth(cell.y));
      float sharp = smoothstep(0.9, 0.25, px);
      float win = lit * step(0.3, f.x) * step(f.x, 0.7) * step(0.36, f.y) * step(f.y, 0.64);
      // far away the grid is smaller than a pixel: draw its average instead of noise
      float far = (0.045 + 0.16 * floorLit) * 0.11;
      vec3 warm = mix(vec3(1.0, 0.5, 0.16), vec3(0.9, 0.7, 0.45), step(0.9, hash21(id.yx + vSeed)));
      col += warm * mix(far, win, sharp) * (0.16 + 0.3 * hash21(id + 9.0)) * (1.0 - band);
    }
    gl_FragColor = vec4(applyFog(col, cameraPosition, vW), 1.0);
  }`

export function createCity() {
  const group = new THREE.Group()
  const r = rng(20991)
  const boxes = []                  // [x, y0, z, w, h, d, yaw, seed]
  const tops = []                   // beacon positions

  const tower = (x, z, w, d, h, yaw, seed, list = boxes) => {
    list.push([x, 0, z, w, h, d, yaw, seed])
    let top = h, tw = w, td = d
    const steps = h > 2700 ? 2 : (r() < 0.6 ? 1 : 0)
    for (let i = 0; i < steps; i++) {
      tw *= 0.5 + 0.3 * r(); td *= 0.5 + 0.3 * r()
      const th = (0.08 + 0.16 * r()) * h
      list.push([x + (r() - 0.5) * (w - tw) * 0.6, top, z + (r() - 0.5) * (d - td) * 0.6, tw, th, td, yaw, seed + 0.31 * (i + 1)])
      top += th
    }
    if (r() < 0.45) {               // a mast
      const mh = 60 + 220 * r()
      list.push([x, top, z, 5 + 6 * r(), mh, 5 + 6 * r(), yaw, seed + 0.77])
      top += mh
    }
    tops.push([x, top + 4, z, r()])
  }

  // the tower that carries the sign in act 0 stands outside the repeating grid
  const landmark = []
  const SIGN = { x: 420, z: -1150, w: 300, d: 300, h: 1750 }
  tower(SIGN.x, SIGN.z, SIGN.w, SIGN.d, SIGN.h, 0, 0.42, landmark)
  const landmarkTops = tops.splice(0)

  for (let c = -COLS; c <= COLS; c++) {
    for (let k = 0; k < PERIOD / CELL; k++) {
      const w = 170 + 260 * r(), d = 170 + 260 * r()
      const z = -PERIOD / 2 + (k + 0.5) * CELL + (r() - 0.5) * 110
      // the canyon widens on the right for the opening, so the sign has a clear line to the ship
      const x = c * CELL + (r() - 0.5) * 110 + (c === 1 && z > SIGN.z - 100 && z < 2600 ? 210 : 0)
      const near = Math.abs(c) <= 2
      let h = (near ? 1250 : 800) + 1150 * Math.pow(r(), 1.4)
      if (r() < 0.085) h = 2900 + 1500 * r()        // the few that stand clear of the smog
      const yaw = r() < 0.72 ? 0 : (r() - 0.5) * 0.5
      const seed = r()
      if (Math.abs(x) - 0.5 * Math.hypot(w, d) < CANYON) continue
      if (Math.abs(x - SIGN.x) < 420 && Math.abs(z - SIGN.z) < 420) continue
      tower(x, z, w, d, h, yaw, seed)
    }
  }

  const geo = new THREE.BoxGeometry(1, 1, 1).translate(0, 0.5, 0)
  const build = (list, defines) => {
    const g = geo.clone()
    g.setAttribute('aSeed', new THREE.InstancedBufferAttribute(new Float32Array(list.map(b => b[7])), 1))
    const mat = new THREE.ShaderMaterial({ uniforms: U, defines, vertexShader: ATMOS + TOWER_VS, fragmentShader: ATMOS + TOWER_FS })
    const mesh = new THREE.InstancedMesh(g, mat, list.length)
    const m = new THREE.Matrix4(), q = new THREE.Quaternion(), up = new THREE.Vector3(0, 1, 0)
    list.forEach((b, i) => {
      m.compose(new THREE.Vector3(b[0], b[1], b[2]), q.setFromAxisAngle(up, b[6]), new THREE.Vector3(b[3], b[4], b[5]))
      mesh.setMatrixAt(i, m)
    })
    mesh.frustumCulled = false
    return mesh
  }
  group.add(build(boxes, {}))
  group.add(build(landmark, { NO_WRAP: 1 }))

  // red aviation beacons on the tops, each on its own slow blink
  const all = tops.concat(landmarkTops.map(t => [t[0], t[1], t[2], t[3], 1]))
  const pos = new Float32Array(all.length * 3), dat = new Float32Array(all.length * 2)
  all.forEach((t, i) => { pos.set([t[0], t[1], t[2]], i * 3); dat.set([t[3], t[4] ? 1 : 0], i * 2) })
  const bg = new THREE.BufferGeometry()
  bg.setAttribute('position', new THREE.BufferAttribute(pos, 3))
  bg.setAttribute('aDat', new THREE.BufferAttribute(dat, 2))
  const beacons = new THREE.Points(bg, new THREE.ShaderMaterial({
    uniforms: { ...U, uPx: { value: 1 } },
    transparent: true, depthWrite: false, blending: THREE.AdditiveBlending,
    vertexShader: ATMOS + /* glsl */ `
      attribute vec2 aDat;
      uniform float uPx;
      varying float vA;
      void main() {
        vec3 p = position;
        if (aDat.y < 0.5) p.z = wrapZ(p.z);
        vec4 mv = viewMatrix * vec4(p, 1.0);
        gl_Position = projectionMatrix * mv;
        float blink = smoothstep(0.55, 0.9, sin(uTime * (1.3 + aDat.x) + aDat.x * 40.0) * 0.5 + 0.5);
        vA = (0.25 + 0.75 * blink) * transmit(cameraPosition, p);
        gl_PointSize = clamp(26.0 * uPx * 1000.0 / -mv.z, 2.0 * uPx, 14.0 * uPx);
      }`,
    fragmentShader: /* glsl */ `
      varying float vA;
      void main() {
        float d = length(gl_PointCoord - 0.5);
        float g = smoothstep(0.5, 0.0, d);
        gl_FragColor = vec4(vec3(3.2, 0.22, 0.12) * g * g * vA, 1.0);
      }`,
  }))
  beacons.frustumCulled = false
  group.add(beacons)

  // the sign: blank and dull until the city has something to say
  const canvas = document.createElement('canvas')
  canvas.width = 512; canvas.height = 768
  const ctx = canvas.getContext('2d')
  const tex = new THREE.CanvasTexture(canvas)
  tex.colorSpace = THREE.SRGBColorSpace
  tex.anisotropy = 8
  const signU = { ...U, uMap: { value: tex }, uGlow: { value: 1 } }
  const sign = new THREE.Mesh(new THREE.PlaneGeometry(230, 345), new THREE.ShaderMaterial({
    uniforms: signU,
    vertexShader: /* glsl */ `
      varying vec2 vUv; varying vec3 vW;
      void main() { vUv = uv; vec4 w = modelMatrix * vec4(position, 1.0); vW = w.xyz; gl_Position = projectionMatrix * viewMatrix * w; }`,
    fragmentShader: ATMOS + /* glsl */ `
      uniform sampler2D uMap; uniform float uGlow;
      varying vec2 vUv; varying vec3 vW;
      void main() {
        vec3 c = texture2D(uMap, vUv).rgb;
        float scan = 0.82 + 0.18 * sin(vUv.y * 900.0);
        gl_FragColor = vec4(applyFog(c * scan * uGlow, cameraPosition, vW), 1.0);
      }`,
  }))
  // flush on the face of the landmark tower that looks back up the canyon
  sign.position.set(SIGN.x - 20, 1170, SIGN.z + SIGN.d / 2 + 3)
  group.add(sign)

  const drawSign = lines => {
    ctx.fillStyle = '#3a0705'; ctx.fillRect(0, 0, 512, 768)
    const g = ctx.createRadialGradient(256, 384, 40, 256, 384, 520)
    g.addColorStop(0, 'rgba(255,60,30,0.55)'); g.addColorStop(1, 'rgba(120,10,5,0.2)')
    ctx.fillStyle = g; ctx.fillRect(0, 0, 512, 768)
    if (lines) {
      ctx.fillStyle = '#fff2e6'; ctx.textAlign = 'center'; ctx.textBaseline = 'middle'
      lines.forEach((l, i) => {
        ctx.font = `700 ${l.size}px ui-monospace, Menlo, Consolas, monospace`
        ctx.fillText(l.text, 256, 384 + (i - (lines.length - 1) / 2) * 150)
      })
    } else {
      // idle: abstract strokes, no message
      ctx.fillStyle = 'rgba(255,190,160,0.35)'
      for (let i = 0; i < 5; i++) ctx.fillRect(96, 180 + i * 96, 320 - (i % 2) * 120, 26)
    }
    tex.needsUpdate = true
  }
  drawSign(null)

  return {
    group,
    sign: {
      set: (lines, glow) => { drawSign(lines); signU.uGlow.value = glow },
      glow: v => { signU.uGlow.value = v },
    },
    setPixelRatio: px => { beacons.material.uniforms.uPx.value = px },
  }
}
