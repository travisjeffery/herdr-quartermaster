// GOAL_CLOSE_BROWSER=1 go test -run '^TestGoalCloseCards$'
// Only Go-rendered synthetic pages and intercepted responses. No listener.
const assert = require('node:assert/strict');
const {chromium} = require('playwright');
const pages = JSON.parse(require('node:fs').readFileSync(0, 'utf8'));
const origin = 'https://fixture.test';

async function exercise(browser, mobile) {
  const page = await browser.newPage({
    viewport: mobile ? {width: 390, height: 844} : {width: 1280, height: 960},
    isMobile: mobile, hasTouch: mobile, serviceWorkers: 'block'
  });
  page.setDefaultTimeout(5000);
  const errors = [], writes = [];
  page.on('pageerror', err => errors.push(err.message));
  page.on('console', msg => { if (/content security policy/i.test(msg.text())) errors.push('CSP'); });
  await page.addInitScript(() => localStorage.setItem('qm_inbox_layout_v1', 'inbox'));
  let reject = false, pending, snapshot, fresh;
  const marked = 'sample-other', revision = 'pk1-' + 'a'.repeat(64), path = '/tap/sample.answer';
  await page.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url());
    if (url.origin !== origin) return route.abort();
    if (fresh && url.pathname === '/desk.json') {
      return route.fulfill({json: {questions: [{bead: marked, review_revision: revision,
        tappable: true, free_text: {path}}]}});
    }
    if (fresh && url.pathname === path) {
      if (req.method() === 'POST') return route.fulfill({
        headers: {'X-Quartermaster-Tap-Outcome': 'answered'}, json: {outcome: 'answered'}
      });
      return route.fulfill({contentType: 'application/vnd.quartermaster.marked-form+json',
        json: {task: marked, revision, text: 'Choose a font', options: [], max_chars: 100}});
    }
    if (fresh && url.pathname === '/desk' && url.searchParams.get('activity_row') === marked) {
      return route.fulfill({contentType: 'application/vnd.quartermaster.activity-row+json',
        json: {task: marked, active_questions: 1, ...fresh}});
    }
    if (req.method() === 'POST' && url.pathname === '/desk/close') {
      const data = req.postDataJSON();
      writes.push(data);
      if (req.headers()['x-quartermaster-desk'] !== '1') errors.push('missing CSRF header');
      if (pending) await pending;
      if (reject) return route.fulfill({status: 503, json: {error: 'Try again later'}});
      return route.fulfill({json: {...data, ok: true, status: 'closed'}});
    }
    if (req.method() !== 'GET' && url.pathname !== '/desk/tasks/resolve') {
      errors.push('unexpected write');
      return route.abort();
    }
    const html = pages[url.pathname === '/desk' ? url.searchParams.get('scope') : url.pathname];
    if (html) return route.fulfill({contentType: 'text/html', body: html});
    if (url.pathname === '/desk.json') return route.abort(); // success cannot depend on a reread
    if (url.pathname.endsWith('.json')) return snapshot ? route.fulfill({json: snapshot}) : route.abort();
    return route.fulfill({json: {alive: false, ok: true, tasks: {}, events: []}});
  });
  const press = async button => {
    if (mobile) {
      const box = await button.boundingBox();
      assert.ok(box && box.height >= 44 && box.x >= 0 && box.x + box.width <= 390);
      await button.tap();
    } else {
      await button.focus();
      await page.keyboard.press('Space');
    }
  };
  const open = async (row, id) => {
    const trigger = row.getByRole('button', {name: `Close ${id}`, exact: true});
    assert.equal(await trigger.count(), 1);
    await press(trigger);
    const input = row.getByLabel('Close reason (required)');
    assert.ok(await input.evaluate(el => el === document.activeElement));
    const confirm = row.getByRole('button', {name: 'Confirm Close'});
    assert.ok(await confirm.isDisabled());
    await input.fill('   ');
    assert.ok(await confirm.isDisabled());
    return {trigger, input, confirm};
  };
  const blocked = 'sample-block', choice = 'sample-choice';
  const row = id => page.locator(`[data-goal-row="${id}"]`);
  for (const scope of ['all', 'fleet', 'in-progress', 'attention']) {
    const id = scope === 'in-progress' ? 'sample-work' : blocked;
    await page.goto(`${origin}/desk?scope=${scope}&order=created-asc&page=1#activity`);
    const {trigger, input, confirm} = await open(row(id), id);
    await input.fill('Sample reason');
    await input.press('Enter');
    assert.ok(await confirm.evaluate(el => el === document.activeElement));
    await press(row(id).getByRole('button', {name: 'Cancel'}));
    assert.ok(await trigger.evaluate(el => el === document.activeElement));
  }
  assert.deepEqual(writes, []);
  const before = page.url(), next = await page.locator('.pages a').getAttribute('href');
  const other = await open(row(blocked), blocked);
  await other.input.fill('Independent draft');
  const question = page.locator('[data-question-bead="sample-choice"]');
  const links = question.locator('a[href^="/tap/"]');
  assert.equal(await links.count(), 2);
  assert.equal(await row(choice).count(), 2);
  const sibling = await open(question, choice);
  await sibling.input.fill('Another reason');
  const target = row(choice).last();
  const {input, confirm} = await open(target, choice);
  await input.fill('Keep this reason');
  reject = true;
  await press(confirm);
  await target.getByText('Try again later').waitFor();
  assert.ok(await input.isEditable());
  assert.equal(await input.inputValue(), 'Keep this reason');
  assert.equal(await sibling.input.inputValue(), 'Another reason');
  assert.equal(await links.count(), 2);
  assert.ok(await sibling.confirm.isEnabled());
  await input.fill('Revised reason');
  reject = false;
  let release;
  pending = new Promise(resolve => { release = resolve; });
  await press(confirm);
  assert.ok(await sibling.confirm.isDisabled());
  assert.ok(await other.confirm.isEnabled());
  const marker = row(choice).first().getByRole('button', {name: 'Decision'});
  await press(marker);
  await page.getByRole('dialog').waitFor();
  release();
  await question.waitFor({state: 'detached'});
  await page.getByRole('dialog').waitFor({state: 'hidden'});
  assert.deepEqual(writes, [{bead: choice, reason: 'Keep this reason'}, {bead: choice, reason: 'Revised reason'}]);
  assert.deepEqual(await row(choice).locator('.state').allTextContents(), ['closed', 'closed']);
  assert.equal(await row(choice).locator('button, input').count(), 0);
  assert.equal(await page.locator('a[href="/tap/sample-prompt"], a[href="/desk/plan/sample"], [data-ready-bead="sample-choice"]').count(), 0);
  assert.equal(await page.locator('a[href="/tap/sample-other"]').count(), 1);
  assert.equal(await other.input.inputValue(), 'Independent draft');
  assert.equal(page.url(), before);
  assert.equal(await page.locator('.pages a').getAttribute('href'), next);
  await press(other.confirm);
  await row(blocked).getByText('closed', {exact: true}).waitFor();
  assert.equal(writes.length, 3);
  assert.deepEqual(writes[2], {bead: blocked, reason: 'Independent draft'});
  assert.equal(await page.locator('[data-question-bead="sample-other"]').count(), 1);

  const hero = page.locator('#task-hero-card');
  await page.goto(`${origin}/desk/tasks/${blocked}`);
  const detail = await open(hero, blocked);
  await detail.input.fill('Draft on detail');
  reject = true;
  await press(detail.confirm);
  await hero.getByText('Try again later').waitFor();
  await page.locator('#task-refresh').click();
  await page.getByText(/Could not refresh/).waitFor();
  snapshot = {can_close: true, task: {id: blocked, status: 'blocked'}};
  await page.locator('#task-refresh').click();
  await page.getByText('Task status and notes refreshed.').waitFor();
  assert.equal(await detail.input.inputValue(), 'Draft on detail');
  assert.ok(await detail.confirm.isEnabled());
  snapshot.can_close = false;
  await page.locator('#task-refresh').click();
  await detail.input.waitFor({state: 'detached'});
  assert.ok(await detail.trigger.isHidden());
  assert.equal(writes.length, 4);

  await page.goto(`${origin}/desk/tasks/${choice}`);
  const last = await open(hero, choice);
  assert.ok(await page.locator('a[href^="/tap/"]').count() > 0);
  await last.input.fill('Finished');
  reject = false;
  snapshot = {can_close: true, task: {id: choice, status: 'needs_me'}}; // stale post-close read
  const refreshed = page.waitForResponse(`${origin}/desk/tasks/${choice}.json`);
  await press(last.confirm);
  await refreshed;
  await hero.getByText('closed', {exact: true}).waitFor();
  assert.ok(await last.trigger.isHidden());
  assert.equal(await page.locator('a[href^="/tap/"], #task-nudge-link, #task-plans-section').count(), 0);
  assert.equal(writes.length, 5);

  // Exercise the actual answer-driven row refresh with a synthetic
  // confirmation callback. Never use a credential or send a live answer.
  await page.clock.install();
  const checkRefreshResumes = async () => {
    // The DOM can look correct while a detached draft still holds the
    // controller's auto-refresh guard. Exercise the actual timer.
    await page.locator('#qm-autorefresh').evaluate(box => {
      box.checked = true;
      box.dispatchEvent(new Event('change'));
    });
    await Promise.all([page.waitForEvent('load'), page.clock.fastForward(30001)]);
  };
  const answerWithDraft = async (scope, result) => {
    fresh = result;
    const url = `${origin}/desk?scope=${scope}&order=created-asc&page=1#activity`;
    if (page.url() === url) await page.reload();
    else await page.goto(url);
    await page.evaluate(() => {
      window.qmBindMarkedConfirmation = (form, status, panel) => {
        form.addEventListener('submit', event => {
          event.preventDefault();
          panel.submit(form);
        });
        return true;
      };
    });
    const draft = await open(row(marked), marked);
    await draft.input.fill('Independent row reason');
    await press(row(marked).getByRole('button', {name: 'Decision'}));
    const dialog = page.getByRole('dialog');
    await dialog.getByRole('radio').check();
    await dialog.locator('textarea').fill('Sample answer');
    await dialog.getByRole('button', {name: /Confirm:/}).click();
    await dialog.getByRole('heading', {name: 'Answer recorded'}).waitFor();
    await dialog.getByRole('button', {name: 'Close', exact: true}).click();
  };
  await answerWithDraft('all', {groups: [''], row: {state: 'closed', title: 'Font', marks: []}});
  assert.equal(await row(marked).locator('.state').innerText(), 'closed');
  assert.equal(await row(marked).locator('[data-close-bead], [data-close-confirm]').count(), 0);
  await checkRefreshResumes();
  await answerWithDraft('attention', {groups: [], row: null, closed: true});
  assert.equal(await page.locator('[data-close-bead="sample-other"]').count(), 0);
  assert.equal(writes.length, 5);

  await answerWithDraft('attention', {groups: [], row: null});
  assert.equal(await row(marked).count(), 0);
  assert.equal(await page.locator('[data-question-bead="sample-other"]').count(), 0);
  const kept = page.locator('[data-inline-close-panel][data-close-bead="sample-other"]');
  const reason = kept.locator('input');
  assert.ok(await reason.evaluate(el => el === document.activeElement));
  assert.equal(await reason.inputValue(), 'Independent row reason');
  reject = true;
  await press(kept.getByRole('button', {name: 'Confirm Close'}));
  await kept.getByText('Try again later').waitFor();
  assert.ok(await reason.isEditable());
  assert.equal(await reason.inputValue(), 'Independent row reason');
  await reason.fill('Corrected reason');
  await press(kept.getByRole('button', {name: 'Confirm Close'}));
  await kept.getByText('Try again later').waitFor();
  await press(kept.getByRole('button', {name: 'Cancel'}));
  assert.equal(await kept.count(), 0);
  assert.equal(await page.locator('[data-activity-close-draft]').count(), 0);
  assert.deepEqual(writes.slice(5), [{bead: marked, reason: 'Independent row reason'},
    {bead: marked, reason: 'Corrected reason'}]);
  assert.ok(await page.locator('[data-question-bead="sample-choice"]').isVisible());
  await checkRefreshResumes();
  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  const browser = await chromium.launch({executablePath: process.env.CHROMIUM || undefined,
    args: ['--host-resolver-rules=MAP * ~NOTFOUND']});
  try {
    for (const mobile of [false, true]) await exercise(browser, mobile);
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
