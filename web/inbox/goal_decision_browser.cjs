// Driven by TestGoalDecisionBrowser, with no real DNS, listener or credentials.
// Never print URLs/form data/DOM from a failure: a confirm form is ephemeral.
const {chromium} = require('playwright');
const readline = require('node:readline');
const path = require('node:path');
const assert = require('node:assert/strict');
const pending = new Map();
let seq = 0, phase = 'init', browser;
const rpc = payload => new Promise(resolve => {
  const id = ++seq;
  pending.set(id, resolve);
  process.stdout.write(`${JSON.stringify({id, ...payload})}\n`);
});
const lines = readline.createInterface({input: process.stdin});
lines.once('line', async seedLine => {
  const seed = JSON.parse(seedLine);
  lines.on('line', line => {
    const m = JSON.parse(line);
    pending.get(m.id)?.(m.result);
    pending.delete(m.id);
  });
  try {
    const mobile = process.argv[2].endsWith('mobile');
    const attention = process.argv[2].startsWith('attention');
    const backlog = process.argv[2].startsWith('backlog');
    browser = await chromium.launch({
      executablePath: process.env.CHROMIUM || undefined,
      args: ['--host-resolver-rules=MAP * ~NOTFOUND']
    });
    const page = await browser.newPage({
      viewport: mobile ? {width: 390, height: 844} : {width: 1280, height: 960},
      isMobile: mobile,
      hasTouch: mobile,
      colorScheme: 'light',
      serviceWorkers: 'block'
    });
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on('pageerror', () => errors.push('page error'));
    page.on('console', m => {
      if (/content security policy/i.test(m.text())) errors.push('CSP');
    });
    await page.addInitScript(() => localStorage.setItem('qm_inbox_layout_v1', 'inbox'));
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('WebAuthn.enable');
    const {authenticatorId} = await cdp.send('WebAuthn.addVirtualAuthenticator', {
      options: {
        protocol: 'ctap2',
        transport: 'internal',
        hasUserVerification: true,
        isUserVerified: true,
        automaticPresenceSimulation: true
      }
    });
    await cdp.send('WebAuthn.addCredential', {
      authenticatorId,
      credential: {
        credentialId: seed.id,
        isResidentCredential: false,
        rpId: seed.rp,
        privateKey: seed.key,
        signCount: 0
      }
    });
    let answers = 0, challenges = 0, clears = 0, lastRoute = 'none';
    const closeAttempts = [];
    const safePost = new Set(['/desk/tasks/resolve', '/desk/auth/assertion/options', '/desk/catchup/clear']);
    await page.route('**/*', async route => {
      const req = route.request(), url = new URL(req.url());
      if (url.origin !== seed.origin) return route.abort();
      if (url.pathname === '/desk/activity/sessions/stream') {
        // The pipe harness is request/response only. A finite SSE greeting
        // lets the panel fall back to polling instead of occupying the one
        // synchronous fixture request loop for the stream's lifetime.
        return route.fulfill({
          status: 200,
          contentType: 'text/event-stream; charset=utf-8',
          body: 'retry: 5000\n\n'
        });
      }
      if (req.method() === 'POST') {
        // No Close request ever reaches a writer. Only the marked answer
        // goes through the canonical handler on the disposable fixture.
        if (attention && url.pathname === '/desk/close') {
          const {bead, reason} = req.postDataJSON();
          closeAttempts.push({bead, reason});
          return route.fulfill({status: 503, json: {error: 'Sample close unavailable'}});
        }
        if (url.pathname.startsWith('/tap/'))
          answers++;
        else if (!safePost.has(url.pathname)) {
          errors.push('unexpected POST');
          return route.abort();
        }
        if (url.pathname === '/desk/auth/assertion/options') challenges++;
        if (url.pathname === '/desk/catchup/clear') clears++;
      }
      const headers = await req.allHeaders();
      delete headers['accept-encoding'];
      if (backlog && req.method() === 'POST' && url.pathname.startsWith('/tap/')) lastRoute = 'tap start';
      if (backlog && url.pathname === '/desk.json') lastRoute = 'desk start';
      const res = await rpc({
        method: req.method(),
        path: url.pathname + url.search,
        headers,
        body: req.postData() || ''
      });
      if (backlog && req.method() === 'POST' && url.pathname.startsWith('/tap/')) {
        lastRoute = `tap ${res.status} ${res.headers?.['X-Quartermaster-Tap-Outcome'] || 'no outcome'}`;
      }
      if (backlog && url.pathname === '/desk.json') lastRoute = 'desk response';
      await route.fulfill(res);
      if (backlog && req.method() === 'POST' && url.pathname.startsWith('/tap/')) lastRoute += ' fulfilled';
      if (backlog && url.pathname === '/desk.json') lastRoute = 'desk fulfilled';
    });
    phase = 'initial activity';
    const route = `/desk?scope=${attention ? 'attention' : backlog ? 'all' : 'goals'}&order=created-asc#activity`;
    await page.goto(seed.origin + route);
    const row = page.locator('[data-goal-row="sample-choice"]');
    const marked = row.locator('.marker[data-review-kind="marked-question"]');
    const dialog = page.getByRole('dialog');
    const close = dialog.getByRole('button', {name: 'Close', exact: true});
    if (!backlog) {
      await marked.waitFor();
      const markers = page.locator('.trail');
      assert.equal(
          await markers.evaluateAll(
              nodes => nodes.some(
                  n => /\/tap\/|webauthn_(assertion|challenge)|data-webauthn-token/.test(
                      n.outerHTML))),
          false);
    }
    if (backlog) {
      phase = 'backlog questions scope sheet';
      const questionsRoute = '/desk?scope=questions#activity';
      await page.goto(seed.origin + questionsRoute);
      await page.locator('#questions').getByRole('link', {name: /^2\. Alpine/}).first().click();
      const scopeSheet = page.locator('dialog.qm-backlog-decision');
      await scopeSheet.getByRole('button', {name: 'Submit 2', exact: true}).waitFor();
      assert.equal(
          await page.evaluate(() => location.pathname + location.search + location.hash), questionsRoute);
      await scopeSheet.getByRole('button', {name: 'Close', exact: true}).click();
      assert.equal(await scopeSheet.evaluate(e => e.open), false);
      assert.equal(answers, 0);
      await page.goto(seed.origin + route);
      phase = 'backlog queue progress';
      const queue = page.locator('#catchup-actions');
      const progress = queue.locator('.catchup-progress');
      await queue.scrollIntoViewIfNeeded();
      await progress.waitFor();
      phase = 'backlog queue total';
      const initialProgress = await progress.innerText();
      const totalMatch = initialProgress.match(/of (\d+) in queue/);
      assert.ok(totalMatch);
      const initialTotal = Number(totalMatch[1]);
      assert.ok(initialTotal >= 2);
      const current = () => queue.locator('.catchup-current');
      const selectSample = async () => {
        phase = 'backlog queue read current';
        const currentTask = await current().getAttribute('data-catchup-task');
        if (currentTask === 'sample-choice') return;
        phase = 'backlog queue open list';
        const list = queue.locator('details.catchup-queue-list');
        if (!(await list.evaluate(e => e.open))) await list.locator('summary').click();
        phase = 'backlog queue choose sample';
        await list.locator('button[data-catchup-task="sample-choice"]').click();
        phase = 'backlog queue confirm sample';
        assert.equal(await current().getAttribute('data-catchup-task'), 'sample-choice');
      };
      phase = 'backlog queue select sample';
      await selectSample();
      phase = 'backlog later navigation';
      await current().getByRole('button', {name: 'Later', exact: true}).click();
      assert.notEqual(await current().getAttribute('data-catchup-task'), 'sample-choice');
      await selectSample();

      phase = 'backlog side sheet';
      await current().getByRole('link', {name: /^2\. Alpine/}).click();
      const sheet = page.locator('dialog.qm-backlog-decision');
      await sheet.waitFor();
      const submit = sheet.getByRole('button', {name: 'Submit 2', exact: true});
      await submit.waitFor();
      phase = 'backlog side sheet route';
      assert.equal(
          await page.evaluate(() => location.pathname + location.search + location.hash), route);
      phase = 'backlog side sheet choice';
      assert.equal(await sheet.locator('input[name="choice"][value="2"]').isChecked(), true);
      phase = 'backlog side sheet text';
      assert.match(await sheet.locator('pre').innerText(), /Which cover should the sample use\?/);
      phase = 'backlog side sheet geometry';
      const sheetBox = await sheet.boundingBox(), viewport = page.viewportSize();
      if (process.env.GOAL_DECISION_ARTIFACT_DIR) {
        await page.screenshot({
          path: path.join(
              process.env.GOAL_DECISION_ARTIFACT_DIR,
              mobile ? 'backlog-mobile.png' : 'backlog-desktop.png'),
          animations: 'disabled'
        });
      }
      if (mobile) {
        assert.ok(Math.abs(sheetBox.y + sheetBox.height - viewport.height) < 2);
        assert.ok(Math.abs(sheetBox.width - viewport.width) < 2);
      } else {
        assert.ok(Math.abs(sheetBox.x + sheetBox.width - viewport.width) < 2);
        assert.ok(Math.abs(sheetBox.height - viewport.height) < 2);
      }
      await sheet.locator('textarea[name="text"]').fill('Use the captioned sample.');
      phase = 'backlog cancel verification';
      await submit.click();
      await sheet.getByRole('button', {name: 'Change answer', exact: true}).click();
      assert.equal(answers, 0);
      assert.equal((await rpc({control: 'state'})).spends, 0);
      phase = 'backlog passkey submit again';
      await submit.click();
      phase = 'backlog passkey verify prompt';
      const verify = sheet.getByRole('button', {name: /Verify with passkey: Submit 2/});
      await verify.waitFor();
      phase = 'backlog passkey verify click';
      await verify.click();
      phase = 'backlog passkey recorded';
      try {
        await sheet.getByText('Decision recorded', {exact: true}).waitFor();
      } catch (err) {
        if (process.env.GOAL_DECISION_ARTIFACT_DIR) {
          await page.screenshot({path: path.join(process.env.GOAL_DECISION_ARTIFACT_DIR, 'backlog-passkey-timeout.png'), animations: 'disabled'});
        }
        phase = `backlog recorded ${lastRoute}`;
        throw err;
      }
      assert.equal(answers, 1);
      assert.equal(challenges, 2);
      assert.equal((await rpc({control: 'state'})).recorded, true);
      await page.waitForFunction(total => {
        const p = document.querySelector('#catchup-actions .catchup-progress');
        return p && p.textContent.includes(`of ${total} in queue`) &&
            p.textContent.includes('1 cleared this session');
      }, initialTotal - 1);
      assert.notEqual(await current().getAttribute('data-catchup-task'), 'sample-choice');
      await sheet.getByRole('button', {name: 'Close', exact: true}).click();
      assert.equal(await sheet.evaluate(e => e.open), false);

      phase = 'backlog mark caught up click';
      const clear = page.locator('#catchup-clear');
      await clear.scrollIntoViewIfNeeded();
      await clear.click();
      phase = 'backlog mark caught up state';
      let caughtUp = false;
      for (let i = 0; i < 50 && !caughtUp; i++) {
        caughtUp = (await rpc({control: 'state'})).caught_up === true;
        if (!caughtUp) await page.waitForTimeout(100);
      }
      assert.equal(caughtUp, true);
      phase = 'backlog mark caught up refresh';
      await page.waitForFunction(() => {
        const button = document.querySelector('#catchup-clear');
        return button && !button.disabled &&
            !(document.querySelector('#catchup-changes')?.textContent.trim()) &&
            !(document.querySelector('#catchup-decided')?.textContent.trim());
      });
      assert.equal(clears, 1);
      assert.equal(
          await page.evaluate(() => location.pathname + location.search + location.hash), route);
      assert.deepEqual(errors, []);
      return;
    }
    phase = 'ordinary refusal';
    const ordinary = page.locator('[data-goal-row="sample-legacy"] button[data-kind="decision"]');
    await ordinary.focus();
    await page.keyboard.press('Space');
    await dialog.getByText(/no independently verifiable issuance/).waitFor();
    assert.equal(await dialog.locator('form').count(), 0);
    await page.keyboard.press('Escape');
    assert.equal(await ordinary.evaluate(e => e === document.activeElement), true);
    phase = 'run is read only';
    await page.locator('[data-goal-row="sample-run"] [data-review-kind="run"]').click();
    await dialog.getByText(/RUN instructions are never executed/).waitFor();
    assert.equal(await dialog.locator('form, a').count(), 0);
    await close.click();
    phase = 'exact plan';
    await row.locator('.marker[data-review-kind="plan"]').click();
    const handoff = dialog.getByRole('link', {name: 'Review this checked plan'});
    await handoff.waitFor();
    assert.match(await handoff.getAttribute('href'), /^\/desk\/plan\/[a-f0-9]{64}$/);
    assert.equal(await dialog.locator('form').count(), 0);
    await close.click();
    phase = 'cancel pointer gesture';
    await marked.scrollIntoViewIfNeeded();
    const bounds = await marked.boundingBox();
    const pt = {x: bounds.x + 6, y: bounds.y + bounds.height / 2};
    if (mobile) {
      await cdp.send('Input.dispatchTouchEvent', {type: 'touchStart', touchPoints: [pt]});
      await cdp.send(
          'Input.dispatchTouchEvent', {type: 'touchMove', touchPoints: [{x: pt.x + 22, y: pt.y}]});
      await cdp.send('Input.dispatchTouchEvent', {type: 'touchCancel', touchPoints: []});
    } else {
      await page.mouse.move(pt.x, pt.y);
      await page.mouse.down();
      await page.mouse.move(pt.x + 22, pt.y);
      await page.mouse.up();
    }
    await page.waitForTimeout(600);
    assert.equal(await dialog.isVisible(), false);
    phase = 'denied viewer';
    await rpc({control: 'deny'});
    await marked.click();
    await dialog.getByText(/no longer available/).waitFor();
    assert.equal(await dialog.locator('form').count(), 0);
    await close.click();
    await rpc({control: 'allow'});
    phase = 'stale (identical wording reissued)';
    await rpc({control: 'reissue'});
    await marked.click();
    await dialog.getByText(/no longer available/).waitFor();
    assert.equal(await dialog.locator('form').count(), 0);
    await close.click();
    await page.reload();
    const cards = page.locator('#questions-list');
    const targetCard = cards.locator('[data-question-bead="sample-choice"]');
    const otherCard = cards.locator('[data-question-bead="sample-legacy"]');
    const draft = otherCard.locator('[data-close-reason-input]');
    const panel = cards.locator('[data-inline-close-panel][data-close-bead="sample-choice"]');
    const reason = panel.locator('[data-close-reason-input]');
    const submit = panel.locator('[data-close-confirm]');
    const cancel = panel.locator('[data-close-cancel]');
    const failure = panel.getByText('Sample close unavailable', {exact: true});
    let oldLinks;
    if (attention) {
      const oldRevision = await marked.getAttribute('data-review-revision');
      assert.equal(await targetCard.getAttribute('data-question-revision'), oldRevision);
      oldLinks = await targetCard.evaluateHandle(
          card => new Set([...card.querySelectorAll('a[href^="/tap/"]')].map(a => a.href)));
      assert.ok(await oldLinks.evaluate(links => links.size > 0));
      await targetCard.locator('button[data-close-bead]').click();
      await reason.fill('Keep this separate draft.');
      await otherCard.locator('[data-close-bead]').click();
      await draft.fill('Keep this unrelated draft.');
      assert.match(await page.locator('#questions .sec-head h2').innerText(), /\(3\)/);
    }
    phase = 'open exact current form';
    if (mobile) {
      await marked.scrollIntoViewIfNeeded();
      const b = await marked.boundingBox();
      const point = {x: b.x + b.width / 2, y: b.y + b.height / 2};
      await cdp.send('Input.dispatchTouchEvent', {type: 'touchStart', touchPoints: [point]});
      await dialog.waitFor();
      await cdp.send('Input.dispatchTouchEvent', {type: 'touchEnd', touchPoints: []});
    } else {
      await marked.focus();
      await page.keyboard.press('Enter');
    }
    const choice = dialog.getByRole('radio', {name: 'Answer 2. Alpine'});
    await choice.waitFor();
    assert.equal(await dialog.locator('input:checked').count(), 0);
    assert.match(await dialog.locator('pre').innerText(), /Recommendation: 2/);
    assert.match(await dialog.locator('pre').innerText(), /first page/);
    assert.equal(answers, 0);
    assert.equal(challenges, 0);
    assert.equal((await rpc({control: 'state'})).spends, 0);
    phase = 'outside dismiss';
    await page.mouse.click(2, 2);
    assert.equal(await dialog.isVisible(), false);
    assert.equal(await marked.evaluate(e => e === document.activeElement), true);
    phase = 'review choice';
    if (mobile)
      await marked.tap();
    else
      await marked.click();
    await choice.waitFor();
    await choice.check();
    await dialog.locator('textarea').fill('Use the captioned sample.');
    const box = await dialog.boundingBox(), viewport = page.viewportSize();
    assert.ok(box.y >= -1 && box.y + box.height <= viewport.height + 1);
    if (mobile)
      assert.ok(Math.abs(box.y + box.height - viewport.height) < 2);
    else {
      const anchor = await marked.boundingBox();
      assert.ok(
          Math.min(
              Math.abs(box.x - anchor.x - anchor.width), Math.abs(anchor.x - box.x - box.width)) <
          16);
    }
    if (!attention && process.env.GOAL_DECISION_ARTIFACT_DIR) {
      await page.screenshot({
        path: path.join(
            process.env.GOAL_DECISION_ARTIFACT_DIR,
            mobile ? 'decision-mobile.png' : 'decision-desktop.png'),
        animations: 'disabled'
      });
    }
    phase = 'cancel verification';
    const confirm = dialog.getByRole('button', {name: 'Confirm: Answer 2. Alpine'});
    await confirm.click();
    await dialog.getByRole('button', {name: 'Change answer'}).click();
    assert.equal(answers, 0);
    assert.equal((await rpc({control: 'state'})).spends, 0);
    phase = 'canonical per-choice passkey';
    const before = await page.evaluate(() => scrollY);
    if (mobile) {
      await dialog.getByRole('radio', {name: 'Send free-text answer'}).check();
      await dialog.getByRole('button', {name: 'Confirm: Send free-text answer'}).click();
    } else
      await confirm.click();
    await dialog.getByRole('button', {name: /Verify with passkey:/}).click();
    if (process.env.GOAL_DECISION_POSTCOMMIT_TEST === 'unknown') {
      await dialog.getByText(/No confirmed outcome received/).waitFor();
      assert.equal(await dialog.locator('form').count(), 0);
      if (attention)
        assert.equal(
            await targetCard.count(), 1);  // unconfirmed: do not infer which card to retire
      assert.equal((await rpc({control: 'state'})).recorded, true);
      assert.equal(answers, 1);
      assert.deepEqual(errors, []);
      return;
    }
    await dialog.getByRole('heading', {name: 'Answer recorded'}).waitFor();
    if (process.env.GOAL_DECISION_POSTCOMMIT_TEST === 'warning')
      await dialog.getByText(/task could not be reread; worker not prompted/).waitFor();
    await dialog.getByRole('button', {name: 'Close'}).click();
    const checkAttention = async () => {
      assert.equal(await targetCard.count(), 0);
      assert.equal(
          await cards.evaluate(
              (list, links) => [...list.querySelectorAll('a')].some(a => links.has(a.href)),
              oldLinks),
          false);
      assert.equal(await draft.inputValue(), 'Keep this unrelated draft.');
      assert.equal(await cards.locator('[data-question-bead]').count(), 2);
      assert.match(await page.locator('#questions .sec-head h2').innerText(), /\(2\)/);
      assert.equal(await page.locator('#qm-questions-count').textContent(), '2');
      assert.equal(
          await page.locator('#qm-sidebar-toggle-badge').textContent(),
          '3');  // two questions plus the plan
      assert.equal(await page.locator('[data-tab-target="inbox"] .tab-badge').textContent(), '3');
      assert.equal(await row.locator('[data-review-kind="plan"]').count(), 1);
    };
    if (attention) await checkAttention();
    phase = 'updated row';
    await marked.waitFor({state: 'detached'});
    phase = 'updated task status';
    assert.equal(await row.locator('.state').innerText(), 'in progress');
    assert.equal(
        await page.evaluate(() => location.pathname + location.search + location.hash), route);
    phase = 'restored row focus';
    assert.equal(
        await row.locator('.ga-row-summary').evaluate(e => e === document.activeElement), true);
    phase = 'preserved scroll';
    const {y, maxY} = await page.evaluate(
        () => ({y: scrollY, maxY: document.documentElement.scrollHeight - innerHeight}));
    assert.ok(Math.abs(y - Math.min(before, maxY)) < 3);
    assert.equal(answers, 1);
    if (attention) {
      phase = 'same-card close after answer';
      assert.equal(await reason.inputValue(), 'Keep this separate draft.');
      assert.equal(closeAttempts.length, 0);
      if (mobile) {
        await submit.tap();
      } else {
        await reason.focus();
        await page.keyboard.press('Enter');
        assert.ok(await submit.evaluate(btn => btn === document.activeElement));
        assert.equal(closeAttempts.length, 0);
        await page.keyboard.press('Space');
      }
      phase = 'same-card close 503 recovery';
      await failure.waitFor();
      assert.ok(await reason.isEditable());
      assert.equal(await reason.inputValue(), 'Keep this separate draft.');
      assert.equal(await submit.innerText(), 'Confirm Close');
      assert.ok(await submit.isEnabled());
      assert.ok(await cancel.isEnabled());
      await checkAttention();
      if (process.env.GOAL_DECISION_ARTIFACT_DIR) {
        await panel.screenshot({
          path: path.join(
              process.env.GOAL_DECISION_ARTIFACT_DIR,
              mobile ? 'close-recovery-mobile.png' : 'close-recovery-desktop.png'),
          animations: 'disabled'
        });
      }
      phase = 'same-card edit and explicit retry';
      if (mobile) {
        await reason.fill('Edited sample reason.');
      } else {
        assert.ok(await reason.evaluate(input => input === document.activeElement));
        await page.keyboard.press('Control+a');
        await page.keyboard.type('Edited sample reason.');
      }
      assert.equal(await failure.count(), 0);
      assert.equal(closeAttempts.length, 1);
      if (mobile) {
        await submit.tap();
      } else {
        await page.keyboard.press('Enter');
        await page.keyboard.press('Enter');
      }
      await failure.waitFor();
      assert.deepEqual(closeAttempts, [
        {bead: 'sample-choice', reason: 'Keep this separate draft.'},
        {bead: 'sample-choice', reason: 'Edited sample reason.'}
      ]);
      phase = 'same-card cancel after retry';
      if (mobile) {
        await cancel.tap();
      } else {
        assert.ok(await reason.evaluate(input => input === document.activeElement));
        await page.keyboard.press('Escape');
      }
      assert.ok(
          await page.locator('#questions .sec-head h2').evaluate(h => h === document.activeElement));
      assert.equal(await panel.count(), 0);
      assert.equal(await cards.getByText(/Your separate close draft/).count(), 0);
      assert.equal(closeAttempts.length, 2);
      assert.equal(answers, 1);
      await checkAttention();
    }
    phase = 'outcome counters';
    assert.equal(challenges, 2);
    assert.equal((await rpc({control: 'state'})).recorded, true);
    assert.deepEqual(errors, []);
  } catch (err) {
    process.stderr.write(`synthetic browser failed during ${phase} (${err.name})\n`);
    process.exitCode = 1;
  } finally {
    if (browser) await browser.close();
    lines.close();
    process.stdin.unref();
  }
});
