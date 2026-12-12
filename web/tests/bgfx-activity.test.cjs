const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, '../bgfx.js'), 'utf8');

function fixture(theme, {reactive = true, reduced = false, intensity = '1', colors = {}} = {}) {
  const listeners = new Map(), frames = new Map(), drawing = [];
  const attrs = new Map([['data-theme', theme], ['data-bgfx-reactive', String(reactive)]]);
  let seed = 41, allocated = 0, id = 0, time = 0, phase = 'idle';
  const add = (name, fn) => {if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(fn);};
  const dispatch = (name, detail) => {for (const fn of listeners.get(name) || []) fn({detail});};
  const host = {clientWidth: 960, clientHeight: 640, appendChild(canvas) {canvas.parentElement = host;}};
  function canvas() {
    const element = {fixtureId: ++allocated, style: {}};
    const target = {measureText: value => ({width: String(value).length * 7})};
    const record = (name, args) => {
      if (element.id !== 'bgfx-canvas') return;
      for (const value of args) if (typeof value === 'number') assert.ok(Number.isFinite(value), name + ' used a non-finite value');
      drawing.push([name, ...args.map(value => value && typeof value === 'object' ? value.fixtureId || 'gradient' : value)]);
    };
    const context = new Proxy(target, {
      get(object, key) {
        if (key in object) return object[key];
        if (key === 'createLinearGradient' || key === 'createRadialGradient') return (...args) => {record(key, args); return {addColorStop() {}};};
        return (...args) => record(key, args);
      },
      set(object, key, value) {object[key] = value; record(key, [value]); return true;},
    });
    element.getContext = () => context;
    return element;
  }
  const motion = {matches: reduced, addEventListener(name, callback) {this.change = callback;}};
  const root = {getAttribute: key => attrs.get(key) ?? null, setAttribute: (key, value) => attrs.set(key, value)};
  const window = {
    addEventListener: add, matchMedia: () => motion,
    PrismAgentActivity: {current: () => ({phase})},
  };
  const document = {documentElement: root, hidden: false, addEventListener: add,
    getElementById: name => name === 'bg-fx' ? host : null, createElement: canvas};
  const math = Object.create(Math);
  math.random = () => {seed = (1664525 * seed + 1013904223) >>> 0; return seed / 2 ** 32;};
  const context = {window, document, Math: math,
    getComputedStyle: () => ({getPropertyValue: key => key === '--bgfx-opacity' ? intensity : {...{'--accent': '#7c4dff', '--green': '#21e6ff', '--text': '#e8e8f0', '--orange': '#ff9e64'}, ...colors}[key] || ''}),
    requestAnimationFrame: callback => {frames.set(++id, callback); return id;}, cancelAnimationFrame: id => frames.delete(id),
  };
  vm.createContext(context); vm.runInContext(source, context);
  return {
    setPhase(value) {phase = value; dispatch('prism-agent-activity', {phase});},
    setReactive(value) {attrs.set('data-bgfx-reactive', String(value)); dispatch('prism-bgfx-reactive-change');},
    setIntensity(value) {intensity = value; dispatch('prism-bgfx-change');},
    hide(value) {document.hidden = value; dispatch('visibilitychange');},
    step(count = 1) {
      for (let i = 0; i < count; i++) {
        time += 1000 / 60;
        const callbacks = [...frames.values()]; frames.clear(); drawing.length = 0;
        for (const callback of callbacks) callback(time);
      }
      return JSON.stringify(drawing);
    },
    get allocations() {return allocated;}, get pending() {return frames.size;}, get operations() {return drawing.length;},
  };
}

test('phase changes adapt each existing scene without rebuilding its cached artwork', () => {
  for (const theme of ['cyberpunk', 'prism', 'matrix', 'tech', 'synthwave', 'dracula', 'amber-terminal', 'arcade', 'bubblegum']) {
    const active = fixture(theme), idle = fixture(theme);
    active.step(2); idle.step(2);
    const count = active.allocations;
    active.setPhase('thinking');
    assert.notEqual(active.step(40), idle.step(40), theme + ' did not react to thinking');
    for (const phase of ['tools', 'responding', 'waiting', 'done', 'error', 'idle']) {
      active.setPhase(phase); active.step(20);
      assert.equal(active.allocations, count, theme + ' rebuilt its scene on ' + phase);
      assert.equal(active.pending, 1, theme + ' scheduled duplicate animation loops');
    }
  }
});

test('disabling reactivity retains the original scene and ignores activity events', () => {
  for (const theme of ['cyberpunk', 'prism', 'tech']) {
    const active = fixture(theme, {reactive: false}), idle = fixture(theme, {reactive: false});
    active.setPhase('tools');
    assert.equal(active.step(40), idle.step(40), theme + ' reacted while disabled');
    active.setReactive(true); active.setPhase('responding');
    assert.notEqual(active.step(30), idle.step(30), theme + ' did not resume reactivity');
  }
});

test('reduced motion, hidden pages and zero intensity do not animate on agent events', () => {
  for (const theme of ['cyberpunk', 'prism', 'dracula']) {
    const reduced = fixture(theme, {reduced: true});
    const allocations = reduced.allocations, operations = reduced.operations;
    reduced.setPhase('tools'); reduced.setPhase('responding'); reduced.setReactive(false);
    assert.equal(reduced.pending, 0);
    assert.equal(reduced.allocations, allocations);
    assert.equal(reduced.operations, operations, 'activity repainted the static illustration');
    const hidden = fixture(theme); hidden.hide(true); hidden.setPhase('thinking');
    assert.equal(hidden.pending, 0);
    hidden.hide(false); assert.equal(hidden.pending, 1);
    const off = fixture(theme, {intensity: '0'}); off.setPhase('tools');
    assert.equal(off.pending, 0); assert.equal(off.allocations, 0);
    off.setIntensity('1'); assert.equal(off.pending, 1);
  }
  const professional = fixture('graphite'); professional.setPhase('thinking');
  assert.equal(professional.pending, 0); assert.equal(professional.allocations, 0);
});

test('unknown activity phases preserve idle rendering', () => {
  const active = fixture('prism'), idle = fixture('prism');
  active.setPhase('arbitrary-model-output');
  assert.equal(active.step(30), idle.step(30));
});

test('Cyberpunk traffic grows through work to reasoning and keeps both signal colors', t => {
  function sample(phase) {
    const f = fixture('cyberpunk', {colors: {'--accent': '#f6e75a', '--green': '#74dbcd'}});
    const allocated = f.allocations;
    f.setPhase(phase); f.step(90);
    let blue = 0, yellow = 0;
    for (let frame = 0; frame < 60; frame++) {
      for (const [operation, color] of JSON.parse(f.step())) {
        // Each moving base signal sets its shadow once; cached copper and
        // chip glows are excluded from this traffic/color measurement.
        if (operation !== 'shadowColor' || typeof color !== 'string' || !/^#[0-9a-f]{6}$/i.test(color)) continue;
        const [r, g, b] = color.slice(1).match(/../g).map(value => parseInt(value, 16));
        if (b > r + 30) blue++;
        else if (r > b + 30 && g > b + 30) yellow++;
      }
    }
    assert.equal(f.allocations, allocated, 'traffic changes rebuilt the circuit');
    assert.equal(f.pending, 1, 'traffic changes started another animation loop');
    assert(blue > 0 && yellow > 0, phase + ' removed a signal color');
    return {signalsPerFrame: (blue + yellow) / 60, blueShare: blue / (blue + yellow)};
  }
  const idle = sample('idle'), responding = sample('responding'), tools = sample('tools'), thinking = sample('thinking');
  assert(responding.signalsPerFrame > idle.signalsPerFrame * 1.8, 'response traffic is not distinct from idle');
  assert(tools.signalsPerFrame > responding.signalsPerFrame, 'tools should be busier than responses');
  assert(thinking.signalsPerFrame > tools.signalsPerFrame * 1.25, 'reasoning is not the busiest phase');
  for (const [phase, result] of Object.entries({idle, responding, tools})) {
    assert(result.blueShare >= 0.1 && result.blueShare < 0.45, phase + ' should favor yellow and retain blue');
  }
  assert(thinking.blueShare > 0.6 && thinking.blueShare < 0.9, 'reasoning should favor blue and retain yellow');
  t.diagnostic(JSON.stringify({idle, responding, tools, thinking}));
});
