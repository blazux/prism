// Real Mail UI, in-memory synthetic drafts only. Every request is intercepted.
// No SMTP send, IMAP mutation or production mailbox is used by this fixture.
const {chromium} = require('playwright');
const assert = require('node:assert/strict'), fs = require('node:fs'), path = require('node:path');
const {createPreferencesBackend} = require('./preferences-fixture.cjs');
const root = path.resolve(__dirname, '..'), origin = 'http://draft-list.invalid', account = 'synthetic-drafts-mailbox';

;(async () => {
  const browser = await chromium.launch({headless: true, executablePath: process.env.CHROMIUM_EXECUTABLE_PATH});
  try {
    for (const width of [1280, 390]) {
      const context = await browser.newContext({viewport: {width, height: 900}, hasTouch: width < 760, isMobile: width < 760});
      const page = await context.newPage(), errors = [], unexpected = [], deletes = [], opened = [];
      const drafts = new Map([41, 42, 43, 44].map(id => [id, {id, revision: 3, client_id: 'synthetic-client-' + id,
        to: 'recipient@example.test', subject: 'Synthetic draft ' + id, body: 'Private synthetic draft body',
        status: id === 44 ? 'sending' : 'draft', attachmentCount: 1, attachments: [], updatedAt: '2026-11-30T10:00:00Z'}]));
      const failures = new Map([[42, 409], [43, 503]]), prefs = createPreferencesBackend({origin});
      page.on('pageerror', error => errors.push(error.message));
      await context.route('**/*', async route => {
        const request = route.request(), url = new URL(request.url()), method = request.method();
        if (url.origin !== origin) { unexpected.push(method + ' ' + url.href); return route.abort(); }
        const preference = prefs.handle(route); if (preference) return preference;
        const reply = (value, status = 200) => route.fulfill({status, contentType: 'application/json', body: JSON.stringify(value)});
        if (url.pathname === '/api/email/drafts') {
          const id = Number(url.searchParams.get('id'));
          if (method === 'GET') {
            if (id) { opened.push(id); return reply({draft: drafts.get(id), mailboxChanged: false}); }
            return reply({drafts: [...drafts.values()]});
          }
          if (method === 'DELETE') {
            deletes.push({id, revision: Number(url.searchParams.get('revision'))});
            assert.equal(drafts.get(id)?.revision, Number(url.searchParams.get('revision')), 'Deletion did not use the displayed draft revision');
            assert.notEqual(drafts.get(id)?.status, 'sending', 'The UI tried deleting a draft whose send is unconfirmed');
            const failure = failures.get(id);
            if (failure) return reply({error: failure === 409 ? 'Synthetic draft changed in another window.' : 'Synthetic draft deletion was not confirmed.'}, failure);
            drafts.delete(id); return reply({ok: true});
          }
          unexpected.push(method + ' ' + url.pathname); return reply({error: 'Unexpected draft write'}, 500);
        }
        if (url.pathname === '/api/builtin/email' && method === 'POST' && request.postDataJSON()?.action === 'folders') {
          return reply({result: [{name: 'INBOX', role: 'inbox', selectable: true}]});
        }
        if (method !== 'GET' || ['/api/email/send', '/api/email/read', '/api/email/markseen'].includes(url.pathname)) {
          unexpected.push(method + ' ' + url.pathname); return reply({error: 'No mailbox side effects allowed'}, 500);
        }
        if (url.pathname === '/api/email/config') return reply({configured: true, has_password: true, user: 'owner@example.test', account, list_limit: 60});
        if (url.pathname === '/api/email/list') return reply({account, messages: [], total: 0, folder_total: 0, unread_count: 0, limit: 60, offset: 0, next_offset: null});
        if (url.pathname === '/api/email/status') return reply({account, folder: 'INBOX', messages: 0, unread: 0, uid_next: 1, uid_validity: 1});
        if (url.pathname.startsWith('/api/')) return reply({});
        const file = path.resolve(root, '.' + url.pathname);
        return file.startsWith(root + path.sep) && fs.existsSync(file) && fs.statSync(file).isFile()
          ? route.fulfill({path: file}) : route.fulfill({status: 404, body: 'Not found'});
      });
      try {
        await page.goto(origin + '/apps/email.html');
        await page.locator('#draft-count').filter({hasText: '4'}).waitFor({state: 'attached'});
        if (width < 960) await page.getByRole('button', {name: 'Show folders', exact: true}).click();
        await page.getByRole('button', {name: 'Prism drafts', exact: false}).click();
        const dialog = page.locator('dialog.saved-drafts');
        await dialog.waitFor();
        const row = id => dialog.locator('.saved-draft-row').filter({has: page.locator('.saved-draft strong', {hasText: 'Synthetic draft ' + id})});
        const remove = id => row(id).locator('.saved-draft-delete');
        const confirmation = page.locator('.pm-overlay');
        const waitForConfirmation = async () => {
          await confirmation.waitFor();
          await confirmation.evaluate(async element => { await Promise.allSettled(element.getAnimations({subtree: true}).map(animation => animation.finished)); });
          assert.equal(await confirmation.evaluate(element => getComputedStyle(element).opacity), '1', 'The confirmation overlay is transparent');
          assert.equal(await confirmation.locator('.pm-box').evaluate(element => getComputedStyle(element).opacity), '1', 'The confirmation content is transparent');
        };
        const assertCount = async count => {
          await page.waitForFunction(expected => document.getElementById('draft-count')?.textContent === (expected ? String(expected) : ''), count);
          assert.equal(await dialog.locator('.saved-draft-row').count(), count, 'Draft rows and badge disagree');
        };
        const confirmDelete = async id => {
          await remove(id).click();
          await waitForConfirmation();
          assert.equal(await confirmation.evaluate(overlay => overlay.closest('dialog')?.classList.contains('saved-drafts')), true,
            'The confirmation is hidden behind the native drafts dialog');
          await confirmation.getByRole('button', {name: 'Delete draft', exact: true}).click();
          await confirmation.waitFor({state: 'detached'});
        };
        assert.equal(await dialog.locator('button button').count(), 0, 'Draft rows contain nested buttons');
        assert.equal(await dialog.locator('.saved-draft').count(), 4, 'The open-draft action disappeared');
        assert.equal(await remove(44).isDisabled(), true, 'An unconfirmed send can be deleted from the list');
        assert.match(await row(44).textContent(), /send not confirmed/i);

        await remove(41).focus(); await page.keyboard.press('Enter');
        await waitForConfirmation();
        if (process.env.PRISM_MAIL_QA_ARTIFACT_DIR) {
          fs.mkdirSync(process.env.PRISM_MAIL_QA_ARTIFACT_DIR, {recursive: true});
          await page.screenshot({path: path.join(process.env.PRISM_MAIL_QA_ARTIFACT_DIR, 'draft-confirmation-' + width + '.png'), animations: 'disabled'});
        }
        await confirmation.getByRole('button', {name: 'Cancel', exact: true}).click();
        await confirmation.waitFor({state: 'detached'});
        if (process.env.PRISM_MAIL_QA_ARTIFACT_DIR) await page.screenshot({path: path.join(process.env.PRISM_MAIL_QA_ARTIFACT_DIR, 'draft-list-' + width + '.png'), animations: 'disabled'});
        assert.equal(deletes.length, 0, 'Cancel deleted a draft');
        assert.equal(await dialog.isVisible(), true, 'Cancel closed the draft list');
        assert.equal(await remove(41).evaluate(button => document.activeElement === button), true, 'Cancel did not restore keyboard focus to Delete');
        await assertCount(4);

        for (const id of [42, 43]) {
          await confirmDelete(id);
          await page.waitForFunction(() => document.querySelector('.saved-drafts-status')?.textContent.includes('Draft not deleted'));
          assert.equal(await row(id).count(), 1, 'A failed deletion removed the draft row');
          assert.equal(await remove(id).isEnabled(), true, 'A failed deletion left the action permanently disabled');
          assert.equal(await remove(id).evaluate(button => document.activeElement === button), true, 'Failed deletion did not restore keyboard focus');
          assert.match(await dialog.locator('.saved-drafts-status').textContent(), id === 42 ? /Reopen Prism drafts/ : /Synthetic draft deletion was not confirmed/);
          await assertCount(drafts.size);
          assert.equal(deletes.filter(request => request.id === id).length, 1, 'A failed deletion was retried automatically');
          assert.equal(opened.length, 0, 'Delete opened a draft in the composer');
          failures.delete(id);
          await confirmDelete(id);
          await row(id).waitFor({state: 'detached'});
          await assertCount(drafts.size);
        }
        await dialog.getByRole('button', {name: 'Close', exact: true}).click();
        await dialog.waitFor({state: 'detached'});
        drafts.get(44).status = 'draft';
        if (width < 960) await page.getByRole('button', {name: 'Show folders', exact: true}).click();
        await page.getByRole('button', {name: 'Prism drafts', exact: false}).click();
        await dialog.waitFor();
        await confirmDelete(44); await row(44).waitFor({state: 'detached'}); await assertCount(1);
        await confirmDelete(41); await row(41).waitFor({state: 'detached'}); await assertCount(0);
        assert.match(await dialog.locator('.saved-draft-list').textContent(), /No saved drafts/i);
        assert.equal(await dialog.getByRole('button', {name: 'Close', exact: true}).evaluate(button => document.activeElement === button), true,
          'Deleting the final draft did not move keyboard focus to Close');
        assert.equal(await page.locator('#overlay.open').count(), 0, 'Deleting from the list opened the composer');
        assert.equal(await dialog.evaluate(element => element.scrollWidth > element.clientWidth), false, 'The drafts dialog overflows on a narrow viewport');
        assert.deepEqual(deletes.map(request => request.id), [42, 42, 43, 43, 44, 41]);
        assert.deepEqual(opened, [], 'Deletion fetched message contents');
        assert.deepEqual(unexpected, [], 'Deleting drafts contacted SMTP, IMAP or an external service');
        assert.deepEqual(errors, []);
        console.log('Prism drafts ' + width + ': accessible confirmation, cancellation, revision conflict, request failure, send guard, final empty state and badge passed; no mailbox side effects.');
      } finally { await context.close(); }
    }
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
