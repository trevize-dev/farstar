// The air. Everything in the world is drawn through the same two fogs, and the
// sky is drawn through them too, so a distant tower fades into exactly the colour
// of the sky behind it. That is the whole look: silhouettes in haze.
//
//   smog   a dense layer that is full below uLayer.x and gone above uLayer.y
//   haze   a thin fog everywhere, which only shows over tens of kilometres
//
// The smog's optical depth along a ray is exact (the density is piecewise linear
// in height, so it integrates in closed form), which is what lets the ship climb
// out through the top of it without a seam.

import * as THREE from './vendor/three.js'

export const U = {
  uTime: { value: 0 },
  uSunDir: { value: new THREE.Vector3(-0.27, 0.13, -1).normalize() },
  uSunCol: { value: new THREE.Vector3(9.0, 5.4, 2.2) },
  uSunCos: { value: Math.cos(2.4 * Math.PI / 180) },
  uFogLit: { value: new THREE.Vector3(0.60, 0.31, 0.10) },
  uFogShade: { value: new THREE.Vector3(0.135, 0.068, 0.028) },
  // smog full below x, gone above y, density z per metre; w is the thin haze density
  uLayer: { value: new THREE.Vector4(2250, 2750, 0.00030, 0.000011) },
  uSkyZenith: { value: new THREE.Vector3(0.012, 0.035, 0.11) },
  uSkyHorizon: { value: new THREE.Vector3(1.0, 0.5, 0.19) },
  // the city repeats along z around this point, so the flight never runs out of it
  uWrap: { value: new THREE.Vector2(0, 30000) },
}

export const ATMOS = /* glsl */ `
uniform float uTime;
uniform vec3 uSunDir;
uniform vec3 uSunCol;
uniform float uSunCos;
uniform vec3 uFogLit;
uniform vec3 uFogShade;
uniform vec4 uLayer;
uniform vec3 uSkyZenith;
uniform vec3 uSkyHorizon;
uniform vec2 uWrap;

float hash11(float x) { return fract(sin(x * 127.1 + 1.7) * 43758.5453); }
float hash21(vec2 p) { return fract(sin(dot(p, vec2(127.1, 311.7))) * 43758.5453); }
float hash31(vec3 p) { return fract(sin(dot(p, vec3(127.1, 311.7, 74.7))) * 43758.5453); }
float vnoise(vec2 p) {
  vec2 i = floor(p), f = fract(p);
  f = f * f * (3.0 - 2.0 * f);
  return mix(mix(hash21(i), hash21(i + vec2(1, 0)), f.x), mix(hash21(i + vec2(0, 1)), hash21(i + vec2(1, 1)), f.x), f.y);
}
float fbm(vec2 p) {
  float a = 0.5, s = 0.0;
  for (int i = 0; i < 4; i++) { s += a * vnoise(p); p = p * 2.03 + 17.0; a *= 0.5; }
  return s;
}

// world z of a city instance, repeated around the camera
float wrapZ(float z) { return mod(z - uWrap.x + 0.5 * uWrap.y, uWrap.y) + uWrap.x - 0.5 * uWrap.y; }

// antiderivative in height of the smog density profile (1 below a, linear to 0 at b)
float smogP(float y) {
  float a = uLayer.x, b = uLayer.y;
  float t = clamp(y, a, b) - a;
  return min(y, a) + t - t * t / (2.0 * (b - a));
}
// x: smog, y: thin haze
vec2 opticalDepth(vec3 ro, vec3 rd, float dist) {
  float y1 = ro.y + rd.y * dist;
  float dy = y1 - ro.y;
  float rho = abs(dy) < 1.0
    ? 1.0 - clamp((0.5 * (ro.y + y1) - uLayer.x) / (uLayer.y - uLayer.x), 0.0, 1.0)
    : (smogP(y1) - smogP(ro.y)) / dy;
  return dist * vec2(uLayer.z * rho, uLayer.w);
}

// what the smog looks like in a direction: dull in shade, glowing toward the sun
vec3 fogColor(vec3 rd, vec3 ro) {
  float s = max(dot(rd, uSunDir), 0.0);
  vec3 c = mix(uFogShade, uFogLit, 0.12 + 0.88 * pow(s, 3.0));
  c += uSunCol * (0.028 * pow(s, 14.0) + 0.09 * pow(s, 220.0));
  float above = smoothstep(uLayer.x, uLayer.y, ro.y);
  // from inside, the depths below are dark; from above, the top of the layer is sunlit
  c *= mix(mix(0.5, 1.0, smoothstep(-0.45, 0.2, rd.y)), 1.15, above);
  return c;
}
vec3 skyBase(vec3 rd) {
  float h = max(rd.y, 0.0);
  float s = max(dot(rd, uSunDir), 0.0);
  vec3 c = mix(uSkyHorizon, uSkyZenith, pow(h, 0.42));
  c += uSunCol * (0.035 * pow(s, 6.0) + 0.14 * pow(s, 60.0));
  return c;
}
vec3 skyColor(vec3 rd) {
  vec3 c = skyBase(rd);
  float s = dot(rd, uSunDir);
  // the disc, with a little limb darkening
  float r = clamp((1.0 - s) / (1.0 - uSunCos), 0.0, 1.0);
  float disc = smoothstep(1.0, 0.94, r);
  c += uSunCol * disc * (0.9 + 0.9 * sqrt(1.0 - r * r * 0.9));
  // stars, only where the sky is dark
  vec3 g = rd * 190.0;
  vec3 id = floor(g);
  float st = step(0.9935, hash31(id)) * smoothstep(0.32, 0.0, length(fract(g) - 0.5));
  c += vec3(0.75, 0.85, 1.0) * st * (0.5 + 1.5 * hash31(id + 3.1)) * smoothstep(0.08, 0.5, rd.y);
  return c;
}
vec3 applyFog(vec3 col, vec3 ro, vec3 wp) {
  vec3 d = wp - ro;
  float dist = length(d);
  vec3 rd = d / dist;
  vec2 od = opticalDepth(ro, rd, dist);
  col = mix(skyBase(rd), col, exp(-od.y));
  return mix(fogColor(rd, ro), col, exp(-od.x));
}
// how much of a light at wp reaches the eye (for additive things)
float transmit(vec3 ro, vec3 wp) {
  vec3 d = wp - ro;
  float dist = length(d);
  vec2 od = opticalDepth(ro, d / dist, dist);
  return exp(-od.x - od.y);
}
`

// The sky: a dome that follows the camera, seen through the smog like everything else.
export function createSky() {
  const mat = new THREE.ShaderMaterial({
    uniforms: U,
    side: THREE.BackSide,
    depthWrite: false,
    depthTest: false,
    vertexShader: /* glsl */ `
      varying vec3 vDir;
      void main() {
        vDir = position;
        vec4 p = projectionMatrix * viewMatrix * vec4(position + cameraPosition, 1.0);
        gl_Position = p.xyww;
      }`,
    fragmentShader: ATMOS + /* glsl */ `
      varying vec3 vDir;
      void main() {
        vec3 rd = normalize(vDir);
        vec3 c = skyColor(rd);
        float od = opticalDepth(cameraPosition, rd, 90000.0).x;
        c = mix(fogColor(rd, cameraPosition), c, exp(-od));
        gl_FragColor = vec4(c, 1.0);
      }`,
  })
  const mesh = new THREE.Mesh(new THREE.SphereGeometry(1, 48, 24), mat)
  mesh.frustumCulled = false
  mesh.renderOrder = -10
  return mesh
}

// The top of the smog seen from above: the fog itself is smooth, so a sheet of
// noise at the top of the layer gives the "sea" its billows.
export function createSmogTop() {
  const mat = new THREE.ShaderMaterial({
    uniforms: U,
    transparent: true,
    depthWrite: false,
    vertexShader: /* glsl */ `
      varying vec3 vW;
      void main() {
        vec4 w = modelMatrix * vec4(position, 1.0);
        vW = w.xyz;
        gl_Position = projectionMatrix * viewMatrix * w;
      }`,
    fragmentShader: ATMOS + /* glsl */ `
      varying vec3 vW;
      void main() {
        float lift = cameraPosition.y - vW.y;
        if (lift < 20.0) discard;
        vec3 rd = normalize(vW - cameraPosition);
        vec2 q = vW.xz * 0.00035 + vec2(uTime * 0.004, 0.0);
        float n = fbm(q) * 0.65 + fbm(q * 3.1 + 9.0) * 0.35;
        // billows catch the sun on the side facing it
        float lit = 0.5 + 0.5 * (fbm(q + uSunDir.xz * 0.06) - fbm(q - uSunDir.xz * 0.06)) * 6.0;
        vec3 c = fogColor(rd, cameraPosition) * (0.62 + 0.55 * n + 0.3 * clamp(lit, 0.0, 1.0));
        float a = smoothstep(0.3, 0.62, n) * smoothstep(20.0, 320.0, lift) * 0.8;
        c = applyFog(c, cameraPosition, vW);
        gl_FragColor = vec4(c, a);
      }`,
  })
  const mesh = new THREE.Mesh(new THREE.PlaneGeometry(160000, 160000).rotateX(-Math.PI / 2), mat)
  mesh.position.y = U.uLayer.value.y - 130
  mesh.frustumCulled = false
  mesh.renderOrder = 5
  return mesh
}
