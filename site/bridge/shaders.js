// WGSL for the bridge, in four passes:
//
//   world      the view out of the canopy: a painted plate (two during a flight,
//              crossfading), seen through the camera, with speed blur, lightning
//              relighting the smog, fly-by towers and traffic, rain, the relay's
//              beacon and the sandbox's link to it, the gate's scan, and the jump.
//   bright     the brightest parts of that, at a quarter size
//   blur       a separable blur of those, run twice, for bloom
//   composite  the world through wet glass, plus bloom, then the cockpit over it,
//              lit by the flashes outside; then grain, aberration and vignette.
//
// Everything is in canvas pixels, y down, so the page's camera maths (world.js)
// and the shader agree on where things are.

const COMMON = /* wgsl */ `
@vertex
fn vs(@builtin(vertex_index) i: u32) -> @builtin(position) vec4f {
  var v = array<vec2f, 3>(vec2f(-1.0, -1.0), vec2f(3.0, -1.0), vec2f(-1.0, 3.0));
  return vec4f(v[i], 0.0, 1.0);
}
fn h11(x: f32) -> f32 { return fract(sin(x * 127.1 + 1.7) * 43758.5453); }
fn h21(p: vec2f) -> f32 {
  var q = fract(p * vec2f(123.34, 456.21));
  q += dot(q, q + 45.32);
  return fract(q.x * q.y);
}
fn h22(p: vec2f) -> vec2f { let n = h21(p); return vec2f(n, h21(p + n * 17.0)); }
fn vnoise(p: vec2f) -> f32 {
  let i = floor(p);
  let f = fract(p);
  let w = f * f * (3.0 - 2.0 * f);
  return mix(mix(h21(i), h21(i + vec2f(1.0, 0.0)), w.x), mix(h21(i + vec2f(0.0, 1.0)), h21(i + vec2f(1.0, 1.0)), w.x), w.y);
}
fn fbm(p0: vec2f) -> f32 {
  var p = p0;
  var a = 0.5;
  var s = 0.0;
  for (var i = 0; i < 5; i++) { s += a * vnoise(p); p = p * 2.03 + vec2f(1.7, 9.2); a *= 0.5; }
  return s;
}
fn segDist(p: vec2f, a: vec2f, b: vec2f) -> vec2f {
  let pa = p - a;
  let ba = b - a;
  let h = clamp(dot(pa, ba) / dot(ba, ba), 0.0, 1.0);
  return vec2f(length(pa - ba * h), h);
}
fn luma(c: vec3f) -> f32 { return dot(c, vec3f(0.2126, 0.7152, 0.0722)); }
const CYAN = vec3f(0.25, 0.92, 1.0);
const AMBER = vec3f(1.0, 0.62, 0.26);
const RED = vec3f(1.0, 0.12, 0.10);
const COOL = vec3f(0.62, 0.72, 1.0);
`

export const WORLD = COMMON + /* wgsl */ `
struct W {
  res: vec4f,     // w, h, time, flash
  camA: vec4f,    // plate A: scale (canvas px per plate px), centre x, centre y (plate px), roll
  camB: vec4f,    // plate B, the same
  sizeA: vec4f,   // plate A w, h; crossfade to B (0..1); speed blur
  sizeB: vec4f,   // plate B w, h; focus x, y (canvas px)
  fx: vec4f,      // beacon x, y; beacon strength; link beam strength
  fx2: vec4f,     // pod x, y; pod strength; warp
  fx3: vec4f,     // bolt x; bolt seed; bolt strength; scan line y (0..1 of canvas, <0 none)
  fx4: vec4f,     // scan colour (0 red, 1 cyan); speed (rain stretch); sky line y (canvas px); haze
  tower: vec4f,   // fly-by tower: centre x, y; height; strength
  tower2: vec4f,  // which (0 a, 1 b); mirror (1 or -1); blur px; -
  traffic: vec4f, // traffic: centre x, y; width; strength
};
@group(0) @binding(0) var<uniform> u: W;
@group(0) @binding(1) var smp: sampler;
@group(0) @binding(2) var plateA: texture_2d<f32>;
@group(0) @binding(3) var plateB: texture_2d<f32>;
@group(0) @binding(4) var towerA: texture_2d<f32>;
@group(0) @binding(5) var towerB: texture_2d<f32>;
@group(0) @binding(6) var trafficT: texture_2d<f32>;

fn platePx(p: vec2f, cam: vec4f) -> vec2f {
  let d = p - u.sizeB.zw;
  let c = cos(-cam.w);
  let s = sin(-cam.w);
  let r = vec2f(c * d.x - s * d.y, s * d.x + c * d.y);
  return r / cam.x + cam.yz;
}

fn samplePlate(t: texture_2d<f32>, p: vec2f, cam: vec4f, size: vec2f) -> vec3f {
  let q = platePx(p, cam);
  let blur = u.sizeA.w;
  if (blur < 0.001) {
    return textureSampleLevel(t, smp, q / size, 0.0).rgb;
  }
  // speed: smear along the line to the vanishing point
  let toC = q - cam.yz;
  var acc = vec3f(0.0);
  for (var i = 0; i < 10; i++) {
    let k = 1.0 - f32(i) * blur * 0.012;
    acc += textureSampleLevel(t, smp, (cam.yz + toC * k) / size, 0.0).rgb;
  }
  return acc / 10.0;
}

// a picture with alpha, stretched over a rect, smeared sideways by blur px
fn layer(t: texture_2d<f32>, p: vec2f, centre: vec2f, h: f32, mirror: f32, blur: f32) -> vec4f {
  let dim = vec2f(textureDimensions(t));
  let w = h * dim.x / dim.y;
  var acc = vec4f(0.0);
  for (var i = 0; i < 6; i++) {
    let o = (f32(i) / 5.0 - 0.5) * blur;
    var uv = (p + vec2f(o, 0.0) - centre) / vec2f(w, h) + 0.5;
    if (mirror < 0.0) { uv.x = 1.0 - uv.x; }
    let inside = step(0.0, uv.x) * step(uv.x, 1.0) * step(0.0, uv.y) * step(uv.y, 1.0);
    acc += textureSampleLevel(t, smp, clamp(uv, vec2f(0.0), vec2f(1.0)), 0.0) * inside;
  }
  return acc / 6.0;
}

@fragment
fn fs(@builtin(position) frag: vec4f) -> @location(0) vec4f {
  let p = frag.xy;
  let res = u.res.xy;
  let t = u.res.z;
  let fl = u.res.w;
  let ny = p.y / res.y;

  var col = samplePlate(plateA, p, u.camA, u.sizeA.xy);
  let fade = u.sizeA.z;
  if (fade > 0.001) {
    let b = samplePlate(plateB, p, u.camB, u.sizeB.xy);
    col = mix(col, b, fade);
  }
  // haze through the middle of a flight
  col = mix(col, vec3f(0.22, 0.11, 0.06), u.fx4.w);

  // lightning: the smog lights from inside, the city's faces catch it
  let sky = 1.0 - smoothstep(u.fx4.z - res.y * 0.15, u.fx4.z + res.y * 0.05, p.y);
  let cl = fbm(p / res.y * vec2f(2.2, 4.0) + vec2f(t * 0.01, 0.0));
  col += fl * (col * 1.4 + sky * (0.10 + 0.5 * cl * cl) * COOL);

  // the bolt itself
  if (u.fx3.z > 0.01) {
    let seed = u.fx3.y;
    let yb = u.fx4.z - res.y * (0.02 + seed * 0.12);
    if (p.y < yb) {
      let yy = p.y / res.y;
      let xo = u.fx3.x + ((fbm(vec2f(yy * 4.0, seed * 10.0)) - 0.5) * 0.3 + (vnoise(vec2f(yy * 45.0, seed * 3.0)) - 0.5) * 0.025) * res.y;
      let d = abs(p.x - xo) / res.y;
      let f = smoothstep(yb, yb - res.y * 0.05, p.y);
      col += u.fx3.z * f * (0.0012 / (d + 0.0012) + exp(-d * 30.0) * 0.4) * COOL;
    }
  }

  // the relay's beacon, and the link the agent opened to it
  let bp = u.fx.xy;
  if (u.fx.z > 0.0) {
    let d = length(p - bp) / res.y;
    let pulse = pow(0.5 + 0.5 * sin(t * 2.2), 6.0);
    let bc = mix(vec3f(1.0, 0.3, 0.1), CYAN, u.fx.w);
    col += bc * u.fx.z * ((pulse * 0.6 + u.fx.w) * exp(-d * 160.0) * 2.0 + (pulse * 0.1 + u.fx.w * 0.25) * exp(-d * 14.0));
  }
  if (u.fx.w > 0.0) {
    let ship = vec2f(res.x * 0.5, res.y * 1.05);
    let sd = segDist(p, ship, bp);
    let d = sd.x / res.y;
    let pk = pow(fract(sd.y * 4.0 - t * 1.1), 10.0);
    col += CYAN * u.fx.w * (0.0005 / (d + 0.0005) * (0.2 + pk) + exp(-d * 90.0) * 0.08) * smoothstep(0.0, 0.08, 1.0 - sd.y + 0.04);
  }
  // the sandbox in flight
  if (u.fx2.z > 0.0) {
    let d = length(p - u.fx2.xy) / res.y;
    col += CYAN * u.fx2.z * (exp(-d * 260.0) * 3.0 + exp(-d * 28.0) * 0.35);
  }

  // traffic crossing, then a tower going by close
  if (u.traffic.w > 0.0) {
    let tr = layer(trafficT, p, u.traffic.xy, u.traffic.z * 0.5, 1.0, u.traffic.z * 0.04);
    // a few hundred metres off: some smog between us and them
    let trc = mix(tr.rgb, vec3f(0.26, 0.14, 0.09), 0.35) * (1.0 + fl * 1.2);
    col = mix(col, trc, tr.a * u.traffic.w);
  }
  if (u.tower.w > 0.0) {
    var tw = vec4f(0.0);
    if (u.tower2.x < 0.5) { tw = layer(towerA, p, u.tower.xy, u.tower.z, u.tower2.y, u.tower2.z); }
    else { tw = layer(towerB, p, u.tower.xy, u.tower.z, u.tower2.y, u.tower2.z); }
    let lit = tw.rgb * (1.0 + fl * 1.5) + fl * 0.1 * COOL;
    col = mix(col, lit, tw.a * u.tower.w);
  }

  // the gate scanning the ship
  if (u.fx3.w >= 0.0) {
    let sy = u.fx3.w * res.y;
    let d = abs(p.y - sy) / res.y;
    let sc = mix(RED, CYAN, u.fx4.x);
    col += sc * (0.0015 / (d + 0.0015) * 0.6 + exp(-d * 25.0) * 0.12) * (0.8 + 0.2 * sin(p.x * 0.3 + t * 40.0));
    col = mix(col, col * (sc * 0.6 + 0.4), step(p.y, sy) * 0.15);
  }

  // rain, streaking toward the glass faster as the ship flies
  let speed = u.fx4.y;
  let fc = u.sizeB.zw;
  for (var k = 0; k < 3; k++) {
    let sc = 1.0 + f32(k) * 0.7;
    var q = p / res.y;
    // in flight the drops come at the canopy from the vanishing point
    let rel = (p - fc) / res.y;
    let ang = atan2(rel.y, rel.x);
    let rad = length(rel);
    let still = vec2f(q.x * 110.0 * sc + q.y * 14.0, q.y * 1.3 * sc + t * (2.4 + f32(k) * 0.8));
    let moving = vec2f(ang * 60.0 * sc, log(rad + 0.02) * 2.0 * sc - t * (4.0 + f32(k)));
    let g = mix(still, moving, speed);
    let id = floor(g.x);
    let fx = fract(g.x) - 0.5;
    let ry = fract(g.y + h11(id * 1.31 + f32(k) * 7.0));
    let len = mix(0.22, 0.5, speed);
    let s = smoothstep(0.12, 0.0, abs(fx)) * smoothstep(0.0, 0.03, ry) * smoothstep(len, 0.03, ry) * step(0.55, h11(id + f32(k) * 3.0));
    col += s * vec3f(0.45, 0.5, 0.58) * (0.06 + fl * 0.5 + speed * 0.08) / sc;
  }

  // the jump
  let wp = u.fx2.w;
  if (wp > 0.0) {
    let c = (p - fc) / res.y;
    let r = length(c);
    let a = atan2(c.y, c.x);
    let id = floor(a * 90.0);
    let n = h11(id);
    let z = fract(log(r + 0.001) * 0.8 - t * (0.6 + 5.0 * wp) + n);
    let streak = pow(smoothstep(0.3, 0.95, z) * smoothstep(1.0, 0.95, z), 2.0) * step(0.8, n) * smoothstep(0.03, 0.3, r);
    col *= 1.0 - smoothstep(0.0, 0.6, wp) * 0.9;
    col += mix(CYAN, vec3f(1.0, 0.55, 0.85), h11(id * 3.7)) * streak * smoothstep(0.0, 0.5, wp) * 2.4;
    col += vec3f(0.8, 0.9, 1.0) * pow(smoothstep(0.9, 1.0, wp), 2.0) * 2.5;
  }
  return vec4f(col, 1.0);
}
`

export const BRIGHT = COMMON + /* wgsl */ `
@group(0) @binding(0) var smp: sampler;
@group(0) @binding(1) var src: texture_2d<f32>;
@fragment
fn fs(@builtin(position) frag: vec4f) -> @location(0) vec4f {
  let dim = vec2f(textureDimensions(src));
  let out = dim / 4.0;
  let uv = frag.xy / out;
  let px = 1.0 / dim;
  var c = vec3f(0.0);
  for (var y = -1; y <= 1; y += 2) {
    for (var x = -1; x <= 1; x += 2) {
      c += textureSampleLevel(src, smp, uv + vec2f(f32(x), f32(y)) * px * 1.0, 0.0).rgb;
    }
  }
  c /= 4.0;
  let l = luma(c);
  let k = smoothstep(0.45, 1.1, l);
  return vec4f(c * k, 1.0);
}
`

export const BLUR = COMMON + /* wgsl */ `
struct B { dir: vec4f };
@group(0) @binding(0) var<uniform> b: B;
@group(0) @binding(1) var smp: sampler;
@group(0) @binding(2) var src: texture_2d<f32>;
@fragment
fn fs(@builtin(position) frag: vec4f) -> @location(0) vec4f {
  let dim = vec2f(textureDimensions(src));
  let uv = frag.xy / dim;
  let d = b.dir.xy / dim;
  let w = array<f32, 5>(0.227, 0.194, 0.121, 0.054, 0.016);
  var c = textureSampleLevel(src, smp, uv, 0.0).rgb * w[0];
  for (var i = 1; i < 5; i++) {
    let o = d * f32(i) * 1.6;
    c += (textureSampleLevel(src, smp, uv + o, 0.0).rgb + textureSampleLevel(src, smp, uv - o, 0.0).rgb) * w[i];
  }
  return vec4f(c, 1.0);
}
`

export const COMPOSITE = COMMON + /* wgsl */ `
struct C {
  res: vec4f,    // w, h, time, flash
  cock: vec4f,   // cockpit scale, offset x, offset y (canvas px), power
  cock2: vec4f,  // cockpit w, h; shake x, y
  misc: vec4f,   // canopy clear (0 fogged, 1 clear); bloom; wet; ambient warm
};
@group(0) @binding(0) var<uniform> c: C;
@group(0) @binding(1) var smp: sampler;
@group(0) @binding(2) var world: texture_2d<f32>;
@group(0) @binding(3) var bloom: texture_2d<f32>;
@group(0) @binding(4) var cockpit: texture_2d<f32>;

// Rain on the glass: drops that slide down in columns leaving beads, and still
// drops that come and go. xy bends the view behind them (in canvas px), z is
// how much of the pixel is water.
fn glassRain(p: vec2f, t: f32) -> vec3f {
  var off = vec2f(0.0);
  var m = 0.0;
  for (var k = 0; k < 2; k++) {
    let s = 1.0 + f32(k) * 0.65;
    let grid = vec2f(14.0, 2.2) * s;
    var st = p * grid;
    let col = floor(st.x);
    let sp = 0.25 + 0.5 * h11(col * 3.1 + s);
    st.y += t * sp * grid.y * 0.18 + h11(col * 7.31 + s) * 5.0;
    let id = floor(st);
    let n = h21(id + vec2f(s * 13.0, 0.0));
    let f = fract(st) - 0.5;
    let wig = sin(st.y * 6.0 + n * 20.0) * 0.08;
    let ce = vec2f((n - 0.5) * 0.5 + wig, -0.15);
    let e = (f - ce) / grid;
    let r = (0.010 + 0.007 * n) / s;
    let d = length(e * vec2f(1.0, 0.8));
    let exists = step(0.45, n);
    let drop = smoothstep(r, r * 0.35, d) * exists;
    let ty = f.y - ce.y;
    let bead = fract(f.y * 7.0) - 0.5;
    let be = vec2f((f.x - ce.x) / grid.x, bead / (grid.y * 7.0));
    let trail = smoothstep(r * 0.4, r * 0.1, length(be)) * step(0.0, ty) * (1.0 - smoothstep(0.0, 0.6, ty)) * exists;
    off += e * drop * 2.2 + be * trail * 1.5;
    m = max(m, max(drop, trail * 0.8));
  }
  let g = 46.0;
  let id = floor(p * g);
  let n = h21(id + 71.0);
  let ce = (h22(id) - 0.5) * 0.7;
  let f = fract(p * g) - 0.5 - ce;
  let life = 0.5 + 0.5 * sin(t * (0.3 + n) + n * 6.283);
  let r = (0.18 + 0.2 * n) * life;
  let dm = smoothstep(r, r * 0.4, length(f)) * step(0.35, n);
  off += f / g * dm * 2.0;
  m = max(m, dm * 0.7);
  return vec3f(off, m);
}

@fragment
fn fs(@builtin(position) frag: vec4f) -> @location(0) vec4f {
  let res = c.res.xy;
  let t = c.res.z;
  let fl = c.res.w;
  let power = c.cock.w;
  let uv = frag.xy / res;
  // glass coordinates: y up, in screen heights, so drops keep their shape
  let gp = vec2f(frag.x, res.y - frag.y) / res.y;
  let wet = glassRain(gp, t) * vec3f(1.0, 1.0, c.misc.z);
  let bend = vec2f(wet.x, -wet.y) * res.y * 0.9 * c.misc.z;

  // chromatic fringe toward the edges
  let ca = (uv - 0.5) * 2.5;
  var out = vec3f(
    textureSampleLevel(world, smp, (frag.xy + bend + ca) / res, 0.0).r,
    textureSampleLevel(world, smp, (frag.xy + bend) / res, 0.0).g,
    textureSampleLevel(world, smp, (frag.xy + bend - ca) / res, 0.0).b);
  out += textureSampleLevel(bloom, smp, (frag.xy + bend) / res, 0.0).rgb * c.misc.y;
  out *= 1.0 - wet.z * 0.1;
  out += wet.z * (vec3f(0.05, 0.06, 0.08) + fl * 0.25);

  // fogged canopy on power up, clearing from the bottom
  let fogN = vnoise(frag.xy / res.y * 9.0) * 0.25;
  let clear = smoothstep(c.misc.x * 1.3 - 0.15, c.misc.x * 1.3 + 0.05, 1.0 - uv.y + fogN);
  out = mix(out, vec3f(0.035, 0.04, 0.05) + out * 0.15, clear);

  // the cockpit, over everything
  let cp = (frag.xy - c.cock.yz - c.cock2.zw) / c.cock.x;
  let cuv = cp / c.cock2.xy;
  let ck = textureSampleLevel(cockpit, smp, clamp(cuv, vec2f(0.0), vec2f(1.0)), 0.0);
  let inside = step(0.0, cuv.x) * step(cuv.x, 1.0) * step(0.0, cuv.y) * step(cuv.y, 1.0);
  var kc = ck.rgb * (0.2 + 0.72 * power);
  // lit by what's outside: the city's orange and the flashes
  kc += ck.rgb * (c.misc.w * vec3f(0.08, 0.04, 0.02) + fl * COOL * 1.5);
  kc += fl * 0.03 * COOL * ck.a;
  let a = ck.a * inside;
  var col = mix(out, kc, a);

  // the plates are already graded: leave the range below 0.8 alone and only
  // roll off what the flashes and glows push over it
  col = max(col, vec3f(0.0));
  let over = max(col - 0.8, vec3f(0.0));
  col = min(col, vec3f(0.8)) + 0.2 * (1.0 - exp(-over / 0.2));
  let v = (uv - 0.5) * vec2f(res.x / res.y, 1.0);
  col *= 1.0 - 0.45 * dot(v, v);
  col *= 0.97 + 0.03 * sin(frag.y * 3.14159);
  col += (h21(frag.xy + fract(t * 7.0) * 100.0) - 0.5) * 0.035;
  return vec4f(clamp(col, vec3f(0.0), vec3f(1.0)), 1.0);
}
`
