// Everything on screen that is not the 3D scene: the title cards, the ship
// computer's captions, the command line, the counters and the reticle. Plain DOM
// over the canvas, so the text stays sharp and a screen reader can follow it.

const $ = id => document.getElementById(id)

export function createUI(audio) {
  const el = {
    start: $('start'), begin: $('begin'), beginLabel: $('begin-label'), top: $('top'), hud: $('hud'), bars: $('bars'),
    title: $('title'), titleNo: $('title-no'), titleName: $('title-name'), titleSub: $('title-sub'),
    warn: $('warn'), who: $('who'), caption: $('caption'), hint: $('hint'),
    term: $('term'), termHint: $('term-hint'), typed: $('term-typed'), ghost: $('term-ghost'), out: $('term-out'),
    heat: $('heat'), heatFill: $('heat-fill'), statSettlers: $('stat-settlers'), nSettlers: $('n-settlers'),
    statKills: $('stat-kills'), nKills: $('n-kills'), reticle: $('reticle'), launch: $('launch'),
    end: $('end'), endSettlers: $('end-settlers'), endKills: $('end-kills'),
  }
  let active = null           // the command waiting to be run
  let titleTimer = 0, captionTimer = 0
  const shown = { settlers: -1, kills: -1 }

  function typeKey(key) {
    if (!active) return false
    if (key === 'Enter') { run(); return true }
    if (key === 'Backspace') { active.n = Math.max(0, active.n - 1) }
    else if (key.length === 1) {
      // any key types the next character: nobody should fail a landing page on a typo
      active.n = Math.min(active.cmd.length, active.n + 1)
      audio.tick()
      if (active.n === active.cmd.length) { clearTimeout(active.timer); active.timer = setTimeout(run, 420) }
    } else return false
    paint()
    return true
  }
  function paint() {
    el.typed.textContent = active.cmd.slice(0, active.n)
    el.ghost.textContent = active.cmd.slice(active.n)
  }
  function run() {
    if (!active) return
    const a = active
    active = null
    clearTimeout(a.timer)
    el.typed.textContent = a.cmd
    el.ghost.textContent = ''
    el.term.classList.add('done')
    el.term.classList.toggle('err', !!a.err)
    el.out.textContent = a.output.join('\n')
    audio.enter()
    a.resolve()
  }
  el.term.addEventListener('click', () => run())
  addEventListener('keydown', e => {
    if (e.metaKey || e.ctrlKey || e.altKey) return
    if (typeKey(e.key)) e.preventDefault()
  })

  const copy = (btn, label) => btn.addEventListener('click', async () => {
    try { await navigator.clipboard.writeText('curl -fsSL https://farstar.sh/install | sh'); label.textContent = 'COPIED' } catch { label.textContent = 'SELECT' }
    setTimeout(() => { label.textContent = 'COPY' }, 1600)
  })
  copy($('install'), $('install-state'))
  copy($('install-2'), $('install-2').querySelector('span'))

  return {
    el,
    get typing() { return !!active },
    ready() { el.begin.disabled = false; el.beginLabel.textContent = 'BEGIN' },
    // resolves when the pilot starts the flight (the click also unlocks audio)
    begin() {
      return new Promise(resolve => {
        const go = () => { el.begin.removeEventListener('click', go); removeEventListener('keydown', onKey); resolve() }
        const onKey = e => { if (e.key === 'Enter' && !el.begin.disabled) go() }
        el.begin.addEventListener('click', go)
        addEventListener('keydown', onKey)
      })
    },
    show() {
      el.start.classList.add('off')
      el.top.hidden = false; el.hud.hidden = false
      document.body.classList.add('playing')
    },
    bars(on) { el.bars.classList.toggle('on', on) },
    title(no, name, sub) {
      el.titleNo.textContent = no; el.titleName.textContent = name; el.titleSub.textContent = sub
      el.title.classList.add('on')
      clearTimeout(titleTimer)
      titleTimer = setTimeout(() => el.title.classList.remove('on'), 5200)
    },
    caption(who, text, secs) {
      el.who.textContent = who
      el.caption.textContent = text
      el.caption.classList.add('on')
      clearTimeout(captionTimer)
      captionTimer = setTimeout(() => { el.caption.classList.remove('on'); el.who.textContent = '' }, secs * 1000)
    },
    warn(text) { el.warn.hidden = !text; el.warn.textContent = text || '' },
    hint(text) { el.hint.hidden = !text; el.hint.textContent = text || '' },
    // put a command on the line and wait for the pilot to run it
    prompt(cmd, { hint = '', output = [], err = false } = {}) {
      return new Promise(resolve => {
        active = { cmd, n: 0, output, err, resolve, timer: 0 }
        el.term.hidden = false
        el.term.classList.remove('done', 'err')
        el.termHint.textContent = hint
        el.out.textContent = ''
        paint()
      })
    },
    runPrompt() { if (active) { active.n = active.cmd.length; paint(); run() } },
    hideTerm() { el.term.hidden = true },
    heat(v, hot, on) {
      el.heat.hidden = !on
      el.heat.classList.toggle('hot', hot)
      el.heatFill.style.width = Math.round(Math.min(1, v) * 100) + '%'
    },
    stats({ settlers, kills }) {
      if (settlers !== undefined && settlers !== shown.settlers) {
        shown.settlers = settlers
        el.statSettlers.hidden = settlers < 1
        el.nSettlers.textContent = settlers
        el.statSettlers.classList.remove('bump'); void el.statSettlers.offsetWidth; el.statSettlers.classList.add('bump')
      }
      if (kills !== undefined && kills !== shown.kills) {
        shown.kills = kills
        el.statKills.hidden = kills < 1
        el.nKills.textContent = kills
      }
    },
    reticle(x, y, on, lock, fleet) {
      el.reticle.hidden = !on
      if (!on) return
      el.reticle.style.transform = `translate(${x}px, ${y}px)`
      el.reticle.classList.toggle('lock', lock)
      el.reticle.classList.toggle('fleet', fleet)
    },
    launchButton(on) { el.launch.hidden = !on },
    end(settlers, kills) {
      el.endSettlers.textContent = settlers
      el.endKills.textContent = kills
      el.end.hidden = false
      el.hud.hidden = true
      el.reticle.hidden = true
      document.body.classList.remove('playing')
    },
  }
}
