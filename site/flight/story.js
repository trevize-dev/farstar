// The script for acts 0 to 2: what the ship does, what the camera does, what the
// computer says and which command the pilot has to run. Each act can also be
// started cold (?act=1, ?act=2), so its setup does not lean on the act before.

const WHO = 'SHIP COMPUTER'

export function prepare(S) {
  const { G, THREE } = S
  const at = new THREE.Vector3()

  // ── cameras for the wide shots ──
  // act 0: high over the canyon, looking down it toward the hidden sun
  S.shots = {
    wide(cam, G, t) {
      cam.position.set(40 + t * 2, 1350 - t * 2.5, 2300 - t * 14)
      cam.fov = 30
      cam.lookAt(at.set(-200, 1400, -2500))
    },
    // the breakout: waiting above the smog where the ship will come through
    breakout(origin) {
      const p = origin.clone()
      return (cam, G) => {
        cam.position.copy(p)
        cam.fov = 34
        cam.lookAt(at.copy(G.rig.pos).addScaledVector(G.rig.vel, 0.25))
      }
    },
    // the first settler: behind and to the left, the sun ahead of both ships
    peel(cam, G, t) {
      cam.position.set(-20 + t * 1.2, 8.5, 46 - t * 1.5).applyQuaternion(G.rig.quat).add(G.rig.pos)
      cam.fov = 38
      cam.lookAt(at.set(9, 0, -14).applyQuaternion(G.rig.quat).add(G.rig.pos))
    },
    // the broadside: a long lens from behind the fleet, straight into the sun
    hero(cam, G, t) {
      const sun = S.U.uSunDir.value
      at.set(0, 0, -230).applyQuaternion(G.rig.quat).add(G.rig.pos)
      cam.position.copy(at).addScaledVector(sun, -(3300 - t * 60))
      cam.position.y -= 30
      cam.position.x += 60 - t * 18
      cam.fov = 13
      cam.lookAt(at.addScaledVector(sun, 1500))
    },
  }
  G.view = 'ext'
  G.shot = S.shots.wide
  S.cockpit.draw({ reactor: '98%', hot: true, sessions: '1 LOCAL', backlog: '41 JOBS', bar: 0.98 })
}

export async function runStory(S, from = 0) {
  const { G, ui, audio, city, fleet, combat, cockpit, sparks, shots, worldU } = S
  const say = (text, secs) => { ui.caption(WHO, text, secs); return G.wait(secs + 0.35) }
  const cut = (view, shot, bars) => { G.view = view; G.shot = shot || null; G.shotT = 0; ui.bars(bars) }
  const tween = (obj, key, to, secs) => {
    const from = obj[key], t0 = G.t
    return G.until(() => { const k = Math.min(1, (G.t - t0) / secs); obj[key] = from + (to - from) * k * k * (3 - 2 * k); return k >= 1 })
  }
  // keep a wave topped up until told otherwise
  let wave = null
  const keepWave = opts => { wave = opts }
  ;(async () => { for (;;) { await G.wait(0.5); if (wave && combat.living < wave.floor) combat.spawn(wave.batch, wave) } })()

  // ───────── act 0: the full city ─────────
  if (from <= 0) {
    Object.assign(G.rig, { speed: 30, speedTarget: 30, alt: 950, lane: 0 })
    G.rig.pos.set(0, 950, 300)
    cut('ext', shots.wide, true)
    G.rays = 1.6
    await G.wait(1.4)
    ui.title('ACT 0', 'THE FULL CITY', 'ONE MACHINE, ONE JOB AT A TIME')
    await G.wait(3.2)
    await say("Good evening, pilot. Coffee's hot. The reactor is hotter.", 4.2)
    cut('cockpit', null, false)
    G.rig.lane = 45
    await G.wait(0.8)
    await say('Forty-one jobs on the board. One ship. One reactor.', 4.2)
    await ui.prompt('npm run dev', { hint: 'START A SECOND JOB', err: true, output: ['Error: listen EADDRINUSE: address already in use :::3000'] })

    // the brownout
    audio.powerdown(); audio.alarm()
    ui.warn('REACTOR OVERLOAD')
    city.sign.set([{ text: 'PORT 3000', size: 74 }, { text: 'ALREADY', size: 86 }, { text: 'IN USE', size: 86 }], 2.6)
    cockpit.draw({ reactor: 'TRIP', hot: true, sessions: '1 LOCAL', backlog: '41 JOBS', bar: 1 })
    G.kick = 2.2
    G.rig.speedTarget = 9
    tween(G, 'enginePower', 0.04, 0.5)
    tween(G, 'cockpitPower', 0, 0.35)
    tween(G, 'dim', 0.55, 0.6)
    await G.wait(2.6)
    ui.warn('')
    await say('One reactor, one job at a time. At this rate I estimate thirty years.', 5)
    tween(G, 'dim', 0, 1.6)
    tween(G, 'cockpitPower', 1, 1.2)
    tween(G, 'enginePower', 1, 1.5)
    cockpit.draw({ reactor: '98%', hot: true, sessions: '1 LOCAL', backlog: '41 JOBS', bar: 0.98 })
    await say('I have a shorter plan. Hold on to your coffee.', 3.4)
    ui.hideTerm()
  }

  // ───────── act 1: first settler ─────────
  if (from <= 1) {
    if (from === 1) {
      G.rig.pos.set(0, 1500, -400); G.rig.speed = 200
      cut('cockpit', null, false)
    }
    // the climb
    city.sign.glow(0.6)
    audio.whoosh(5)
    Object.assign(G.rig, { alt: 3350, speedTarget: 330, lane: 0 })
    G.fovTarget = 74
    tween(G, 'shake', 0.9, 2)
    await G.until(() => G.rig.pos.y > 2050)
    // cut outside, to where the ship will come through the top of the smog
    const dir = G.rig.vel.clone().normalize()
    const exit = G.rig.pos.clone().addScaledVector(dir, (2780 - G.rig.pos.y) / Math.max(0.2, dir.y))
    exit.x += 230; exit.y += 150; exit.z -= 110
    cut('ext', shots.breakout(exit), true)
    G.shake = 0
    let venting = true
    ;(async () => {
      while (venting) {
        const p = G.rig.pos
        if (p.y > 2350 && p.y < 3000) for (let i = 0; i < 5; i++) sparks.emit(p.x + (Math.random() - 0.5) * 9, p.y - Math.random() * 14, p.z + 6 + Math.random() * 16, G.rig.vel.x * 0.5 + (Math.random() - 0.5) * 30, G.rig.vel.y * 0.5 + (Math.random() - 0.5) * 30, G.rig.vel.z * 0.5 + (Math.random() - 0.5) * 30, 1.5 + Math.random() * 1.8, 16 + Math.random() * 26, 2, 1.6)
        await G.wait(0.016)
      }
    })()
    await G.until(() => G.rig.pos.y > 2500)
    ui.title('ACT 1', 'FIRST SETTLER', 'ROOM OUT THERE')
    await G.until(() => G.rig.pos.y > 3150, 7)
    venting = false
    cut('cockpit', null, false)
    Object.assign(G.rig, { speedTarget: 260, lane: 70 })
    G.fovTarget = 62
    G.rays = 0.7
    cockpit.draw({ reactor: '71%', hot: false, sessions: '1 LOCAL', backlog: '41 JOBS', bar: 0.71 })
    await say('There. Room. As much of it as your provider will give you.', 4.4)

    // the first bugs, and one gun that overheats
    combat.spawn(12, { hp: 1, wide: 300, tall: 130, near: 240, far: 560 })
    keepWave({ floor: 7, batch: 6, hp: 1, wide: 300, tall: 130, near: 240, far: 560 })
    await say("Contact ahead. The backlog. It's bugs. It is always bugs.", 4)
    G.canFire = true; G.useHeat = true
    ui.hint('HOLD CLICK TO FIRE')
    const shots0 = G.overheats
    await G.until(() => G.overheats > shots0, 16)
    ui.hint('')
    await say('One gun, and it overheats. Sound familiar?', 3.4)
    await ui.prompt('farstar opencode', { hint: 'START A SESSION', output: ['→ bundling HEAD + uncommitted changes', '✓ session settler-1 ready'] })

    // the copy peels away
    G.canFire = false
    keepWave(null)
    cut('ext', shots.peel, true)
    audio.whoosh(1.6)
    await G.wait(0.5)
    fleet.add(); audio.chime(3)
    cockpit.draw({ reactor: '71%', hot: false, sessions: '1 LOCAL + 1', backlog: '41 JOBS', bar: 0.71 })
    await say("That one is you. Same commit, same unsaved mess. It just isn't here.", 5)
    cut('cockpit', null, false)
    ui.hideTerm()
    G.useHeat = false; G.canFire = true
    combat.spawn(30, { hp: 1, wide: 420, tall: 170, near: 240, far: 700 })
    ui.hint('IT FIRES WHEN YOU FIRE')
    await say('It fires when you fire.', 2.6)
    await G.until(() => combat.living === 0, 24)
    ui.hint('')
    combat.clear()
  }

  // ───────── act 2: the library ─────────
  if (from === 2) {
    G.rig.pos.set(0, 3350, -4000); G.rig.speed = 260
    Object.assign(G.rig, { alt: 3350, speedTarget: 260, lane: 70 })
    cut('cockpit', null, false)
    G.fovTarget = 62; G.rays = 0.7
    fleet.add()
    G.canFire = true
  }
  ui.title('ACT 2', 'THE LIBRARY', 'A SESSION IN 1.35 SECONDS')
  cockpit.draw({ reactor: '71%', hot: false, sessions: '1 LOCAL + 1', backlog: '41 JOBS', bar: 0.71 })
  await say('A cold start takes a hundred seconds. I would rather not read you the manual.', 5)
  await ui.prompt('farstar env build', { hint: 'SNAPSHOT THE ENVIRONMENT', output: ['✓ snapshot built in 47.6s', '  sessions now start in 1.35s'] })
  await say('The whole library, aboard every ship. Hold space.', 3)
  ui.hideTerm()
  G.canLaunch = true
  ui.hint('HOLD SPACE TO LAUNCH SETTLERS')
  // the swarm starts its run in while the fleet is still being made
  combat.spawn(260, { hp: 2, wide: 900, tall: 330, near: 420, far: 1500 })
  await G.until(() => fleet.count >= 64, 40)
  while (fleet.count < 64) fleet.add()
  G.canLaunch = false
  ui.hint('')
  cockpit.draw({ reactor: '64%', hot: false, sessions: '1 LOCAL + 64', backlog: '41 JOBS', bar: 0.64 })
  await G.wait(0.9)

  // the broadside, from outside
  cut('ext', shots.hero, true)
  G.autoFire = true; G.canFire = true
  G.trail = 0.34; G.bloom = 0.32; G.rays = 0.5
  keepWave({ floor: 200, batch: 60, hp: 2, wide: 900, tall: 330, near: 420, far: 1500 })
  say("Sixty-four of you. That's all of them out there. Fire.", 4)
  await G.wait(6.5)
  G.autoFire = false
  G.trail = 0.09; G.bloom = 0.5; G.rays = 0.7
  cut('cockpit', null, false)
  ui.hint('HOLD CLICK: EVERY SETTLER FIRES WITH YOU')
  const quota = combat.state.kills + 380
  await G.until(() => combat.state.kills >= quota, 45)
  keepWave(null)
  ui.hint('')
  await G.until(() => combat.living === 0, 12)
  combat.clear()
  G.canFire = false

  // the first foundation
  tween(worldU.uLit, 'value', 1, 3.5)
  G.flash = 0.25
  cockpit.draw({ reactor: '64%', hot: false, sessions: '1 LOCAL + 64', backlog: '40 JOBS', bar: 0.64 })
  await say('One world lit. Forty to go.', 4.5)
  await G.wait(1)
  ui.end(fleet.count, combat.state.kills)
}
