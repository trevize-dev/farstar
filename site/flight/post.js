// The lens. World, then cockpit over it, then light shafts from the sun, bloom,
// and one grading pass that does the tone map, the colour, the grain and the
// vignette. Everything before the last pass is linear HDR.

import * as THREE from './vendor/three.js'
import { EffectComposer, RenderPass, ShaderPass, UnrealBloomPass } from './vendor/three.js'

const QUAD_VS = /* glsl */ `varying vec2 vUv; void main() { vUv = uv; gl_Position = vec4(position.xy, 0.0, 1.0); }`

// Radial light shafts: smear whatever is brighter than the threshold away from
// the sun's place on screen. Towers in front of the glow cut the shafts.
const RAYS = {
  uniforms: { tDiffuse: { value: null }, uSun: { value: new THREE.Vector2(0.5, 0.5) }, uStrength: { value: 0 }, uAspect: { value: 1 } },
  vertexShader: QUAD_VS,
  fragmentShader: /* glsl */ `
    uniform sampler2D tDiffuse; uniform vec2 uSun; uniform float uStrength; uniform float uAspect;
    varying vec2 vUv;
    void main() {
      vec3 base = texture2D(tDiffuse, vUv).rgb;
      if (uStrength <= 0.001) { gl_FragColor = vec4(base, 1.0); return; }
      const int N = 40;
      vec2 d = (uSun - vUv) * (0.92 / float(N));
      float j = fract(sin(dot(gl_FragCoord.xy, vec2(12.9898, 78.233))) * 43758.5453);
      vec2 p = vUv + d * j;
      vec3 acc = vec3(0.0);
      float w = 1.0;
      for (int i = 0; i < N; i++) {
        p += d;
        vec3 s = texture2D(tDiffuse, clamp(p, 0.001, 0.999)).rgb;
        float l = max(s.r, max(s.g, s.b));
        acc += s * smoothstep(0.7, 1.8, l) * w * smoothstep(0.6, 0.12, length((p - uSun) * vec2(uAspect, 1.0)));
        w *= 0.965;
      }
      float r = length((vUv - uSun) * vec2(uAspect, 1.0));
      gl_FragColor = vec4(base + acc / float(N) * uStrength * smoothstep(1.6, 0.0, r), 1.0);
    }`,
}

const GRADE = {
  uniforms: {
    tDiffuse: { value: null }, uTime: { value: 0 }, uExposure: { value: 1 }, uDim: { value: 0 }, uFlash: { value: 0 },
    uGrain: { value: 0.045 }, uVignette: { value: 0.5 }, uSat: { value: 0.86 }, uAberr: { value: 0.0006 },
  },
  vertexShader: QUAD_VS,
  fragmentShader: /* glsl */ `
    uniform sampler2D tDiffuse; uniform float uTime; uniform float uExposure; uniform float uDim; uniform float uFlash;
    uniform float uGrain; uniform float uVignette; uniform float uSat; uniform float uAberr;
    varying vec2 vUv;
    vec3 aces(vec3 x) { return clamp((x * (2.51 * x + 0.03)) / (x * (2.43 * x + 0.59) + 0.14), 0.0, 1.0); }
    void main() {
      vec2 c = vUv - 0.5;
      // a little chromatic fringe toward the corners, like an anamorphic lens
      vec2 off = c * dot(c, c) * uAberr * 8.0;
      vec3 col = vec3(texture2D(tDiffuse, vUv + off).r, texture2D(tDiffuse, vUv).g, texture2D(tDiffuse, vUv - off).b);
      col *= uExposure * (1.0 - uVignette * smoothstep(0.25, 0.95, length(c * vec2(1.0, 0.82))));
      col += uFlash;
      col = aces(col);
      // muted: pull saturation down, then warm the highlights and cool the shadows a touch
      float l = dot(col, vec3(0.2126, 0.7152, 0.0722));
      col = mix(vec3(l), col, uSat);
      col *= mix(vec3(0.94, 0.99, 1.06), vec3(1.05, 1.0, 0.93), smoothstep(0.0, 0.7, l));
      // a firmer toe: near things go properly dark against the haze
      col = mix(col, col * col * (3.0 - 2.0 * col), 0.55);
      col = mix(col, vec3(l) * vec3(0.45, 0.2, 0.15), uDim);
      col = pow(col, vec3(1.0 / 2.2));
      float g = fract(sin(dot(gl_FragCoord.xy + fract(uTime) * 311.0, vec2(12.9898, 78.233))) * 43758.5453) - 0.5;
      col += g * uGrain * (1.1 - l);
      gl_FragColor = vec4(col, 1.0);
    }`,
}

export function createPost(renderer, scene, camera, cockpit) {
  const size = renderer.getDrawingBufferSize(new THREE.Vector2())
  const target = new THREE.WebGLRenderTarget(size.x, size.y, { type: THREE.HalfFloatType, samples: 4 })
  const composer = new EffectComposer(renderer, target)
  const world = new RenderPass(scene, camera)
  const inside = new RenderPass(cockpit.scene, cockpit.camera)
  inside.clear = false
  inside.clearDepth = true
  const rays = new ShaderPass(RAYS)
  const bloom = new UnrealBloomPass(new THREE.Vector2(size.x, size.y), 0.5, 0.75, 0.95)
  const grade = new ShaderPass(GRADE)
  composer.addPass(world)
  composer.addPass(inside)
  composer.addPass(rays)
  composer.addPass(bloom)
  composer.addPass(grade)

  const v = new THREE.Vector3(), f = new THREE.Vector3()
  return {
    composer, rays: rays.uniforms, grade: grade.uniforms, bloom, inside,
    resize(w, h, ratio) {
      composer.setPixelRatio(ratio)
      composer.setSize(w, h)
      rays.uniforms.uAspect.value = w / h
    },
    // where the sun is on screen, and whether it is in front of the lens at all
    aim(sunDir, strength) {
      camera.getWorldDirection(f)
      const facing = f.dot(sunDir)
      v.copy(camera.position).addScaledVector(sunDir, 1e5).project(camera)
      rays.uniforms.uSun.value.set(v.x * 0.5 + 0.5, v.y * 0.5 + 0.5)
      rays.uniforms.uStrength.value = strength * THREE.MathUtils.smoothstep(facing, 0.1, 0.5)
    },
    render(dt) { composer.render(dt) },
  }
}
