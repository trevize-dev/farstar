// Every sound on the bridge is synthesised here with Web Audio: no files.
//
// - The score: slow minor-key pads on detuned saws through a breathing
//   low-pass filter and a long hall, with sparse bell notes over the top.
// - The weather: rain on the hull (filtered noise), drops on the glass,
//   and thunder that rolls in a moment after each flash.
// - The ship: an engine hum, console blips, typing ticks, and set pieces
//   for power up, launch, docking and the jump.

const midi = n => 440 * 2 ** ((n - 69) / 12)

// Dm9, Bbmaj7, Gm9, A7sus4, as MIDI notes (low to high).
const CHORDS = [
  [38, 50, 53, 57, 60, 64],
  [34, 50, 53, 57, 62, 65],
  [31, 50, 53, 58, 62, 69],
  [33, 52, 55, 57, 62, 64],
]
const SCALE = [62, 64, 65, 67, 69, 72, 74, 76, 77, 81] // D minor, upper register
const CHORD_SECONDS = 9

export function createAudio() {
  let ctx = null
  let master, music, sfx, ambience, hall, delay
  let enabled = true
  let schedTimer = 0
  let nextChord = 0
  let chordIndex = 0
  let nextBell = 0
  let dropTimer = 0

  function noiseBuffer(seconds, brown = false) {
    const len = Math.floor(ctx.sampleRate * seconds)
    const buf = ctx.createBuffer(2, len, ctx.sampleRate)
    for (let ch = 0; ch < 2; ch++) {
      const d = buf.getChannelData(ch)
      let last = 0
      for (let i = 0; i < len; i++) {
        const w = Math.random() * 2 - 1
        if (brown) {
          last = (last + 0.02 * w) / 1.02
          d[i] = last * 3.5
        } else d[i] = w
      }
    }
    return buf
  }

  function impulse(seconds, decay) {
    const len = Math.floor(ctx.sampleRate * seconds)
    const buf = ctx.createBuffer(2, len, ctx.sampleRate)
    for (let ch = 0; ch < 2; ch++) {
      const d = buf.getChannelData(ch)
      for (let i = 0; i < len; i++) d[i] = (Math.random() * 2 - 1) * (1 - i / len) ** decay
    }
    return buf
  }

  function init() {
    const AC = window.AudioContext || window.webkitAudioContext
    if (!AC) return false
    ctx = new AC()
    master = ctx.createGain()
    master.gain.value = 0
    const comp = ctx.createDynamicsCompressor()
    comp.threshold.value = -14
    comp.ratio.value = 3
    master.connect(comp).connect(ctx.destination)

    hall = ctx.createConvolver()
    hall.buffer = impulse(5.5, 2.6)
    const hallOut = ctx.createGain()
    hallOut.gain.value = 0.55
    hall.connect(hallOut).connect(master)

    delay = ctx.createDelay(2)
    delay.delayTime.value = 0.42
    const fb = ctx.createGain()
    fb.gain.value = 0.38
    const dl = ctx.createBiquadFilter()
    dl.type = 'lowpass'
    dl.frequency.value = 2400
    delay.connect(dl).connect(fb).connect(delay)
    dl.connect(hall)
    dl.connect(master)

    music = bus(0.32, 0.7)
    sfx = bus(0.5, 0.25)
    ambience = bus(0.6, 0.1)
    return true
  }

  function bus(level, wet) {
    const g = ctx.createGain()
    g.gain.value = level
    g.connect(master)
    const send = ctx.createGain()
    send.gain.value = wet
    g.connect(send).connect(hall)
    return g
  }

  // --- the score ---------------------------------------------------------

  function padVoice(freq, at, dur, level) {
    const out = ctx.createGain()
    const f = ctx.createBiquadFilter()
    f.type = 'lowpass'
    f.Q.value = 2.5
    f.frequency.setValueAtTime(260, at)
    f.frequency.linearRampToValueAtTime(900 + Math.random() * 900, at + dur * 0.45)
    f.frequency.linearRampToValueAtTime(320, at + dur + 3)
    out.gain.setValueAtTime(0, at)
    out.gain.linearRampToValueAtTime(level, at + 2.8)
    out.gain.setValueAtTime(level, at + dur - 0.5)
    out.gain.linearRampToValueAtTime(0, at + dur + 3.5)
    f.connect(out).connect(music)
    const oscs = [-8, 7].map(cents => {
      const o = ctx.createOscillator()
      o.type = 'sawtooth'
      o.frequency.value = freq
      o.detune.value = cents + (Math.random() - 0.5) * 4
      o.connect(f)
      return o
    })
    // a slow vibrato, like a held key on an old polysynth
    const lfo = ctx.createOscillator()
    const lg = ctx.createGain()
    lfo.frequency.value = 4.6 + Math.random()
    lg.gain.setValueAtTime(0, at)
    lg.gain.linearRampToValueAtTime(5, at + 4)
    lfo.connect(lg)
    oscs.forEach(o => lg.connect(o.detune))
    for (const o of [...oscs, lfo]) {
      o.start(at)
      o.stop(at + dur + 4)
    }
  }

  function sub(freq, at, dur) {
    const o = ctx.createOscillator()
    const g = ctx.createGain()
    o.type = 'sine'
    o.frequency.value = freq
    g.gain.setValueAtTime(0, at)
    g.gain.linearRampToValueAtTime(0.22, at + 3)
    g.gain.linearRampToValueAtTime(0, at + dur + 3)
    o.connect(g).connect(music)
    o.start(at)
    o.stop(at + dur + 3.2)
  }

  function bell(freq, at, level = 0.07) {
    // two-operator FM: a glassy strike with a long tail
    const car = ctx.createOscillator()
    const mod = ctx.createOscillator()
    const mg = ctx.createGain()
    const g = ctx.createGain()
    car.frequency.value = freq
    mod.frequency.value = freq * 3.5
    mg.gain.setValueAtTime(freq * 2.2, at)
    mg.gain.exponentialRampToValueAtTime(freq * 0.05, at + 2.5)
    g.gain.setValueAtTime(0, at)
    g.gain.linearRampToValueAtTime(level, at + 0.01)
    g.gain.exponentialRampToValueAtTime(0.0001, at + 4.5)
    mod.connect(mg).connect(car.frequency)
    car.connect(g)
    g.connect(music)
    g.connect(delay)
    car.start(at)
    mod.start(at)
    car.stop(at + 4.6)
    mod.stop(at + 4.6)
  }

  function schedule() {
    const now = ctx.currentTime
    while (nextChord < now + 1.5) {
      const chord = CHORDS[chordIndex % CHORDS.length]
      sub(midi(chord[0]), nextChord, CHORD_SECONDS)
      chord.slice(1).forEach((n, i) => padVoice(midi(n), nextChord + i * 0.05, CHORD_SECONDS, 0.05))
      chordIndex++
      nextChord += CHORD_SECONDS
    }
    while (nextBell < now + 1.5) {
      if (Math.random() < 0.55) {
        const n = SCALE[Math.floor(Math.random() * SCALE.length)]
        bell(midi(n), nextBell, 0.035 + Math.random() * 0.035)
      }
      nextBell += [1.5, 2.25, 3, 4.5][Math.floor(Math.random() * 4)]
    }
  }

  // --- weather and ship --------------------------------------------------

  function startAmbience() {
    const rain = ctx.createBufferSource()
    rain.buffer = noiseBuffer(4)
    rain.loop = true
    const hp = ctx.createBiquadFilter()
    hp.type = 'highpass'
    hp.frequency.value = 500
    const lp = ctx.createBiquadFilter()
    lp.type = 'lowpass'
    lp.frequency.value = 5200
    const rg = ctx.createGain()
    rg.gain.value = 0.11
    rain.connect(hp).connect(lp).connect(rg).connect(ambience)
    rain.start()

    const rumble = ctx.createBufferSource()
    rumble.buffer = noiseBuffer(6, true)
    rumble.loop = true
    const rl = ctx.createBiquadFilter()
    rl.type = 'lowpass'
    rl.frequency.value = 140
    const rug = ctx.createGain()
    rug.gain.value = 0.35
    rumble.connect(rl).connect(rug).connect(ambience)
    rumble.start()

    // engine hum, beating slowly
    for (const [f, lvl] of [[46, 0.05], [46.4, 0.04], [92.5, 0.015]]) {
      const o = ctx.createOscillator()
      const g = ctx.createGain()
      o.frequency.value = f
      g.gain.value = lvl
      o.connect(g).connect(ambience)
      o.start()
    }
    dropTimer = setInterval(glassDrop, 140)
  }

  function glassDrop() {
    if (!ctx || Math.random() > 0.55) return
    const at = ctx.currentTime + Math.random() * 0.1
    const src = ctx.createBufferSource()
    src.buffer = dropBuf
    const f = ctx.createBiquadFilter()
    f.type = 'bandpass'
    f.frequency.value = 1800 + Math.random() * 3500
    f.Q.value = 6
    const g = ctx.createGain()
    g.gain.setValueAtTime(0.06 + Math.random() * 0.1, at)
    g.gain.exponentialRampToValueAtTime(0.0001, at + 0.05)
    const pan = ctx.createStereoPanner()
    pan.pan.value = Math.random() * 2 - 1
    src.connect(f).connect(g).connect(pan).connect(ambience)
    src.start(at)
    src.stop(at + 0.06)
  }
  let dropBuf = null

  let thunderBuf = null
  function thunder(distance) {
    if (!ctx) return
    const at = ctx.currentTime + 0.25 + distance * 2.2
    const src = ctx.createBufferSource()
    src.buffer = thunderBuf
    const f = ctx.createBiquadFilter()
    f.type = 'lowpass'
    f.frequency.setValueAtTime(distance < 0.35 ? 2400 : 900, at)
    f.frequency.exponentialRampToValueAtTime(110, at + 4)
    const g = ctx.createGain()
    const peak = 0.9 * (1.2 - distance)
    g.gain.setValueAtTime(0, at)
    g.gain.linearRampToValueAtTime(peak, at + 0.06 + distance * 0.4)
    // it rolls: a few swells as it decays
    for (let i = 1; i < 5; i++) {
      const tt = at + 0.4 + i * (0.5 + Math.random() * 0.6)
      g.gain.linearRampToValueAtTime(peak * (0.9 - i * 0.17) * (0.6 + Math.random() * 0.4), tt)
    }
    g.gain.exponentialRampToValueAtTime(0.0001, at + 7)
    src.connect(f).connect(g).connect(ambience)
    src.start(at, Math.random() * 2)
    src.stop(at + 7.2)
  }

  function tone({ type = 'sine', from, to = from, dur = 0.12, level = 0.08, bus: b = sfx, at = 0, attack = 0.005 }) {
    if (!ctx || !enabled) return
    const t0 = ctx.currentTime + at
    const o = ctx.createOscillator()
    const g = ctx.createGain()
    o.type = type
    o.frequency.setValueAtTime(from, t0)
    o.frequency.exponentialRampToValueAtTime(to, t0 + dur)
    g.gain.setValueAtTime(0, t0)
    g.gain.linearRampToValueAtTime(level, t0 + attack)
    g.gain.exponentialRampToValueAtTime(0.0001, t0 + dur)
    o.connect(g).connect(b)
    o.start(t0)
    o.stop(t0 + dur + 0.02)
  }

  function sweep({ from, to, dur, level, q = 4, bufType = 'white', at = 0 }) {
    if (!ctx || !enabled) return
    const t0 = ctx.currentTime + at
    const src = ctx.createBufferSource()
    src.buffer = bufType === 'brown' ? thunderBuf : whiteBuf
    const f = ctx.createBiquadFilter()
    f.type = 'bandpass'
    f.Q.value = q
    f.frequency.setValueAtTime(from, t0)
    f.frequency.exponentialRampToValueAtTime(to, t0 + dur)
    const g = ctx.createGain()
    g.gain.setValueAtTime(0, t0)
    g.gain.linearRampToValueAtTime(level, t0 + dur * 0.7)
    g.gain.exponentialRampToValueAtTime(0.0001, t0 + dur * 1.15)
    src.connect(f).connect(g).connect(sfx)
    src.start(t0)
    src.stop(t0 + dur * 1.2)
  }
  let whiteBuf = null

  // --- the ship computer's voice -----------------------------------------
  // Pre-rendered lines (voice/*.mp3), played through a small cockpit speaker:
  // band-limited, a touch of drive, a little of the hall. The score ducks under it.
  const voices = new Map()
  let voiceBus = null
  let voiceSrc = null
  let voiceOn = true
  function voiceChain() {
    voiceBus = ctx.createGain()
    voiceBus.gain.value = 1.15
    const hp = ctx.createBiquadFilter()
    hp.type = 'highpass'
    hp.frequency.value = 180
    const pk = ctx.createBiquadFilter()
    pk.type = 'peaking'
    pk.frequency.value = 2600
    pk.gain.value = 4
    pk.Q.value = 0.8
    const lp = ctx.createBiquadFilter()
    lp.type = 'lowpass'
    lp.frequency.value = 7000
    const drive = ctx.createWaveShaper()
    const curve = new Float32Array(1024)
    for (let i = 0; i < 1024; i++) { const x = i / 511.5 - 1; curve[i] = Math.tanh(x * 1.6) / Math.tanh(1.6) }
    drive.curve = curve
    voiceBus.connect(hp).connect(pk).connect(drive).connect(lp).connect(master)
    const send = ctx.createGain()
    send.gain.value = 0.12
    lp.connect(send).connect(hall)
  }
  async function loadVoice(id) {
    if (!voices.has(id)) {
      voices.set(id, fetch(new URL(`./voice/${id}.mp3`, import.meta.url))
        .then(r => (r.ok ? r.arrayBuffer() : Promise.reject(new Error(`voice ${id}: ${r.status}`))))
        .then(b => ctx.decodeAudioData(b))
        .catch(err => { console.warn(err); return null }))
    }
    return voices.get(id)
  }
  function duck(on) {
    const t = ctx.currentTime
    music.gain.cancelScheduledValues(t)
    music.gain.setTargetAtTime(on ? 0.16 : 0.32, t, on ? 0.15 : 0.8)
  }

  // --- flight ----------------------------------------------------------------
  function roar(seconds) {
    if (!ctx || !enabled) return
    const t0 = ctx.currentTime
    const src = ctx.createBufferSource()
    src.buffer = thunderBuf
    const f = ctx.createBiquadFilter()
    f.type = 'lowpass'
    f.Q.value = 3
    f.frequency.setValueAtTime(160, t0)
    f.frequency.exponentialRampToValueAtTime(1400, t0 + seconds * 0.5)
    f.frequency.exponentialRampToValueAtTime(220, t0 + seconds)
    const g = ctx.createGain()
    g.gain.setValueAtTime(0, t0)
    g.gain.linearRampToValueAtTime(0.9, t0 + seconds * 0.45)
    g.gain.linearRampToValueAtTime(0, t0 + seconds * 1.05)
    src.connect(f).connect(g).connect(sfx)
    src.start(t0, Math.random() * 2)
    src.stop(t0 + seconds * 1.1)
    tone({ type: 'sawtooth', from: 48, to: 96, dur: seconds * 0.5, level: 0.07, attack: seconds * 0.3 })
    tone({ type: 'sawtooth', from: 96, to: 52, dur: seconds * 0.55, level: 0.06, attack: 0.05, at: seconds * 0.5 })
  }
  function whoosh(at, pan) {
    if (!ctx || !enabled) return
    const t0 = ctx.currentTime + at
    const src = ctx.createBufferSource()
    src.buffer = whiteBuf
    const f = ctx.createBiquadFilter()
    f.type = 'bandpass'
    f.Q.value = 1.4
    f.frequency.setValueAtTime(400, t0)
    f.frequency.exponentialRampToValueAtTime(2600, t0 + 0.55)
    f.frequency.exponentialRampToValueAtTime(300, t0 + 1.1)
    const g = ctx.createGain()
    g.gain.setValueAtTime(0, t0)
    g.gain.linearRampToValueAtTime(0.5, t0 + 0.5)
    g.gain.exponentialRampToValueAtTime(0.0001, t0 + 1.2)
    const p = ctx.createStereoPanner()
    p.pan.setValueAtTime(pan * 0.2, t0)
    p.pan.linearRampToValueAtTime(pan, t0 + 0.9)
    src.connect(f).connect(g).connect(p).connect(sfx)
    src.start(t0, Math.random())
    src.stop(t0 + 1.3)
  }

  return {
    roar,
    whoosh,
    setVoice(on) { voiceOn = on; if (!on) voiceSrc?.stop() },
    preloadVoices(ids) { if (ctx) ids.forEach(loadVoice) },
    // Plays a line, cutting off any line still playing. Resolves to its length in seconds (0 when silent).
    async say(id) {
      if (!ctx || !voiceOn || !enabled) return 0
      const buf = await loadVoice(id)
      if (!buf) return 0
      try { voiceSrc?.stop() } catch { /* already stopped */ }
      const src = ctx.createBufferSource()
      src.buffer = buf
      src.connect(voiceBus)
      duck(true)
      src.onended = () => { if (voiceSrc === src) { voiceSrc = null; duck(false) } }
      src.start()
      voiceSrc = src
      return buf.duration
    },
    // Must be called from a user gesture.
    start() {
      if (ctx) return
      if (!init()) return
      dropBuf = noiseBuffer(0.06)
      whiteBuf = noiseBuffer(3)
      thunderBuf = noiseBuffer(9, true)
      startAmbience()
      voiceChain()
      nextChord = ctx.currentTime + 1.2
      nextBell = ctx.currentTime + 6
      schedTimer = setInterval(schedule, 400)
      schedule()
      master.gain.linearRampToValueAtTime(enabled ? 0.9 : 0, ctx.currentTime + 3)
    },
    get started() { return !!ctx },
    setEnabled(on) {
      enabled = on
      if (!ctx) return
      const t = ctx.currentTime
      master.gain.cancelScheduledValues(t)
      master.gain.setValueAtTime(master.gain.value, t)
      master.gain.linearRampToValueAtTime(on ? 0.9 : 0, t + 0.4)
      if (on) ctx.resume()
    },
    suspend(hidden) {
      if (!ctx) return
      if (hidden) ctx.suspend()
      else if (enabled) ctx.resume()
    },
    thunder,
    blip() { tone({ from: 1320, to: 1980, dur: 0.09, level: 0.05 }) },
    tick() { tone({ type: 'square', from: 2400, to: 1800, dur: 0.018, level: 0.012 }) },
    select() {
      tone({ from: 660, to: 660, dur: 0.12, level: 0.06 })
      tone({ from: 990, to: 990, dur: 0.18, level: 0.05, at: 0.08 })
    },
    deny() { tone({ type: 'square', from: 180, to: 120, dur: 0.25, level: 0.05 }) },
    powerUp() {
      tone({ type: 'sawtooth', from: 38, to: 220, dur: 2.6, level: 0.09, attack: 0.4 })
      tone({ from: 80, to: 1600, dur: 2.4, level: 0.03, attack: 1.0 })
      sweep({ from: 200, to: 3000, dur: 2.6, level: 0.12, q: 2 })
      for (let i = 0; i < 4; i++) tone({ from: 880 * (1 + i * 0.25), dur: 0.1, level: 0.03, at: 2.6 + i * 0.09 })
    },
    shutter() {
      sweep({ from: 300, to: 900, dur: 1.8, level: 0.1, q: 1.2, bufType: 'brown' })
      tone({ type: 'triangle', from: 60, to: 52, dur: 1.9, level: 0.05, attack: 0.3 })
    },
    dock() {
      tone({ type: 'square', from: 220, to: 220, dur: 0.06, level: 0.05 })
      tone({ type: 'square', from: 330, to: 330, dur: 0.06, level: 0.05, at: 0.12 })
      sweep({ from: 1200, to: 180, dur: 0.7, level: 0.12, q: 3, at: 0.2 })
      tone({ from: 70, to: 40, dur: 0.6, level: 0.2, at: 0.75 })
    },
    launch() {
      sweep({ from: 150, to: 4200, dur: 1.6, level: 0.22, q: 1.5 })
      tone({ type: 'sawtooth', from: 55, to: 30, dur: 2.2, level: 0.08, attack: 0.05 })
      tone({ from: 1760, to: 1760, dur: 0.6, level: 0.03, at: 2.2 })
      tone({ from: 2640, to: 2640, dur: 0.8, level: 0.03, at: 2.35 })
    },
    link() {
      for (let i = 0; i < 3; i++) tone({ from: 1046 * 2 ** (i * 4 / 12), dur: 0.5, level: 0.04, at: i * 0.11 })
    },
    jump() {
      sweep({ from: 80, to: 6000, dur: 3.2, level: 0.28, q: 1 })
      tone({ type: 'sawtooth', from: 40, to: 640, dur: 3.2, level: 0.08, attack: 1.5 })
      tone({ from: 60, to: 28, dur: 2.5, level: 0.35, at: 3.1 })
      sweep({ from: 3000, to: 120, dur: 2.5, level: 0.25, q: 0.8, bufType: 'brown', at: 3.1 })
    },
  }
}
