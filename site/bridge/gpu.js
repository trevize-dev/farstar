// The WebGPU renderer: four passes (see shaders.js) and the textures they read.
//
// createGpu(canvas) resolves to null when WebGPU is missing or a shader does not
// compile, and the page falls back to Canvas 2D (flat.js).

import { WORLD, BRIGHT, BLUR, COMPOSITE } from './shaders.js'

export async function createGpu(canvas) {
  if (!navigator.gpu) return null
  const adapter = await navigator.gpu.requestAdapter({ powerPreference: 'high-performance' })
  if (!adapter) return null
  const device = await adapter.requestDevice()
  const format = navigator.gpu.getPreferredCanvasFormat()

  const modules = {}
  for (const [name, code] of Object.entries({ WORLD, BRIGHT, BLUR, COMPOSITE })) {
    modules[name] = device.createShaderModule({ code, label: name })
    const info = await modules[name].getCompilationInfo()
    const errors = info.messages.filter(m => m.type === 'error')
    if (errors.length) {
      console.error(`bridge: ${name} shader\n` + errors.map(m => `${m.lineNum}:${m.linePos} ${m.message}`).join('\n'))
      return null
    }
  }
  // take the canvas only once the shaders are good, so Canvas 2D can still have it
  const ctx = canvas.getContext('webgpu')
  ctx.configure({ device, format, alphaMode: 'opaque' })

  const HDR = 'rgba16float'
  const pipe = (module, target) => device.createRenderPipeline({
    layout: 'auto',
    vertex: { module, entryPoint: 'vs' },
    fragment: { module, entryPoint: 'fs', targets: [{ format: target }] },
    primitive: { topology: 'triangle-list' },
  })
  const P = {
    world: pipe(modules.WORLD, HDR),
    bright: pipe(modules.BRIGHT, HDR),
    blur: pipe(modules.BLUR, HDR),
    composite: pipe(modules.COMPOSITE, format),
  }
  const smp = device.createSampler({ magFilter: 'linear', minFilter: 'linear', addressModeU: 'clamp-to-edge', addressModeV: 'clamp-to-edge' })
  const ubuf = size => device.createBuffer({ size, usage: GPUBufferUsage.UNIFORM | GPUBufferUsage.COPY_DST })
  const worldU = ubuf(12 * 16)
  const compU = ubuf(4 * 16)
  const blurH = ubuf(16)
  const blurV = ubuf(16)
  device.queue.writeBuffer(blurH, 0, new Float32Array([1, 0, 0, 0]))
  device.queue.writeBuffer(blurV, 0, new Float32Array([0, 1, 0, 0]))

  // pictures: a 1x1 stand-in until each one has loaded
  const blank = device.createTexture({ size: [1, 1], format: 'rgba8unorm', usage: GPUTextureUsage.TEXTURE_BINDING | GPUTextureUsage.COPY_DST })
  device.queue.writeTexture({ texture: blank }, new Uint8Array([8, 6, 5, 0]), { bytesPerRow: 4 }, [1, 1])
  const tex = new Map()
  function upload(name, bitmap) {
    const t = device.createTexture({
      size: [bitmap.width, bitmap.height],
      format: 'rgba8unorm',
      usage: GPUTextureUsage.TEXTURE_BINDING | GPUTextureUsage.COPY_DST | GPUTextureUsage.RENDER_ATTACHMENT,
    })
    device.queue.copyExternalImageToTexture({ source: bitmap }, { texture: t, premultipliedAlpha: false }, [bitmap.width, bitmap.height])
    tex.get(name)?.destroy?.()
    tex.set(name, t)
    groups = null
  }
  const view = name => (tex.get(name) || blank).createView()

  let targets = null
  let groups = null
  let groupKey = ''
  function ensureTargets(w, h) {
    if (targets && targets.w === w && targets.h === h) return
    for (const t of Object.values(targets || {})) t.destroy?.()
    const make = (tw, th) => device.createTexture({ size: [tw, th], format: HDR, usage: GPUTextureUsage.RENDER_ATTACHMENT | GPUTextureUsage.TEXTURE_BINDING })
    const qw = Math.max(1, Math.floor(w / 4))
    const qh = Math.max(1, Math.floor(h / 4))
    targets = { w, h, world: make(w, h), bloomA: make(qw, qh), bloomB: make(qw, qh) }
    groups = null
  }

  function bindGroups(plates) {
    const key = plates.join('|')
    if (groups && groupKey === key) return groups
    groupKey = key
    const g = (pipeline, entries) => device.createBindGroup({ layout: pipeline.getBindGroupLayout(0), entries: entries.map((resource, binding) => ({ binding, resource })) })
    groups = {
      world: g(P.world, [{ buffer: worldU }, smp, view(plates[0]), view(plates[1]), view('near-tower-a'), view('near-tower-b'), view('near-traffic')]),
      bright: g(P.bright, [smp, targets.world.createView()]),
      blurH: g(P.blur, [{ buffer: blurH }, smp, targets.bloomA.createView()]),
      blurV: g(P.blur, [{ buffer: blurV }, smp, targets.bloomB.createView()]),
      composite: g(P.composite, [{ buffer: compU }, smp, targets.world.createView(), targets.bloomA.createView(), view('cockpit')]),
    }
    return groups
  }

  function pass(enc, pipeline, group, target) {
    const p = enc.beginRenderPass({ colorAttachments: [{ view: target, loadOp: 'clear', storeOp: 'store', clearValue: { r: 0, g: 0, b: 0, a: 1 } }] })
    p.setPipeline(pipeline)
    p.setBindGroup(0, group)
    p.draw(3)
    p.end()
  }

  let lost = false
  device.lost.then(info => { lost = true; console.warn('bridge: GPU lost', info?.message) })

  return {
    kind: 'webgpu',
    get lost() { return lost },
    upload,
    // frame: { plates: [nameA, nameB], world: Float32Array(48), composite: Float32Array(16) }
    draw(w, h, frame) {
      ensureTargets(w, h)
      const gs = bindGroups(frame.plates)
      device.queue.writeBuffer(worldU, 0, frame.world)
      device.queue.writeBuffer(compU, 0, frame.composite)
      const enc = device.createCommandEncoder()
      pass(enc, P.world, gs.world, targets.world.createView())
      pass(enc, P.bright, gs.bright, targets.bloomA.createView())
      pass(enc, P.blur, gs.blurH, targets.bloomB.createView())
      pass(enc, P.blur, gs.blurV, targets.bloomA.createView())
      pass(enc, P.composite, gs.composite, ctx.getCurrentTexture().createView())
      device.queue.submit([enc.finish()])
    },
  }
}
