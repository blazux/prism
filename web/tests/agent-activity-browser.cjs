const {chromium} = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const {createPreferencesBackend} = require('./preferences-fixture.cjs');
const root = path.resolve(__dirname, '..');

(async () => {
  const browser = await chromium.launch({headless: true, ...(process.env.CHROMIUM_EXECUTABLE_PATH ? {executablePath: process.env.CHROMIUM_EXECUTABLE_PATH} : {})});
  try {
    const context = await browser.newContext({viewport: {width: 1280, height: 800}, reducedMotion: 'no-preference'});
    const page = await context.newPage(), errors = [];
    const preferences = createPreferencesBackend({values: {'prism-theme': 'cyberpunk', 'prism-bgfx': '100', 'prism-bgfx-reactive': '1'}});
    page.on('pageerror', error => errors.push(error.message));
    await page.addInitScript(() => {
      window.fixtureSockets = [];
      window.WebSocket = class {
        static OPEN = 1; static CLOSED = 3;
        constructor(url) { this.url = url; this.readyState = 1; this.messages = []; fixtureSockets.push(this); queueMicrotask(() => this.onopen?.()); }
        send(raw) { this.messages.push(JSON.parse(raw)); }
        close() { this.readyState = 3; this.onclose?.(); }
      };
      window.deliverFixture = message => fixtureSockets.at(-1).onmessage({data: JSON.stringify(message)});
    });
    await context.route('**/*', async route => {
      const request = route.request(), url = new URL(request.url());
      if (url.hostname !== 'fixture.invalid') return route.abort();
      const preferenceResponse = preferences.handle(route);
      if (preferenceResponse) return preferenceResponse;
      if (url.pathname === '/app.js') return route.fulfill({contentType: 'text/javascript', body: fs.readFileSync(path.join(root, 'app.js'), 'utf8') + '\nwindow.fixtureBackground={goto:gotoSession,view:setView,closeChat:()=>{if(chatOpen)toggleChat()}};'});
      if (!url.pathname.startsWith('/api/')) {
        const file = path.join(root, url.pathname === '/' ? 'index.html' : url.pathname);
        return fs.existsSync(file) && fs.statSync(file).isFile() ? route.fulfill({path: file}) : route.fulfill({status: 404, body: ''});
      }
      const responses = {
        '/api/me': {authenticated: true, multiUser: true, isAdmin: false, user: {id: 1, role: 'member', displayName: 'Fixture'}},
        '/api/auth': {authenticated: true, auth_enabled: false},
        '/api/profile': {userId: 1, displayName: 'Fixture'},
        '/api/platform': {disabledApps: [], voxDocked: false},
        '/api/my/groups': {groups: [{groupId: 7, groupName: 'Fixture group', role: 'member'}]},
        '/api/group/members': {members: []},
        '/api/sessions': {sessions: [{id: 'default', name: 'Main'}, {id: 'secondary', name: 'Secondary'}]},
        '/api/agent/name': {name: 'Fixture'},
        '/api/models': {models: ['fixture']},
        '/api/vox-workspace': {available: false},
        '/api/notifications': {notifications: []},
        '/api/resources': [],
      };
      return route.fulfill({contentType: 'application/json', body: JSON.stringify(responses[url.pathname] || {})});
    });
    await page.goto('http://fixture.invalid/');
    await page.waitForFunction(() => window.fixtureBackground && window.PrismAgentActivity && fixtureSockets.length);
    const phase = async expected => {
      await page.waitForFunction(expected => PrismAgentActivity.current().phase === expected, expected, {timeout: 3000});
    };
    const deliver = async message => page.evaluate(message => deliverFixture(message), message);
    await phase('idle');
    await deliver({type: 'run_status', status: 'running'}); await phase('preparing');
    await deliver({type: 'stream', content: '<think>'});
    await deliver({type: 'stream', content: 'Inspect the supplied data.'}); await phase('thinking');
    await deliver({type: 'stream', content: '</think>'});
    await deliver({type: 'tool_use', id: 'tool-one', tool: 'read_file', input: '{"path":"fixture.csv"}'}); await phase('tools');
    await deliver({type: 'stream_end'}); await phase('tools');
    await deliver({type: 'tool_result', id: 'tool-one', tool: 'read_file', content: 'name,value\nA,2'}); await phase('preparing');
    await deliver({type: 'stream', content: 'Here is the result.'}); await phase('responding');
    await deliver({type: 'run_status', status: 'waiting_for_approval'}); await phase('waiting');
    await deliver({type: 'run_status', status: 'running'}); await phase('preparing');
    await deliver({type: 'run_status', status: 'completed'}); await phase('done'); await phase('idle');

    await deliver({type: 'run_status', status: 'running'});
    const oldSocket = await page.evaluateHandle(() => fixtureSockets.at(-1));
    await page.evaluate(() => fixtureBackground.goto('secondary')); await phase('idle');
    await oldSocket.evaluate(socket => socket.onmessage({data: JSON.stringify({type: 'run_status', status: 'running'})}));
    await phase('idle');
    await deliver({type: 'run_replay', status: 'completed', history: {type: 'chat_history', messages: []}, events: [{type: 'tool_use', id: 'old', tool: 'read_file', input: '{}'}, {type: 'tool_result', id: 'old', content: 'Old result'}, {type: 'stream', content: 'Old answer'}]});
    await phase('idle');
    await deliver({type: 'run_replay', status: 'running', history: {type: 'chat_history', messages: []}, events: [{type: 'stream', content: '<think>'}, {type: 'stream', content: 'Still working.'}]});
    await phase('thinking');
    await deliver({type: 'run_status', status: 'failed'}); await phase('error');
    await page.evaluate(() => fixtureBackground.goto('default')); await phase('idle');

    await page.evaluate(() => {fixtureBackground.view({type: 'app', name: 'room'}); fixtureBackground.closeChat();});
    await page.waitForFunction(() => document.getElementById('app-frame')?.contentWindow?.fixtureSockets?.some(socket => socket.url.includes('/wsroom?')));
    const room = page.frames().find(frame => frame.url().includes('/apps/room.html'));
    assert(room, 'Room iframe was not loaded');
    await room.evaluate(() => deliverFixture({type: 'activity', running: true, queued: 0})); await phase('preparing');
    await room.evaluate(() => deliverFixture({type: 'agent_phase', messageId: 90, phase: 'thinking'})); await phase('thinking');
    await page.evaluate(() => window.postMessage({type: 'room-activity', group: 7, event: {type: 'run_status', status: 'completed'}}, location.origin));
    await room.evaluate(() => parent.postMessage({type: 'room-activity', group: 8, event: {type: 'run_status', status: 'completed'}}, location.origin));
    await phase('thinking');
    await room.evaluate(() => deliverFixture({type: 'agent_event', messageId: 90, event: {type: 'tool_use', id: 'room-tool', tool: 'read_file', input: '{}'}})); await phase('tools');
    await room.evaluate(() => deliverFixture({type: 'agent_event', messageId: 90, event: {type: 'tool_result', id: 'room-tool', content: 'Result'}})); await phase('preparing');
    await room.evaluate(() => deliverFixture({type: 'agent_stream', messageId: 90, content: 'Shared reply'})); await phase('responding');
    await room.evaluate(() => publishRoomActivity({type: 'message', message: {isAgent: true, status: 'complete'}})); await phase('done'); await phase('idle');
    await page.evaluate(() => fixtureBackground.view({type: 'board', id: 'default'})); await phase('idle');

    // Both primary themes should retain their existing drawing while reacting.
    for (const theme of ['cyberpunk', 'prism']) {
      await page.evaluate(theme => PrismTheme.applyTheme(theme), theme);
      if (process.env.PRISM_BGFX_CAPTURE_DIR) {
        fs.mkdirSync(process.env.PRISM_BGFX_CAPTURE_DIR, {recursive: true});
        await page.waitForTimeout(700);
        await page.locator('#bg-fx').screenshot({path: path.join(process.env.PRISM_BGFX_CAPTURE_DIR, theme + '-idle.png')});
      }
      await deliver({type: 'run_status', status: 'running'});
      await deliver({type: 'stream', content: '<think>'}); await phase('thinking');
      await page.waitForTimeout(700);
      assert(await page.locator('#bgfx-canvas').evaluate(canvas => canvas.getContext('2d').getImageData(0, 0, canvas.width, canvas.height).data.some((v, i) => i % 4 === 3 && v > 0)), theme + ' canvas is empty');
      if (process.env.PRISM_BGFX_CAPTURE_DIR) {
        fs.mkdirSync(process.env.PRISM_BGFX_CAPTURE_DIR, {recursive: true});
        await page.locator('#bg-fx').screenshot({path: path.join(process.env.PRISM_BGFX_CAPTURE_DIR, theme + '-thinking.png')});
        await deliver({type: 'stream', content: '</think>'});
        await deliver({type: 'tool_use', id: 'capture-tool', tool: 'read_file', input: '{}'}); await phase('tools');
        await page.waitForTimeout(700);
        await page.locator('#bg-fx').screenshot({path: path.join(process.env.PRISM_BGFX_CAPTURE_DIR, theme + '-tools.png')});
        await deliver({type: 'tool_result', id: 'capture-tool', tool: 'read_file', content: 'Result'});
        await deliver({type: 'stream', content: 'Done.'}); await phase('responding');
        await page.waitForTimeout(700);
        await page.locator('#bg-fx').screenshot({path: path.join(process.env.PRISM_BGFX_CAPTURE_DIR, theme + '-responding.png')});
      }
      await deliver({type: 'run_status', status: 'completed'}); await phase('idle');
    }
    await page.evaluate(() => PrismTheme.applyBgfxReactive(false));
    assert.equal(await page.locator('html').getAttribute('data-bgfx-reactive'), 'false');
    await page.reload();
    await page.waitForFunction(() => window.PrismAgentActivity && window.fixtureBackground);
    assert.equal(await page.locator('html').getAttribute('data-bgfx-reactive'), 'false', 'reactivity preference did not survive reloading');
    assert.deepEqual(errors, []);
    console.log('Agent background: real app events, tool lifetime, replay, workspace/Room isolation, primary themes and saved preference verified.');
  } finally { await browser.close(); }
})().catch(error => {console.error(error); process.exitCode = 1;});
