const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, '../app.js'), 'utf8');
const html = fs.readFileSync(path.join(__dirname, '../index.html'), 'utf8');

function fixture(fetch) {
  const uploaded = [], sent = [], alerts = [], listeners = new Map();
  const input = {value: 'Read these files'};
  const context = {
    currentSessionID: 'my board', chatDrafts: new Map(), pendingChats: new Map(),
    pendingFiles: [], pendingImages: [], isStreaming: false, chatOpen: true,
    window: {}, crypto: require('node:crypto').webcrypto,
    document: {getElementById: () => input, addEventListener: (type, fn) => listeners.set(type, fn)},
    FormData: class {append(key, file) {this[key] = file;}},
    fetch: async (url, options) => {
      uploaded.push({url, file: options.body.file, method: options.method});
      if (fetch) return fetch(url, options);
      const {name, content = ''} = options.body.file;
      return {ok: true, json: async () => ({name, text: content, path: 'uploads/' + name})};
    },
    PrismModal: {alert: (...args) => alerts.push(args)},
    PrismPreferences: {isReady: () => true},
    renderPreviews() {}, renderChatStatus() {}, getDisabledTools: () => [],
    send: message => {sent.push(message); return true;},
    addImageFromFile: file => context.pendingImages.push(file),
  };
  vm.createContext(context);
  for (const name of ['attachmentDraft', 'addAttachment', 'addFileAttachment', 'sendChat']) {
    const fn = source.match(new RegExp(`(?:async )?function ${name}\\([^]*?^}`, 'm'));
    assert.ok(fn, name);
    vm.runInContext(fn[0], context);
  }
  const paste = source.slice(source.indexOf("document.addEventListener('paste'"), source.indexOf('// ─── Shared config helpers'));
  vm.runInContext(paste, context);
  return {context, uploaded, sent, alerts, input, paste: listeners.get('paste')};
}

test('the chat picker accepts arbitrary files, including sources and files without an extension', () => {
  const picker = html.match(/<label id="attach-btn"[^]*?<input\b([^>]+)>/);
  assert.ok(picker);
  assert.match(picker[1], /type="file"/);
  assert.doesNotMatch(picker[1], /\baccept\s*=/);
  assert.match(picker[1], /\bmultiple\b/);
});

test('files with text, code, unknown MIME types or no extension reach the chat unchanged', async () => {
  const f = fixture();
  const files = [
    {name: 'résumé.txt', type: 'text/plain', content: 'L’été — café'},
    {name: 'script.py', type: 'text/x-python', content: 'print("l’été")\n'},
    {name: 'main.c', type: 'text/x-csrc', content: '#include <stdio.h>\n'},
    {name: 'archive.custom', type: 'application/octet-stream'},
    {name: 'Dockerfile', type: '', content: 'FROM scratch\n'},
  ];
  for (const file of files) await f.context.addAttachment(file);
  assert.deepEqual(f.uploaded.map(row => row.file), files);
  assert.ok(f.uploaded.every(row => row.url === '/api/chat/upload?session=my%20board' && row.method === 'POST'));
  f.context.sendChat();
  assert.equal(f.sent.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(f.sent[0].files)), files.map(file => ({
    name: file.name, text: file.content || '', path: 'uploads/' + file.name,
  })));
  assert.equal(f.sent[0].images, undefined);
  assert.equal(f.alerts.length, 0);
});

test('an upload finishing after a workspace switch stays with its original conversation', async () => {
  let finish;
  const f = fixture(() => new Promise(resolve => {finish = resolve;}));
  const pending = f.context.addAttachment({name: 'script.py', type: ''});
  f.context.chatDrafts.set('my board', {text: 'Original draft', files: f.context.pendingFiles, images: []});
  f.context.currentSessionID = 'another board';
  f.context.pendingFiles = [];
  finish({ok: true, json: async () => ({name: 'script.py', text: 'pass', path: 'uploads/script.py'})});
  await pending;
  assert.equal(f.context.pendingFiles.length, 0);
  assert.equal(f.context.chatDrafts.get('my board').files[0].path, 'uploads/script.py');
});

test('failed uploads report the error and do not queue an inaccessible attachment', async () => {
  const f = fixture(async () => ({ok: false, text: async () => 'could not save file in the workspace'}));
  await f.context.addAttachment({name: 'main.c', type: 'text/x-csrc'});
  assert.equal(f.context.pendingFiles.length, 0);
  assert.match(f.alerts[0][0], /main\.c.*could not save file/);
});

test('clipboard files use the same path as the picker while images retain vision and text paste is untouched', async () => {
  const f = fixture();
  let prevented = 0;
  const image = {name: 'capture.png', type: 'image/png'};
  const code = {name: 'main.c', type: ''};
  f.paste({clipboardData: {items: [
    {kind: 'string', type: 'text/plain', getAsFile: () => null},
    {kind: 'file', getAsFile: () => code},
    {kind: 'file', getAsFile: () => image},
    {kind: 'file', getAsFile: () => null},
  ]}, preventDefault() {prevented++;}});
  // The paste listener intentionally starts uploads without blocking the browser.
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(f.uploaded[0].file, code);
  assert.equal(f.context.pendingImages[0], image);
  assert.equal(f.context.pendingFiles[0].name, 'main.c');
  assert.equal(prevented, 2);
  f.paste({clipboardData: {items: [{kind: 'string', type: 'text/plain'}]}, preventDefault() {prevented++;}});
  assert.equal(prevented, 2);
  f.context.chatOpen = false;
  f.paste({clipboardData: {items: [{kind: 'file', getAsFile: () => code}]}, preventDefault() {prevented++;}});
  assert.equal(f.uploaded.length, 1);
});
