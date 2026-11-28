// Sound, all synthesised: an engine drone that follows the throttle, a slow pad
// that opens up as the acts climb, and the small noises of guns, kills and keys.
// No samples and no voice yet; the ship computer speaks in captions for now.

export function createAudio() {
  let ctx = null, master = null, on = true
  let drone = null, pad = null, pulse = null
  let lastLaser = 0, lastBoom = 0, noiseBuf = null

  function noise() {
    const src = ctx.createBufferSource()
    src.buffer = noiseBuf
    src.loop = true
    return src
  }
  function env(gain, t, peak, attack, release) {
    gain.gain.cancelScheduledValues(t)
    gain.gain.setValueAtTime(0.0001, t)
    gain.gain.exponentialRampToValueAtTime(peak, t + attack)
    gain.gain.exponentialRampToValueAtTime(0.0001, t + attack + release)
  }
  // a one-shot voice into the master, panned
  function shot(pan = 0) {
    const g = ctx.createGain(), p = ctx.createStereoPanner()
    p.pan.value = pan
    g.connect(p).connect(master)
    return g
  }

  return {
    get ready() { return !!ctx },
    start() {
      if (ctx) return
      ctx = new (window.AudioContext || window.webkitAudioContext)()
      master = ctx.createGain()
      master.gain.value = 0.9
      const comp = ctx.createDynamicsCompressor()
      master.connect(comp).connect(ctx.destination)
      noiseBuf = ctx.createBuffer(1, ctx.sampleRate * 2, ctx.sampleRate)
      const d = noiseBuf.getChannelData(0)
      for (let i = 0; i < d.length; i++) d[i] = Math.random() * 2 - 1

      // engine: two detuned saws under a low-pass, plus wind
      const eg = ctx.createGain(); eg.gain.value = 0
      const ef = ctx.createBiquadFilter(); ef.type = 'lowpass'; ef.frequency.value = 120
      const o1 = ctx.createOscillator(), o2 = ctx.createOscillator()
      o1.type = o2.type = 'sawtooth'; o1.frequency.value = 46; o2.frequency.value = 46.7
      const wind = noise(), wf = ctx.createBiquadFilter(), wg = ctx.createGain()
      wf.type = 'bandpass'; wf.frequency.value = 500; wf.Q.value = 0.6; wg.gain.value = 0
      o1.connect(ef); o2.connect(ef); ef.connect(eg).connect(master)
      wind.connect(wf).connect(wg).connect(master)
      o1.start(); o2.start(); wind.start()
      drone = { eg, ef, o1, o2, wg, wf }

      // pad: a wide minor chord through a slow filter and a long echo
      const pg = ctx.createGain(); pg.gain.value = 0
      const pf = ctx.createBiquadFilter(); pf.type = 'lowpass'; pf.frequency.value = 420; pf.Q.value = 0.7
      const delay = ctx.createDelay(1.5), fb = ctx.createGain()
      delay.delayTime.value = 0.62; fb.gain.value = 0.42
      for (const f of [73.42, 110, 146.83, 174.61, 220, 329.63]) {
        for (const det of [-5, 6]) {
          const o = ctx.createOscillator()
          o.type = 'sawtooth'; o.frequency.value = f; o.detune.value = det
          o.connect(pf); o.start()
        }
      }
      pf.connect(pg); pg.connect(master); pg.connect(delay); delay.connect(fb).connect(delay); delay.connect(master)
      pad = { pg, pf }

      // pulse: an eighth-note bass that only comes in when there is a fight
      const bg = ctx.createGain(); bg.gain.value = 0
      const bf = ctx.createBiquadFilter(); bf.type = 'lowpass'; bf.frequency.value = 300; bf.Q.value = 6
      const bo = ctx.createOscillator(); bo.type = 'square'; bo.frequency.value = 36.71
      bo.connect(bf).connect(bg).connect(master); bo.start()
      pulse = { bg, bf, level: 0, next: 0, step: 0 }
    },
    toggle() { on = !on; if (master) master.gain.setTargetAtTime(on ? 0.9 : 0, ctx.currentTime, 0.05); return on },

    // called every frame: throttle 0..1, intensity 0 (drift) .. 1 (broadside)
    update(throttle, intensity) {
      if (!ctx) return
      const t = ctx.currentTime
      drone.eg.gain.setTargetAtTime(0.05 + 0.16 * throttle, t, 0.15)
      drone.ef.frequency.setTargetAtTime(70 + 420 * throttle, t, 0.2)
      drone.o1.frequency.setTargetAtTime(38 + 30 * throttle, t, 0.3)
      drone.o2.frequency.setTargetAtTime(38.6 + 30.4 * throttle, t, 0.3)
      drone.wg.gain.setTargetAtTime(0.012 + 0.07 * throttle, t, 0.3)
      drone.wf.frequency.setTargetAtTime(300 + 900 * throttle, t, 0.3)
      pad.pg.gain.setTargetAtTime(0.028 + 0.02 * intensity, t, 1.5)
      pad.pf.frequency.setTargetAtTime(380 + 1500 * intensity, t, 1.2)
      pulse.level += (intensity - pulse.level) * 0.02
      // schedule the bass a little ahead of time
      while (pulse.next < t + 0.12) {
        if (pulse.next < t) pulse.next = t
        const lv = Math.max(0, pulse.level - 0.25) * 0.2
        if (lv > 0.002) {
          const acc = pulse.step % 4 === 0 ? 1 : 0.6
          pulse.bg.gain.setValueAtTime(lv * acc, pulse.next)
          pulse.bg.gain.exponentialRampToValueAtTime(0.0001, pulse.next + 0.16)
          pulse.bf.frequency.setValueAtTime(220 + 900 * pulse.level * acc, pulse.next)
          pulse.bf.frequency.exponentialRampToValueAtTime(120, pulse.next + 0.15)
        }
        pulse.step++
        pulse.next += 0.23
      }
    },

    laser(own, pan = 0) {
      if (!ctx) return
      const t = ctx.currentTime
      if (t - lastLaser < (own ? 0.05 : 0.035)) return
      lastLaser = t
      const g = shot(pan), o = ctx.createOscillator()
      o.type = own ? 'sawtooth' : 'square'
      const f = own ? 720 : 1100 + Math.random() * 500
      o.frequency.setValueAtTime(f, t)
      o.frequency.exponentialRampToValueAtTime(f * 0.22, t + 0.11)
      env(g, t, own ? 0.075 : 0.018, 0.004, 0.11)
      o.connect(g); o.start(t); o.stop(t + 0.14)
    },
    boom(size = 1, pos, rig) {
      if (!ctx) return
      const t = ctx.currentTime
      if (t - lastBoom < 0.045) return
      lastBoom = t
      const pan = pos && rig ? Math.max(-1, Math.min(1, (pos.x - rig.pos.x) / 400)) : 0
      const g = shot(pan), n = noise(), f = ctx.createBiquadFilter()
      f.type = 'lowpass'
      f.frequency.setValueAtTime(1400, t)
      f.frequency.exponentialRampToValueAtTime(70, t + 0.5)
      env(g, t, 0.16 * Math.min(1.6, size), 0.006, 0.55)
      n.connect(f).connect(g); n.start(t); n.stop(t + 0.62)
    },
    // the reactor giving up
    powerdown() {
      if (!ctx) return
      const t = ctx.currentTime
      const g = shot(), o = ctx.createOscillator()
      o.type = 'sawtooth'
      o.frequency.setValueAtTime(240, t)
      o.frequency.exponentialRampToValueAtTime(22, t + 1.5)
      env(g, t, 0.2, 0.01, 1.6)
      o.connect(g); o.start(t); o.stop(t + 1.7)
    },
    whoosh(len = 2.2) {
      if (!ctx) return
      const t = ctx.currentTime
      const g = shot(), n = noise(), f = ctx.createBiquadFilter()
      f.type = 'bandpass'; f.Q.value = 1.2
      f.frequency.setValueAtTime(180, t)
      f.frequency.exponentialRampToValueAtTime(2400, t + len * 0.6)
      f.frequency.exponentialRampToValueAtTime(300, t + len)
      env(g, t, 0.22, len * 0.5, len * 0.5)
      n.connect(f).connect(g); n.start(t); n.stop(t + len + 0.1)
    },
    // a settler being made: a short rising chime
    chime(k = 0) {
      if (!ctx) return
      const t = ctx.currentTime
      const g = shot((k % 2 ? 1 : -1) * 0.4), o = ctx.createOscillator()
      o.type = 'sine'
      const f = 440 * Math.pow(2, ((k * 5) % 24) / 12)
      o.frequency.setValueAtTime(f, t)
      o.frequency.exponentialRampToValueAtTime(f * 1.5, t + 0.12)
      env(g, t, 0.05, 0.005, 0.2)
      o.connect(g); o.start(t); o.stop(t + 0.25)
    },
    tick() {
      if (!ctx) return
      const t = ctx.currentTime
      const g = shot(), o = ctx.createOscillator()
      o.type = 'square'; o.frequency.value = 1900 + Math.random() * 300
      env(g, t, 0.012, 0.001, 0.025)
      o.connect(g); o.start(t); o.stop(t + 0.04)
    },
    enter() {
      if (!ctx) return
      const t = ctx.currentTime
      const g = shot(), o = ctx.createOscillator()
      o.type = 'triangle'
      o.frequency.setValueAtTime(520, t)
      o.frequency.setValueAtTime(780, t + 0.07)
      env(g, t, 0.06, 0.004, 0.2)
      o.connect(g); o.start(t); o.stop(t + 0.25)
    },
    alarm() {
      if (!ctx) return
      const t = ctx.currentTime
      for (let i = 0; i < 3; i++) {
        const g = shot(), o = ctx.createOscillator()
        o.type = 'square'; o.frequency.value = 310
        env(g, t + i * 0.32, 0.05, 0.01, 0.18)
        o.connect(g); o.start(t + i * 0.32); o.stop(t + i * 0.32 + 0.22)
      }
    },
  }
}
