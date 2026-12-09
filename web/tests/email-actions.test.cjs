const test = require('node:test'), assert = require('node:assert/strict');
const fs = require('node:fs'), path = require('node:path'), vm = require('node:vm');
const source = fs.readFileSync(path.join(__dirname, '../apps/email-manage.js'), 'utf8');
function fixture() {
  const calls = [], pending = [], error = {textContent: ''}, button = {disabled: false};
  const toasts = [];
  const classes = () => { const values = new Set(); return {toggle: (name, on) => on ? values.add(name) : values.delete(name), contains: name => values.has(name)}; };
  const controls = ['archive', 'move', 'trash'].map(action => ({dataset: {mailAction: action}, classList: classes(), disabled: false,
    label: {textContent: action}, attributes: {}, setAttribute(name, value) {this.attributes[name] = value;}, querySelector() {return this.label;}}));
  const rows = [7, 8].map(uid => ({dataset: {uid: String(uid)}, classList: classes(), setAttribute() {}}));
  const list = {setAttribute() {}};
  let resets = 0, refreshes = 0, closed = 0;
  const dialog = {close: () => closed++, querySelector: selector => selector === '.move' ? button : selector === '.error' ? error : {value: 'Projects'}};
  const context = vm.createContext({loadFolders: async () => {}, folderOptions: () => '', mailUIDValidities: new Map(),
    mailDialog: () => dialog, notifyBadge: () => {},
    resetMailReading: () => {resets++;vm.runInContext('current=null', context);}, refreshMail: async () => {refreshes++;return true;}, renderList: () => {},
    document: {querySelectorAll: selector => selector.startsWith('.reading-toolbar') ? controls : rows, getElementById: () => list},
    PrismAPI: {toast: (message, kind) => toasts.push({message, kind})},
    mailTool: (action, args) => {calls.push({action, ...args}); return new Promise((resolve, reject) => pending.push({resolve, reject}));}});
  vm.runInContext("let folder='INBOX', mailAccount='mailbox-A', current={uid:7,seen:false}, mailFolders=[{name:'Projects',selectable:true}], messages=[{uid:7,seen:false},{uid:8,seen:true}], mailPagination={total:2,folder_total:2,unread_count:1}, mailLoadGeneration=1, mailListLoading=false;" +
    source.slice(source.indexOf('function mailTrashFeedback('), source.indexOf('async function manageRules(')), context);
  return {context, calls, pending, button, error, controls, rows, toasts, counts: () => ({resets, refreshes, closed})};
}
test('an archive confirmation from the old account leaves the replacement reader intact', async () => {
  const f = fixture(), done = vm.runInContext("mailAction('archive')", f.context);
  assert.deepEqual(f.calls[0], {action: 'archive', uid: 7, folder: 'INBOX', account: 'mailbox-A', target: undefined});
  vm.runInContext("mailAccount='mailbox-B';current={uid:7}", f.context);
  f.pending[0].resolve({}); await done;
  assert.deepEqual(f.counts(), {resets: 0, refreshes: 0, closed: 0});
});
test('a move dialog retains the original account when connection settings change', async () => {
  const f = fixture(); await vm.runInContext('moveMessage()', f.context);
  vm.runInContext("mailAccount='mailbox-B';current={uid:7}", f.context);
  const done = f.button.onclick();
  assert.equal(f.calls[0].account, 'mailbox-A');
  assert.equal(f.calls[0].folder, 'INBOX'); assert.equal(f.calls[0].uid, 7);
  f.pending[0].reject(Object.assign(Error('Mailbox changed. Refresh Email.'), {status: 409})); await done;
  assert.match(f.error.textContent, /Mailbox changed/);
  assert.deepEqual(f.counts(), {resets: 0, refreshes: 0, closed: 0});
  assert.equal(f.button.disabled, false);
});
test('moving one message preserves another message opened while the request was running', async () => {
  const f = fixture(); await vm.runInContext('moveMessage()', f.context);
  const done = f.button.onclick();
  vm.runInContext('current={uid:8}', f.context);
  f.pending[0].resolve({}); await done;
  assert.deepEqual(f.counts(), {resets: 0, refreshes: 1, closed: 1});
  assert.equal(vm.runInContext('current.uid', f.context), 8);
});
test('trash is visibly pending without claiming success or removing the message before confirmation', async () => {
  const f = fixture(), done = vm.runInContext("mailAction('trash')", f.context);
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0].action, 'trash');
  assert.equal(f.controls.every(button => button.disabled), true);
  assert.equal(f.controls[2].label.textContent, 'Moving to Trash…');
  assert.equal(f.controls[2].attributes['aria-busy'], 'true');
  assert.equal(f.rows[0].classList.contains('mail-action-pending'), true);
  assert.equal(vm.runInContext('messages.length', f.context), 2);
  assert.equal(f.toasts.length, 0);
  await vm.runInContext("mailAction('trash')", f.context);
  assert.equal(f.calls.length, 1, 'a repeated click must not send another move');
  f.pending[0].resolve({}); await done;
  assert.deepEqual(f.toasts, [{message: 'Message moved to Trash.', kind: 'ok'}]);
  assert.equal(vm.runInContext('JSON.stringify(messages.map(message=>message.uid))', f.context), '[8]');
  assert.equal(vm.runInContext('mailPagination.total', f.context), 1);
  assert.equal(vm.runInContext('mailPagination.unread_count', f.context), 0);
  assert.equal(f.controls.every(button => !button.disabled), true);
});
test('a failed trash request leaves the message readable and shows no success', async () => {
  const f = fixture(), done = vm.runInContext("mailAction('trash')", f.context);
  f.pending[0].reject(Error('Mail server refused the move.')); await done;
  assert.equal(vm.runInContext('current.uid', f.context), 7);
  assert.equal(vm.runInContext('messages.length', f.context), 2);
  assert.equal(f.controls.every(button => !button.disabled), true);
  assert.deepEqual(f.toasts, [{message: 'Mail server refused the move.', kind: undefined}]);
  assert.deepEqual(f.counts(), {resets: 0, refreshes: 0, closed: 0});
});
test('pending state survives reopening the reader and allows other messages independently', async () => {
  const f = fixture(), first = vm.runInContext("mailAction('trash')", f.context);
  vm.runInContext('current={uid:8,seen:true};updateMailActionState()', f.context);
  assert.equal(f.controls.every(button => !button.disabled), true);
  vm.runInContext('current={uid:7,seen:false};updateMailActionState()', f.context);
  assert.equal(f.controls[2].disabled, true);
  assert.equal(f.controls[2].label.textContent, 'Moving to Trash…');
  vm.runInContext('current={uid:8,seen:true}', f.context);
  f.pending[0].resolve({}); await first;
  assert.equal(vm.runInContext('current.uid', f.context), 8);
  assert.equal(vm.runInContext('messages.length', f.context), 1);
});
test('confirmation precedes a slow refresh and invalidates older list requests', async () => {
  const f = fixture();
  let releaseRefresh;
  f.context.refreshMail = () => new Promise(resolve => {releaseRefresh = resolve;});
  const done = vm.runInContext("mailAction('trash')", f.context);
  f.pending[0].resolve({});
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(f.toasts, [{message: 'Message moved to Trash.', kind: 'ok'}]);
  assert.equal(vm.runInContext('messages.length', f.context), 1);
  assert.equal(vm.runInContext('mailLoadGeneration', f.context), 2);
  releaseRefresh(true); await done;
});
test('a folder refresh failure does not turn a confirmed move into a reported deletion failure', async () => {
  const f = fixture(); f.context.refreshMail = async () => false;
  const done = vm.runInContext("mailAction('trash')", f.context);
  f.pending[0].resolve({}); await done;
  assert.equal(f.toasts[0].kind, 'ok');
  assert.match(f.toasts[1].message, /^Message moved to Trash\..*could not be refreshed/);
  assert.equal(vm.runInContext('messages.length', f.context), 1);
});
test('a concurrent list update cannot make confirmation decrement counts twice', async () => {
  const f = fixture(), done = vm.runInContext("mailAction('trash')", f.context);
  vm.runInContext('messages=[{uid:8,seen:true}];mailPagination={total:1,folder_total:1,unread_count:0}', f.context);
  f.pending[0].resolve({}); await done;
  assert.equal(vm.runInContext('mailPagination.folder_total', f.context), 1);
  assert.equal(vm.runInContext('mailPagination.total', f.context), 1);
});
test('navigation superseding a refresh does not report a false refresh failure', async () => {
  const f = fixture(); let finishRefresh;
  f.context.refreshMail = () => new Promise(resolve => {finishRefresh = resolve;});
  const done = vm.runInContext("mailAction('trash')", f.context);
  f.pending[0].resolve({}); await new Promise(resolve => setImmediate(resolve));
  vm.runInContext("folder='Projects';mailLoadGeneration++", f.context);
  finishRefresh(false); await done;
  assert.deepEqual(f.toasts, [{message: 'Message moved to Trash.', kind: 'ok'}]);
});
test('a late move cannot hide a new message reusing a UID after the folder was recreated', async () => {
  const f = fixture();
  vm.runInContext("mailUIDValidities.set(JSON.stringify(['mailbox-A','INBOX']),1)", f.context);
  const done = vm.runInContext("mailAction('trash')", f.context);
  vm.runInContext("mailUIDValidities.set(JSON.stringify(['mailbox-A','INBOX']),2);messages=[{uid:7,seen:false}];current={uid:7,subject:'New message'};updateMailActionState()", f.context);
  assert.equal(f.controls[2].disabled, false, 'a stale operation blocked a replacement UID');
  f.pending[0].resolve({}); await done;
  assert.equal(vm.runInContext('messages.length', f.context), 1);
  assert.equal(vm.runInContext('current.subject', f.context), 'New message');
});
