// Offline only: use HTML returned by TestGoalSearchDesk for each GET.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const {chromium} = require('playwright');

(async () => {
  const dir = process.argv[2];
  const pages = JSON.parse(fs.readFileSync(path.join(dir, 'search.json'), 'utf8'));
  const origin = 'https://desk.example.test';
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM || undefined,
    args: ['--host-resolver-rules=MAP * ~NOTFOUND']
  });
  try {
    for (const mobile of [false, true]) {
      const name = mobile ? 'mobile' : 'desktop';
      const page = await browser.newPage({
        viewport: mobile ? {width: 390, height: 844} : {width: 1280, height: 960},
        isMobile: mobile, hasTouch: mobile, serviceWorkers: 'block', colorScheme: 'light'
      });
      page.setDefaultTimeout(4000);
      const failures = [];
      page.on('pageerror', e => failures.push(e.message));
      page.on('console', m => {
        if (/content security policy/i.test(m.text())) failures.push('CSP');
      });
      await page.addInitScript(() => localStorage.setItem('qm_inbox_layout_v1', 'inbox'));
      await page.route('**/*', route => {
        const req = route.request(), u = new URL(req.url());
        if (u.origin !== origin || (req.method() !== 'GET' && u.pathname !== '/desk/tasks/resolve') ||
            u.pathname.startsWith('/tap/') || u.search.includes('discard')) {
          failures.push('unexpected request');
          return route.abort();
        }
        if (req.isNavigationRequest()) {
          const v = u.searchParams;
          for (const [k, val] of [...v]) {
            if (!val || (k === 'order' && val === 'updated-desc')) v.delete(k);
          }
          v.sort();
          const key = u.pathname + u.search;
          if (!pages[key]) {
            failures.push('unmatched fixture route');
            return route.fulfill({status: 404, body: 'No fixture'});
          }
          return route.fulfill({contentType: 'text/html', body: pages[key]});
        }
        return route.fulfill({json: {alive: false, ok: true, tasks: {}, events: []}});
      });
      await page.goto(origin + '/desk#activity');
      const box = page.getByRole('searchbox', {name: 'Find a task or decision'});
      const hits = page.locator('.ga-find-hit');
      const search = async text => {
        await box.fill(text);
        if (mobile) await page.getByRole('button', {name: 'Search', exact:true}).tap();
        else await box.press('Enter');
        await page.locator('[data-scope="find"]').waitFor();
      };
      assert.equal(await page.locator('[data-goal-row="guide-ash7"]').count(), 0);
      assert.equal(await page.locator('[data-goal-row]').count(), 32);
      await search('ash7');
      assert.deepEqual(await hits.locator('code').allTextContents(), ['atlas-ash7','guide-ash7','proof-ash7']);
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false);
      await page.screenshot({path: path.join(dir, `search-${name}.png`), animations:'disabled'});
      await page.locator('select[name=state]').selectOption('closed');
      await search('proof-ash7');
      assert.match(await page.locator('.ga-find-hidden').innerText(), /1 visible match hidden/);
      await page.getByText('Show matches without filters').click();
      assert.equal(await hits.locator('code').innerText(), 'proof-ash7');
      await search('guide-ash7');
      assert.match(await hits.innerText(), /Exact task ID/);
      await search(origin + '/desk/tasks/guide-ash7?discard=true#discard');
      assert.match(await hits.innerText(), /Exact task URL/);
      assert.equal(await box.inputValue(), '/desk/tasks/guide-ash7');
      await search('https://other.example.test/desk/tasks/guide-ash7');
      await page.getByText(/Not a local Desk task URL/).waitFor();
      assert.equal(await hits.count(), 0);
      await search('cover illustration');
      assert.equal(await hits.count(), 1);
      await search('Cedar grove');
      assert.equal(await hits.locator('details').count(), 1);
      assert.equal(await hits.getByText(/Cedar grove/).isVisible(), true);
      assert.equal(await hits.locator('a.opt-btn').last().getAttribute('href'), '/tap/synthetic-second');
      assert.equal(await hits.locator('a[href^="/desk/plan/"]').count(), 0);
      // Check the actual destinations without opening a confirmation.
      const plans = hits.locator('a[href^="/desk/plan/"]');
      const paths = () => plans.evaluateAll(links => links.map(a => a.getAttribute('href')));
      const first = '/desk/plan/' + 'a'.repeat(64), second = '/desk/plan/' + 'b'.repeat(64);
      await search('Decision');
      assert.equal(await hits.count(), 2);
      for (const id of ['guide-ash7', 'shared']) {
        const hit = hits.filter({has: page.locator(`[data-question-bead="${id}"]`)});
        assert.equal(await hit.locator('.sub code').first().textContent(), id);
        const summary = hit.locator('summary').filter({hasText: /^Question$/});
        if (mobile) await summary.tap();
        else await summary.press('Enter');
        const links = hit.locator('a[href^="/tap/"]');
        assert.equal(await links.last().isVisible(), true);
        assert.deepEqual(await links.evaluateAll(as => as.map(a => a.getAttribute('href'))),
          ['first', 'second', 'text'].map(suffix => `/tap/synthetic-${id}-${suffix}`));
        assert.equal(await hit.locator('a[href^="/desk/plan/"]').count(), id === 'shared' ? 2 : 0);
      }
      assert.deepEqual(await paths(), [first, second]);
      assert.doesNotMatch((await hits.allTextContents()).join(' '), /transcript-canary|command-canary/);
      await search('Plan decision');
      assert.equal(await hits.locator('a[href^="/tap/"]').count(), 0);
      assert.deepEqual(await paths(), [first, second]);
      await search('b'.repeat(12));
      assert.deepEqual(await paths(), [second]);
      for (const term of ['transcript-canary', 'command-canary']) {
        await search(term);
        assert.equal(await hits.count(), 0);
      }
      await search('Continue with sample');
      assert.equal(await hits.locator('a.opt-btn').getAttribute('href'), '/tap/synthetic-continue');
      assert.doesNotMatch(await hits.textContent(), /transcript-canary|command-canary/);
      await page.locator('select[name=state]').selectOption('blocked');
      await page.locator('select[name=goal]').selectOption('id:guide');
      await page.locator('select[name=order]').selectOption('created-asc');
      await page.getByLabel('Attention only').check();
      await search('typeset');
      assert.equal(await hits.count(), 32);
      await page.getByRole('link', {name:'Next →'}).click();
      assert.equal(await hits.count(), 8);
      await hits.first().locator('h3 a').click();
      await page.locator('.task-back-link').click();
      assert.equal(await hits.first().locator('code').innerText(), 'guide-33');
      assert.equal(await box.inputValue(), 'typeset');
      assert.equal(await page.locator('select[name=state]').inputValue(), 'blocked');
      assert.equal(await page.locator('select[name=goal]').inputValue(), 'id:guide');
      assert.equal(await page.locator('select[name=order]').inputValue(), 'created-asc');
      assert.equal(await page.getByLabel('Attention only').isChecked(), true);
      await page.getByRole('link', {name:'← Previous'}).click();
      assert.equal(await hits.first().locator('code').innerText(), 'guide-01');
      await page.evaluate(() => { location.hash = 'parked'; });
      await page.locator('#activity[data-scope="parked"] #parked[open]').waitFor();
      assert.equal(new URL(page.url()).search, '?order=created-asc&scope=parked');
      assert.deepEqual(failures, []);
      console.log(`${name}: lookup, filters, destinations and page/detail navigation passed`);
      await page.close();
    }
  } finally {
    await browser.close();
  }
})().catch(e => {console.error(e); process.exitCode = 1;});
