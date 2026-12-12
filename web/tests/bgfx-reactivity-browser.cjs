const {chromium} = require('playwright');
const assert = require('node:assert/strict');
const path = require('node:path');
const root = path.resolve(__dirname, '..');

(async () => {
  const browser = await chromium.launch({headless: true, ...(process.env.CHROMIUM_EXECUTABLE_PATH ? {executablePath: process.env.CHROMIUM_EXECUTABLE_PATH} : {})});
  try {
    const page = await browser.newPage({viewport: {width: 960, height: 640}, reducedMotion: 'no-preference'}), errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.addInitScript(() => {
      let next = 0;
      const callbacks = new Map();
      window.requestAnimationFrame = callback => {callbacks.set(++next, callback); return next;};
      window.cancelAnimationFrame = id => callbacks.delete(id);
      window.fixtureStep = time => {const batch = [...callbacks.values()]; callbacks.clear(); for (const callback of batch) callback(time);};
      window.fixtureFrameCount = () => callbacks.size;
      window.fixtureHidden = false;
      Object.defineProperty(document, 'hidden', {get: () => fixtureHidden, configurable: true});
      let phase = 'idle';
      window.PrismAgentActivity = {current: () => ({phase})};
      window.fixturePhase = value => {phase = value; window.dispatchEvent(new CustomEvent('prism-agent-activity', {detail: {phase}}));};
    });
    await page.route('http://effects.fixture/**', route => {
      const file = new URL(route.request().url()).pathname;
      if (['/theme.js', '/bgfx.js', '/style.css'].includes(file)) return route.fulfill({path: path.join(root, file)});
      return route.fulfill({contentType: 'text/html', body: '<!doctype html><html><head><link rel="stylesheet" href="/style.css"><script src="/theme.js"></script></head><body><div id="bg-fx"></div><script src="/bgfx.js"></script></body></html>'});
    });
    await page.goto('http://effects.fixture/');
    const results = await page.evaluate(() => {
      function pixels() {
        const c = document.getElementById('bgfx-canvas');
        const data = c.getContext('2d').getImageData(0, 0, c.width, c.height).data;
        let hash = 2166136261;
        for (const value of data) hash = Math.imul(hash ^ value, 16777619) >>> 0;
        return hash;
      }
      function render(theme, phase, reactive) {
        PrismTheme.applyTheme('graphite');
        let seed = 42;
        Math.random = () => {seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0; return seed / 4294967296;};
        fixturePhase(phase); PrismTheme.applyBgfxReactive(reactive); PrismTheme.applyTheme(theme);
        fixtureStep(0);
        for (let frame = 1; frame <= 36; frame++) fixtureStep(frame * 1000 / 60);
        return pixels();
      }
      const themes = ['cyberpunk', 'prism', 'matrix', 'tech', 'synthwave', 'dracula', 'amber-terminal', 'arcade', 'bubblegum', 'midnight', 'nord', 'solarized-dark', 'rose-pine', 'espresso'];
      return themes.map(theme => {
        const idle = render(theme, 'idle', true);
        return {theme, idle, thinking: render(theme, 'thinking', true), tools: render(theme, 'tools', true), disabled: render(theme, 'thinking', false)};
      });
    });
    for (const result of results) {
      assert.notEqual(result.thinking, result.idle, result.theme + ' does not react to reasoning');
      assert.notEqual(result.tools, result.idle, result.theme + ' does not react to tools');
      assert.equal(result.disabled, result.idle, result.theme + ' disabled reactivity changed the original animation');
    }
    await page.evaluate(() => {PrismTheme.applyBgfxReactive(true); PrismTheme.applyTheme('cyberpunk'); fixturePhase('thinking'); fixtureStep(0); fixtureStep(16);});
    await page.emulateMedia({reducedMotion: 'reduce'});
    await page.waitForFunction(() => fixtureFrameCount() === 0, null, {polling: 25});
    const still = await page.locator('canvas').evaluate(canvas => canvas.toDataURL());
    await page.evaluate(() => {fixturePhase('tools'); fixtureStep(100); fixturePhase('done'); fixtureStep(200);});
    assert(await page.locator('canvas').evaluate((canvas, before) => canvas.toDataURL() === before, still), 'activity moved a reduced-motion illustration');
    assert.equal(await page.evaluate(() => fixtureFrameCount()), 0);
    await page.emulateMedia({reducedMotion: 'no-preference'});
    await page.evaluate(() => {fixtureHidden = true; document.dispatchEvent(new Event('visibilitychange')); fixturePhase('thinking');});
    assert.equal(await page.evaluate(() => fixtureFrameCount()), 0, 'activity restarted a hidden page');
    await page.evaluate(() => {fixtureHidden = false; document.dispatchEvent(new Event('visibilitychange')); PrismTheme.applyBgfx(0); fixturePhase('responding');});
    assert.equal(await page.evaluate(() => fixtureFrameCount()), 0, 'activity restarted a disabled background');
    assert.equal(await page.locator('#bg-fx').isVisible(), false);
    for (const theme of ['graphite', 'paper', 'boardroom', 'slate', 'ink', 'spruce']) {
      await page.evaluate(theme => {PrismTheme.applyBgfx(100); PrismTheme.applyTheme(theme); fixturePhase('tools');}, theme);
      assert.equal(await page.evaluate(() => fixtureFrameCount()), 0, theme + ' acquired an animated effect');
    }
    assert.deepEqual(errors, []);
    console.log('Reactive themes: 14 distinct animated scenes, unchanged idle animation when disabled, reduced motion, hidden pages, intensity zero and professional stillness verified.');
  } finally { await browser.close(); }
})().catch(error => {console.error(error); process.exitCode = 1;});
