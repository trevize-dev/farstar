// Canvas 2D stand-in for browsers without WebGPU: the same plates, camera,
// fly-bys and cockpit, without the glass, bloom and smear.

export function createFlat(canvas, world) {
  const g = canvas.getContext('2d')
  const images = new Map()
  return {
    kind: 'canvas2d',
    lost: false,
    upload(name, bitmap) { images.set(name, bitmap) },
    draw(w, h, frame, extra) {
      const k = w / world.view.w
      const W = frame.world
      g.setTransform(1, 0, 0, 1, 0, 0)
      g.fillStyle = '#05070a'
      g.fillRect(0, 0, w, h)
      const plate = (name, o, alpha) => {
        const img = images.get(name)
        if (!img || alpha <= 0) return
        const [s, cx, cy, roll] = [W[o], W[o + 1], W[o + 2], W[o + 3]]
        g.globalAlpha = alpha
        g.setTransform(1, 0, 0, 1, 0, 0)
        g.translate(W[18], W[19])
        g.rotate(roll)
        g.scale(s, s)
        g.translate(-cx, -cy)
        g.drawImage(img, 0, 0)
      }
      const fade = W[14]
      plate(frame.plates[0], 4, 1)
      if (fade > 0) plate(frame.plates[1], 8, fade)
      g.globalAlpha = 1
      g.setTransform(1, 0, 0, 1, 0, 0)
      const layer = (name, x, y, lh, a, mirror = 1) => {
        const img = images.get(name)
        if (!img || a <= 0) return
        const lw = lh * img.width / img.height
        g.globalAlpha = a
        g.save()
        g.translate(x, y)
        g.scale(mirror, 1)
        g.drawImage(img, -lw / 2, -lh / 2, lw, lh)
        g.restore()
        g.globalAlpha = 1
      }
      if (W[47] > 0) layer('near-traffic', W[44], W[45], W[46] * 0.42, W[47])
      if (W[39] > 0) layer(W[40] < 0.5 ? 'near-tower-a' : 'near-tower-b', W[36], W[37], W[38], W[39], W[41])
      // haze, flash
      if (W[35] > 0) { g.fillStyle = `rgba(56,28,15,${W[35]})`; g.fillRect(0, 0, w, h) }
      const flash = W[3]
      if (flash > 0.01) {
        g.globalCompositeOperation = 'lighter'
        g.fillStyle = `rgba(120,140,200,${Math.min(0.6, flash * 0.5)})`
        g.fillRect(0, 0, w, h)
        g.globalCompositeOperation = 'source-over'
      }
      // rain
      g.strokeStyle = 'rgba(170,185,210,0.22)'
      g.lineWidth = 1
      g.beginPath()
      const t = W[2]
      for (let i = 0; i < 120; i++) {
        const x = (i * 97.3 + t * 140 * (1 + (i % 3))) % (w + 100) - 50
        const y = (i * 53.7 + t * 900 * (1 + (i % 2) * 0.4)) % h
        g.moveTo(x, y)
        g.lineTo(x - 4, y + 22)
      }
      g.stroke()
      // the sandbox in flight
      if (W[26] > 0) { g.fillStyle = 'rgba(60,235,255,0.8)'; g.beginPath(); g.arc(W[24], W[25], 6 * k, 0, 7); g.fill() }
      // the cockpit
      const ck = images.get('cockpit')
      const C = frame.composite
      if (ck) {
        g.setTransform(1, 0, 0, 1, 0, 0)
        g.drawImage(ck, C[5] + C[10], C[6] + C[11], ck.width * C[4], ck.height * C[4])
        const dark = 1 - (0.3 + 0.7 * C[7])
        if (dark > 0.01) { g.fillStyle = `rgba(0,0,0,${dark})`; g.fillRect(0, 0, w, h) }
      }
      if (extra.clear < 1) { g.fillStyle = `rgba(8,9,12,${1 - extra.clear})`; g.fillRect(0, 0, w, h) }
    },
  }
}
