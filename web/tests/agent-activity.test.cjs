const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const root = path.join(__dirname, '..');
const source = fs.readFileSync(path.join(root, 'agent-activity.js'), 'utf8');

function fixture() {
  const events = [], timers = new Map(); let timer = 0;
  const context = {
    Set, CustomEvent: class {constructor(type, options) {this.type = type; this.detail = options.detail;}},
    dispatchEvent: event => events.push(event.detail.phase),
    setTimeout: fn => {timers.set(++timer, fn); return timer;},
    clearTimeout: id => timers.delete(id),
  };
  context.window = context;
  vm.createContext(context); vm.runInContext(source, context);
  return {context, api: context.PrismAgentActivity, events, timers,
    phase: () => context.PrismAgentActivity.current().phase,
    expire() {const callbacks = [...timers.values()]; timers.clear(); for (const fn of callbacks) fn();}};
}

test('activity follows reasoning, parallel tools and response; only the terminal status ends the task', () => {
  const f = fixture(), send = message => f.api.handle(message);
  send({type: 'run_status', status: 'running'}); assert.equal(f.phase(), 'preparing');
  send({type: 'stream', content: '<think>'}); assert.equal(f.phase(), 'thinking');
  send({type: 'stream', content: 'Private reasoning'}); assert.equal(f.phase(), 'thinking');
  send({type: 'stream', content: '</think>'});
  send({type: 'tool_use', id: 'one'}); send({type: 'tool_use', id: 'two'});
  send({type: 'stream_end'}); assert.equal(f.phase(), 'tools');
  send({type: 'tool_result', id: 'one'}); assert.equal(f.phase(), 'tools');
  send({type: 'tool_result', id: 'two'}); assert.equal(f.phase(), 'preparing');
  send({type: 'stream', content: 'The result'}); assert.equal(f.phase(), 'responding');
  send({type: 'stream_end'}); assert.equal(f.phase(), 'responding');
  send({type: 'run_status', status: 'completed'}); assert.equal(f.phase(), 'done');
  f.expire(); assert.equal(f.phase(), 'idle');
});

test('approval and secret requests wait for the user without losing the running tool', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  f.api.handle({type: 'tool_use', id: 'approved-tool'});
  f.api.handle({type: 'approval_request'}); assert.equal(f.phase(), 'waiting');
  f.api.handle({type: 'stream', content: 'Not a phase change while waiting'}); assert.equal(f.phase(), 'waiting');
  f.api.resume(); assert.equal(f.phase(), 'tools');
  f.api.handle({type: 'tool_result', id: 'approved-tool'}); assert.equal(f.phase(), 'preparing');
  f.api.handle({type: 'secret_request'}); assert.equal(f.phase(), 'waiting');
  f.api.handle({type: 'run_status', status: 'running'}); assert.equal(f.phase(), 'preparing');
});

test('reasoning markers may be split across streamed chunks', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  for (const content of ['<thi', 'nk>', 'Thought']) f.api.handle({type: 'stream', content});
  assert.equal(f.phase(), 'thinking');
  for (const content of ['</thi', 'nk>', 'Answer']) f.api.handle({type: 'stream', content});
  assert.equal(f.phase(), 'responding');
});

test('restoring completed history never plays completion or error animations', () => {
  const f = fixture();
  const old = [{type: 'tool_use', id: 'old'}, {type: 'error'}, {type: 'run_status', status: 'completed'}];
  f.api.replay('completed', old); assert.equal(f.phase(), 'idle'); assert.equal(f.timers.size, 0);
  assert.ok(f.events.every(phase => !['done', 'error'].includes(phase)));
  f.api.replay('running', [{type: 'tool_use', id: 'live'}]); assert.equal(f.phase(), 'tools');
  f.api.replay('waiting_for_approval', [{type: 'tool_use', id: 'live'}]); assert.equal(f.phase(), 'waiting');
});

test('reset and new tasks cancel transient effects, and late idle events preserve a real finish', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  f.api.handle({type: 'run_status', status: 'failed'}); assert.equal(f.phase(), 'error');
  f.api.handle({type: 'run_status', status: 'failed'}); assert.equal(f.phase(), 'error');
  f.api.handle({type: 'run_status', status: 'running'}); assert.equal(f.phase(), 'preparing');
  assert.equal(f.timers.size, 0);
  f.api.handle({type: 'run_status', status: 'completed'});
  f.api.handle({type: 'run_status', status: 'completed'}); assert.equal(f.phase(), 'done');
  f.api.handle({type: 'run_status', status: 'idle'}); assert.equal(f.phase(), 'done');
  f.api.reset(); assert.equal(f.phase(), 'idle'); assert.equal(f.timers.size, 0);
  f.api.handle({type: 'stream', content: 'late'}); assert.equal(f.phase(), 'idle');
  f.api.handle({type: 'run_status', status: 'running'});
  f.api.handle({type: 'run_status', status: 'cancelled'}); assert.equal(f.phase(), 'idle');
});

test('a nonterminal request error or rejected second message does not stop the running task', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  f.api.handle({type: 'stream', content: '<think>'});
  f.api.handle({type: 'error', content: 'Stop the running task before changing model.'});
  f.api.handle({type: 'chat_receipt', status: 'rejected'});
  assert.equal(f.phase(), 'thinking');
  f.api.handle({type: 'stream', content: '</think>Answer'}); assert.equal(f.phase(), 'responding');
  f.api.handle({type: 'run_status', status: 'completed'}); assert.equal(f.phase(), 'done');
});

test('the visible conversation chooses chat or Room without losing a hidden running task', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  f.api.handle({type: 'stream', content: 'Personal answer'});
  f.api.select('room'); assert.equal(f.phase(), 'idle');
  f.api.handle({type: 'run_status', status: 'running'}, 'room');
  f.api.handle({type: 'activity_phase', phase: 'thinking'}, 'room'); assert.equal(f.phase(), 'thinking');
  const before = f.events.length;
  f.api.handle({type: 'tool_use', id: 'personal-tool'}); assert.equal(f.events.length, before);
  f.api.select('chat'); assert.equal(f.phase(), 'tools');
  f.api.reset('room'); assert.equal(f.phase(), 'tools');
  f.api.handle({type: 'disconnected'}); assert.equal(f.phase(), 'idle');
});

test('phase metadata cannot finish a task or claim unknown telemetry', () => {
  const f = fixture(); f.api.handle({type: 'run_status', status: 'running'});
  for (const phase of ['done', 'error', 'gpu_100_percent', 'idle']) f.api.handle({type: 'activity_phase', phase});
  assert.equal(f.phase(), 'preparing');
  assert.deepEqual(Object.keys(f.api.current()), ['phase']);
});

test('Room forwards only phase metadata, not content or tool arguments', () => {
  const html = fs.readFileSync(path.join(root, 'apps/room.html'), 'utf8');
  const published = [], context = {gid: '7', parent: {postMessage: message => published.push(message)}, location: {origin: 'https://prism.test'}};
  context.window = context; vm.createContext(context);
  const start = html.indexOf('function publishRoomActivity(');
  vm.runInContext(html.slice(start, html.indexOf('\n}', start) + 2), context);
  for (const message of [
    {type: 'agent_phase', phase: 'thinking', content: 'private reasoning'},
    {type: 'agent_stream', content: 'private answer'},
    {type: 'agent_event', event: {type: 'tool_use', id: 'one', input: 'private arguments'}},
    {type: 'message', message: {isAgent: true, status: 'complete', content: 'private transcript'}},
    {type: 'history', messages: [{isAgent: true, status: 'complete'}]},
  ]) context.publishRoomActivity(message);
  assert.equal(published.length, 4);
  assert.doesNotMatch(JSON.stringify(published), /private/);
  assert.ok(published.every(message => message.group === 7 && message.type === 'room-activity'));
});

test('the parent accepts Room phases only from the displayed frame and selected group', () => {
  const f = fixture(), app = fs.readFileSync(path.join(root, 'app.js'), 'utf8');
  let bridge; const child = {}, c = f.context;
  Object.assign(c, {
    addEventListener: (type, fn) => {if (type === 'message') bridge = fn;},
    location: {origin: 'https://prism.test'}, currentView: {type: 'app', name: 'room'},
    activeRoomGroup: null, pendingRoomDraft: null, MY_GROUPS: [{groupId: 7}, {groupId: 8}],
    document: {getElementById: () => ({contentWindow: child})}, widgetForMessage: () => null,
  });
  const start = app.indexOf("window.addEventListener('message', e => {", app.indexOf('// Listen for postMessage calls'));
  vm.runInContext(app.slice(start, app.indexOf('// ─── Chat drawer resize', start)), c);
  const post = (data, origin = c.location.origin, source = child) => bridge({data, origin, source});
  f.api.select('room'); post({type: 'room-ready', group: 7});
  post({type: 'room-activity', group: 7, event: {type: 'run_status', status: 'running'}});
  assert.equal(f.phase(), 'preparing');
  const event = {type: 'activity_phase', phase: 'thinking'};
  post({type: 'room-activity', group: 8, event});
  post({type: 'room-activity', group: 7, event}, 'https://external.test');
  post({type: 'room-activity', group: 7, event}, c.location.origin, {});
  assert.equal(f.phase(), 'preparing');
  post({type: 'room-activity', group: 7, event}); assert.equal(f.phase(), 'thinking');
  c.currentView = {type: 'board'};
  post({type: 'room-activity', group: 7, reset: true}); assert.equal(f.phase(), 'thinking');
});

test('activity controller loads before the background renderer', () => {
  const html = fs.readFileSync(path.join(root, 'index.html'), 'utf8');
  assert.ok(html.indexOf('src="/agent-activity.js"') < html.indexOf('src="/bgfx.js"'));
});
