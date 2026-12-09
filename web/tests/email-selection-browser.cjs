// Actual Mail UI, synthetic mailbox only. All network requests are intercepted.
const {chromium} = require('playwright');
const assert = require('node:assert/strict'), fs = require('node:fs'), path = require('node:path');
const {createPreferencesBackend} = require('./preferences-fixture.cjs');
const root = path.resolve(__dirname, '..');
const tick = () => new Promise(resolve => setTimeout(resolve, 20));

;(async () => {
  const browser = await chromium.launch({headless: true, executablePath: process.env.CHROMIUM_EXECUTABLE_PATH});
  try {
    for (const width of [1280, 390]) {
      const touch = width < 760;
      const context = await browser.newContext({viewport: {width, height: 900}, hasTouch: touch, isMobile: touch}), page = await context.newPage();
      const errors = [], writes = [], waiting = [], listWaiting = [], messages = {INBOX: [], Projects: []};
      let account = 'synthetic-mailbox-A', hold = false, holdList = false, active = 0, maximum = 0, reads = 0;
      for (const [folder, ids] of Object.entries({INBOX: Array.from({length: 12}, (_, i) => i + 1), Projects: [51,52]})) {
        messages[folder] = ids.map(uid => ({folder, uid, from: 'Sender <sender@example.test>', to: 'owner@example.test',
          subject: 'Synthetic message ' + uid, date: '2026-11-26T12:00:00Z', seen: false, body: 'Synthetic body ' + uid}));
      }
      page.on('pageerror', error => errors.push(error.message));
      const prefs = createPreferencesBackend({origin: 'http://mail.invalid'});
      await context.route('**/*', async route => {
        const url = new URL(route.request().url());
        assert.equal(url.origin, 'http://mail.invalid', 'Mail contacted an external service');
        const preference = prefs.handle(route); if (preference) return preference;
        const reply = (value, status = 200) => route.fulfill({status, contentType: 'application/json', body: JSON.stringify(value)});
        const source = url.searchParams.get('folder') || 'INBOX';
        if (url.pathname === '/api/email/config') return reply({configured: true, has_password: true, user: 'owner@example.test', list_limit: 60});
        if (url.pathname === '/api/email/tags') return reply({});
        if (url.pathname === '/api/email/drafts') return reply({drafts: []});
        if (url.pathname === '/api/email/list') {
          if (holdList) await new Promise(resolve => listWaiting.push(resolve));
          const all = messages[source] || [], unread = ['true','1'].includes(url.searchParams.get('unread'));
          const filtered = unread ? all.filter(message => !message.seen) : all;
          const offset = Number(url.searchParams.get('offset') || 0), limit = Number(url.searchParams.get('limit') || 60);
          return reply({messages: filtered.slice(offset, offset + limit), total: filtered.length, offset, limit,
            next_offset: offset + limit < filtered.length ? offset + limit : null, unread_count: all.filter(message => !message.seen).length,
            folder_total: all.length, account});
        }
        if (url.pathname === '/api/email/read') { reads++; return reply({message: messages[source].find(message => message.uid === Number(url.searchParams.get('uid')))}); }
        if (url.pathname === '/api/builtin/email' || url.pathname === '/api/email/markseen') {
          const body = route.request().postDataJSON();
          if (body.action === 'folders') return reply({result: [{name: 'INBOX', role: 'inbox', selectable: true}, {name: 'Projects', selectable: true}]});
          const operation = {...body, folder: body.folder || source}; writes.push(operation);
          if (body.account !== account) return reply({error: 'Mailbox changed. Refresh before changing its messages.'}, 409);
          active++; maximum = Math.max(maximum, active);
          if (hold) await new Promise(resolve => waiting.push(resolve));
          active--;
          if (body.uid === 2 && body.action === 'archive') return reply({error: 'Synthetic request was not confirmed.'}, 503);
          const mailbox = messages[operation.folder] || [], message = mailbox.find(item => item.uid === body.uid);
          if (!message) return reply({error: 'Synthetic message no longer exists.'}, 404);
          if (url.pathname === '/api/email/markseen') message.seen = body.seen;
          else if (['archive','trash','move'].includes(body.action)) {
            messages[operation.folder] = mailbox.filter(item => item.uid !== body.uid);
            if (body.action === 'move') messages[body.target].push({...message, folder: body.target, uid: 1000 + body.uid});
          }
          return reply(url.pathname === '/api/email/markseen' ? {} : {result: {ok: true}});
        }
        if (url.pathname.startsWith('/api/')) return reply({});
        const file = path.join(root, url.pathname);
        return fs.existsSync(file) && fs.statSync(file).isFile() ? route.fulfill({path: file}) : route.fulfill({status: 404, body: ''});
      });
      try {
        await page.goto('http://mail.invalid/apps/email.html');
        await page.locator('.mrow[data-uid="1"] .mail-select-message').waitFor();
        const firstCheckbox = page.locator('.mrow[data-uid="1"] .mail-select-message');
        const pageCheckbox = page.locator('.mail-select-page input');
        const opacity = locator => locator.evaluate(input => Number(getComputedStyle(input).opacity));
        const geometry = () => page.locator('.mrow[data-uid="1"],.mrow[data-uid="1"] .mail-select-message,.mrow[data-uid="1"] .mbody').evaluateAll(elements => {
          const origin = elements[0].getBoundingClientRect();
          return elements.map(element => { const rect = element.getBoundingClientRect(); return [rect.x - origin.x, rect.y - origin.y, rect.width, rect.height]; });
        });
        await page.mouse.move(width - 2, 2);
        await page.evaluate(() => document.activeElement?.blur());
        assert.equal(await page.evaluate(() => matchMedia('(pointer:coarse)').matches), touch, 'The mobile fixture must exercise a real coarse pointer');
        assert.equal(await opacity(firstCheckbox), touch ? 1 : 0, 'Message checkbox visibility at rest is wrong');
        assert.equal(await opacity(pageCheckbox), touch ? 1 : 0, 'Page checkbox visibility at rest is wrong');
        const reservedGeometry = await geometry();
        assert.equal(reservedGeometry[1][2], touch ? 20 : 16, 'Hidden controls must retain their target width');
        if (!touch) {
          await page.locator('.mrow[data-uid="1"]').hover();
          assert.equal(await opacity(firstCheckbox), 1, 'Hovering a message does not reveal its checkbox');
          assert.equal(await opacity(page.locator('.mrow[data-uid="2"] .mail-select-message')), 0, 'Hovering a row reveals unrelated checkboxes');
          assert.deepEqual(await geometry(), reservedGeometry, 'Revealing the checkbox shifted message content');
          await page.locator('.mail-select-page').hover();
          assert.equal(await opacity(pageCheckbox), 1, 'Hovering the page selector does not reveal its checkbox');
          await page.mouse.move(width - 2, 2);
        }
        await firstCheckbox.focus();
        await page.keyboard.press('Shift+Tab'); await page.keyboard.press('Tab');
        assert.equal(await firstCheckbox.evaluate(input => document.activeElement === input), true, 'Message checkbox is not reachable by keyboard');
        assert.equal(await opacity(firstCheckbox), 1, 'Keyboard focus does not reveal the message checkbox');
        assert.deepEqual(await geometry(), reservedGeometry, 'Focusing the checkbox shifted message content');
        await page.keyboard.press('Space');
        assert.equal(await firstCheckbox.isChecked(), true);
        await page.evaluate(() => document.activeElement?.blur());
        await page.mouse.move(width - 2, 2);
        assert.equal(await page.locator('.mail-select-message').evaluateAll(inputs => inputs.every(input => getComputedStyle(input).opacity === '1')), true,
          'An active selection must keep all row checkboxes visible');
        assert.equal(await opacity(pageCheckbox), 1, 'An active selection hides the page selector');
        assert.deepEqual(await geometry(), reservedGeometry, 'Selecting a message shifted its content');
        await firstCheckbox.focus();
        await page.keyboard.press('Space');
        assert.equal(await firstCheckbox.isChecked(), false);
        await page.evaluate(() => document.activeElement?.blur());
        await page.mouse.move(width - 2, 2);
        assert.equal(await opacity(firstCheckbox), touch ? 1 : 0, 'Clearing the selection leaves desktop checkboxes visible at rest');
        await pageCheckbox.focus();
        assert.equal(await opacity(pageCheckbox), 1, 'Keyboard focus does not reveal the page selector');
        await page.evaluate(() => document.activeElement?.blur());
        if (touch) await firstCheckbox.tap(); else await firstCheckbox.check();
        await page.locator('.mrow[data-uid="3"] .mail-select-message').click({modifiers: ['Shift']});
        assert.equal(await page.locator('.mrow[data-uid="2"] .mail-select-message').isChecked(), true, 'Shift selection skipped an intermediate message');
        assert.equal(reads, 0, 'Selecting a message opened its body');
        await page.locator('.mrow[data-uid="3"]').click();
        await page.locator('.rbody').waitFor();
        assert.equal(await page.evaluate(() => current.uid), 3);
        if (width < 760) await page.getByRole('button', {name: 'Back to messages', exact: true}).click();
        await page.locator('#mail-selection [data-action="archive"]').click();
        await page.waitForFunction(() => !PrismMailSelection.busy() && !mailListLoading);
        await page.locator('.mrow[data-uid="1"]').waitFor({state: 'detached'});
        assert.equal(await page.locator('.mrow[data-uid="2"] .mail-select-message').isChecked(), true);
        assert.match(await page.locator('.mail-selection-status').textContent(), /2 updates confirmed, 1 not confirmed/);
        assert.equal(writes.filter(write => write.action === 'archive').length, 3, 'An unconfirmed side effect was retried');
        assert.equal(await page.evaluate(() => current), null, 'The successfully archived message remained open');
        assert.equal(await page.locator('.rbody').count(), 0);
        assert(writes.every(write => write.folder === 'INBOX' && write.account === 'synthetic-mailbox-A'));
        assert(maximum <= 3);

        await page.locator('#mail-selection [data-action="clear"]').click();
        await page.locator('.mrow[data-uid="6"]').click();
        await page.locator('.rbody').waitFor();
        await page.evaluate(() => { window.__keptReader = document.querySelector('.rbody'); });
        if (width < 760) await page.getByRole('button', {name: 'Back to messages', exact: true}).click();
        await page.locator('.mrow[data-uid="8"] .mail-select-message').check();
        await page.locator('#mail-selection [data-action="archive"]').click();
        await page.waitForFunction(() => !PrismMailSelection.busy() && !mailListLoading);
        assert.equal(await page.evaluate(() => current?.uid === 6 && document.querySelector('.rbody') === window.__keptReader), true,
          'Archiving another message replaced the current reader');
        await page.locator('.mrow[data-uid="7"] .mail-select-message').check();
        await page.locator('#mail-selection [data-action="move"]').click();
        await page.locator('.mail-batch-destination').selectOption('Projects');
        await page.locator('.mail-batch-move').click();
        await page.waitForFunction(() => !PrismMailSelection.busy() && !mailListLoading);
        assert.equal(await page.locator('.mrow[data-uid="7"]').count(), 0);
        assert.equal(await page.evaluate(() => current?.uid === 6 && document.querySelector('.rbody') === window.__keptReader), true,
          'Moving another message replaced the current reader after refresh');

        await page.locator('.mrow[data-uid="9"] .mail-select-message').check();
        await page.locator('#mail-selection [data-action="move"]').click();
        await page.locator('.mail-batch-destination').selectOption('Projects');
        const beforeInvalidatedMove = writes.length;
        await page.evaluate(() => PrismMailSelection.invalidate());
        await page.locator('.mail-batch-move').click();
        await page.waitForFunction(() => !PrismMailSelection.busy());
        assert.equal(writes.length, beforeInvalidatedMove, 'A Move dialog reused message UIDs after invalidation');
        assert.equal(await page.locator('.mail-select-page input').isDisabled(), true, 'Invalidated visible UIDs could be selected again before a fresh page loaded');
        await page.evaluate(() => loadInbox());

        const beforeFolderSwitchMove = writes.length;
        for (const uid of [4,5]) await page.locator('.mrow[data-uid="' + uid + '"] .mail-select-message').check();
        await page.locator('#mail-selection [data-action="move"]').click();
        await page.locator('.mail-batch-destination').selectOption('Projects');
        hold = true;
        await page.locator('.mail-batch-move').click();
        while (waiting.length < 2) await tick();
        if (width < 960) await page.getByRole('button', {name: 'Show folders', exact: true}).click();
        await page.locator('#folder-nav .nav-item').filter({hasText: 'Projects'}).click();
        await page.locator('.mrow[data-uid="51"] .mail-select-message').check();
        hold = false; waiting.splice(0).forEach(resolve => resolve());
        await page.waitForFunction(() => !PrismMailSelection.busy());
        assert.equal(await page.locator('.mrow[data-uid="51"] .mail-select-message').isChecked(), true, 'The old operation erased a new folder selection');
        assert(writes.slice(beforeFolderSwitchMove).every(write => write.folder === 'INBOX' && write.account === 'synthetic-mailbox-A' && write.target === 'Projects'));

        if (width < 960) await page.getByRole('button', {name: 'Show folders', exact: true}).click();
        await page.locator('#folder-nav .nav-item').filter({hasText: 'Inbox'}).click();
        await page.locator('.mrow[data-uid="6"] .mail-select-message').waitFor();
        await page.locator('.mail-select-page input').check();
        const before = writes.length;
        const previousSeen = messages.INBOX.map(message => [message.uid, message.seen]);
        account = 'synthetic-mailbox-B';
        await page.locator('#mail-selection [data-action="read"]').click();
        await page.waitForFunction(() => !PrismMailSelection.busy());
        assert(writes.length - before <= 3, 'A changed mailbox did not stop the remaining queue');
        assert.deepEqual(messages.INBOX.map(message => [message.uid, message.seen]), previousSeen, 'An old selection changed the new mailbox');

        // A single-message move acknowledges progress immediately, but only
        // removes the row and announces success after the mail server replies.
        await page.waitForFunction(() => !mailListLoading);
        await page.evaluate(() => PrismMailSelection.clear());
        const markedRead = page.waitForResponse(response => new URL(response.url()).pathname === '/api/email/markseen');
        await page.locator('.mrow[data-uid="12"]').click();
        await markedRead;
        const trash = page.getByRole('button', {name: 'Move to Trash', exact: true});
        await trash.waitFor();
        hold = true; holdList = true;
        const beforeTrash = writes.filter(write => write.action === 'trash').length;
        await trash.click();
        while (!waiting.length) await tick();
        assert.equal(await trash.isDisabled(), true);
        assert.match(await trash.textContent(), /Moving to Trash…/);
        assert.equal(await trash.getAttribute('aria-busy'), 'true');
        assert.equal(await page.locator('.mrow[data-uid="12"]').getAttribute('aria-busy'), 'true');
        assert.equal(await page.evaluate(() => current?.uid), 12, 'Pending move hid the message before confirmation');
        assert.equal(await page.getByRole('status').filter({hasText: /^Message moved to Trash\.$/}).count(), 0);
        await trash.evaluate(button => button.click());
        assert.equal(writes.filter(write => write.action === 'trash').length, beforeTrash + 1);
        hold = false; waiting.splice(0).forEach(resolve => resolve());
        await page.getByRole('status').filter({hasText: /^Message moved to Trash\.$/}).waitFor();
        await page.locator('.mrow[data-uid="12"]').waitFor({state: 'detached'});
        assert.equal(await page.evaluate(() => current), null);
        assert.equal(await page.evaluate(() => mailListLoading), true, 'Fixture did not delay the post-move refresh');
        holdList = false; listWaiting.splice(0).forEach(resolve => resolve());
        await page.waitForFunction(() => !mailListLoading);

        // Selection Trash shares the reader's floating notification, including
        // its singular text, and announces nothing until the server confirms.
        await page.getByRole('status').filter({hasText: /^Message moved to Trash\.$/}).click();
        await page.locator('.mrow[data-uid="9"] .mail-select-message').check();
        hold = true;
        await page.locator('#mail-selection [data-action="trash"]').click();
        while (!waiting.length) await tick();
        assert.equal(await page.getByRole('status').filter({hasText: /^Message moved to Trash\.$/}).count(), 0);
        assert.match(await page.locator('.mail-selection-status').textContent(), /Moving to Trash…/);
        hold = false; waiting.splice(0).forEach(resolve => resolve());
        await page.locator('.mrow[data-uid="9"]').waitFor({state: 'detached'});
        await page.getByRole('status').filter({hasText: /^Message moved to Trash\.$/}).waitFor();
        await page.waitForFunction(() => !mailListLoading);
        for (const uid of [10,11]) await page.locator('.mrow[data-uid="'+uid+'"] .mail-select-message').check();
        await page.locator('#mail-selection [data-action="trash"]').click();
        await page.getByRole('status').filter({hasText: /^2 messages moved to Trash\.$/}).waitFor();
        await page.waitForFunction(() => !mailListLoading);
        assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false, 'Selection controls overflow the viewport');
        assert.deepEqual(errors, []);
        console.log('Mail selection ' + width + ': hover/focus/selection visibility, stable layout, keyboard/touch access, partial results, current-reader preservation, bounded concurrency and mailbox guards passed.');
      } finally { hold = false; holdList = false; waiting.splice(0).forEach(resolve => resolve()); listWaiting.splice(0).forEach(resolve => resolve()); await context.close(); }
    }
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
