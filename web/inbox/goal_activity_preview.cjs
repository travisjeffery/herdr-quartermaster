// Offline smoke test and screenshots for the synthetic Go fixture only.
// See docs/goal-activity.md. Deliberately never connect to a running Desk.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

(async () => {
  const dir = process.argv[2];
  const scopes = ['all','attention','prompts','questions','plans','parked','fleet','in-progress','stale-triage','delegations'];
  const pages = new Map(scopes.map(s => [s,fs.readFileSync(path.join(dir, `${s}.html`), 'utf8')]));
  assert.ok([...pages.values()].every(p => p.includes('nonce="synthetic-fixture"')));
  const browser = await chromium.launch({executablePath: process.env.CHROMIUM || undefined});
  try {
    for (const [name, width, height] of [['desktop', 1280, 960], ['mobile', 390, 844]]) {
      const page = await browser.newPage({viewport: {width, height}, isMobile: name === 'mobile', hasTouch: name === 'mobile', colorScheme: 'light'});
      const violations = [];
      page.on('pageerror', error => violations.push(error.message));
      page.on('console', msg => { if (/content security policy/i.test(msg.text())) violations.push(msg.text()); });
      const writes = [];
      let live = false;
      let deliverResult;
      const firstResult = new Promise(resolve => { deliverResult = resolve; });
      await page.addInitScript(() => localStorage.setItem('qm_inbox_layout_v1','inbox'));
      await page.route('**/*', async route => {
        const url = new URL(route.request().url());
        if (url.origin !== 'http://fixture.test') throw Error(`external request: ${url.origin}`);
        if (route.request().method() !== 'GET' && url.pathname !== '/desk/tasks/resolve') writes.push(url.pathname);
        if (live && url.pathname === '/desk/snapshot') return route.fulfill({json:{ok:true,snapshot:{stream_id:'fixture-stream',cursor:'fixture-stream:1',status:{alive:true,phase:'idle'},events:[],inputs:[],handoff_refs:[]}}});
        if (live && url.pathname === '/desk/events') {
          await firstResult;
          const event = {kind:'handoff_refs',seq:2,stream_id:'fixture-stream',refs:[{kind:'delegation_done',id:'dlg-first-fixture',title:'First synthetic result',summary:'Fixture verified'}]};
          return route.fulfill({contentType:'text/event-stream',body:`event: handoff_refs\nid: fixture-stream:2\ndata: ${JSON.stringify(event)}\n\n`});
        }
        if (url.pathname === '/desk') return route.fulfill({contentType:'text/html',body:pages.get(url.searchParams.get('scope') || 'all')});
        if (['/desk/plan/synthetic-plan','/tap/fixture-choice'].includes(url.pathname)) return route.fulfill({contentType:'text/plain',body:'Synthetic confirmation destination'});
        return route.fulfill({contentType:'application/json', body:JSON.stringify({alive:false,ok:true,tasks:{},events:[]})});
      });
      await page.goto('http://fixture.test/desk#activity');
      assert.equal(await page.locator('.pane-fleet,#fleet-list,#in-progress-list,[data-tab-target=fleet]').count(),0);
      const task = page.locator('.task').filter({has: page.getByRole('heading', {name: 'Verify the examples'})});
      const prompt = task.getByRole('button', {name:'Prompt 1', exact:true});
      assert.equal(await task.getByRole('button', {name:'Prompt 2', exact:true}).count(), 0);
      await prompt.focus();
      await page.keyboard.press('Tab');
      const more = task.getByRole('button', {name:'Show 3 more events'});
      assert.equal(await more.evaluate(e => e.matches(':focus')), true);
      await page.keyboard.press('Space');
      await page.keyboard.press('Tab');
      await page.keyboard.press('Enter');
      const inspector = task.getByRole('status');
      assert.match(await inspector.innerText(), /Prompt 2 · 07 Apr 2026 · 09:12:00 UTC/);
      assert.match(await inspector.innerText(), /msg-000000000002/);
      const less = task.getByRole('button', {name:'Collapse timeline'});
      await less.press('Enter');
      assert.equal(await inspector.isVisible(), false);
      const decision = task.getByRole('button', {name:'Decision', exact:true});
      if (name === 'mobile') await decision.tap(); else await decision.click();
      const decisionPanel = page.getByRole('dialog');
      assert.match(await decisionPanel.innerText(), /07 Apr 2026 · 09:54:00 UTC/);
      assert.match(await decisionPanel.innerText(), /Choose the example to feature/);
      assert.equal(await decisionPanel.locator('form').count(), 0);
      await decisionPanel.getByRole('button',{name:'Close'}).click();
      await task.getByRole('button',{name:'Milestone · fixture',exact:true}).click();
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
      await page.evaluate(() => scrollTo(0, 0));
      await page.screenshot({path:path.join(dir, `${name}.png`),animations:'disabled'});
      await page.getByRole('navigation',{name:'Activity filters'}).getByRole('link',{name:'Attention needed'}).click();
      await page.getByText('Sample safety stop',{exact:true}).waitFor();
      await page.locator('#run-demo-examples').waitFor();
      const plan = page.getByRole('link',{name:'Review & Approve Plan'});
      assert.equal(await plan.getAttribute('href'),'/desk/plan/synthetic-plan');
      await page.evaluate(() => scrollTo(0, 0));
      await page.screenshot({path:path.join(dir, `${name}-attention.png`),animations:'disabled'});
      await plan.click();
      assert.equal(new URL(page.url()).pathname,'/desk/plan/synthetic-plan');
      for (const [hash,scope] of [['fleet','fleet'],['inbox','attention'],['run-demo-examples','questions'],['delegations','delegations']]) {
        await page.goto(`http://fixture.test/desk#${hash}`);
        await page.waitForURL(url => url.searchParams.get('scope') === scope);
        assert.equal(await page.locator('#activity').getAttribute('data-scope'),scope);
        assert.equal(await page.locator('#activity').isVisible(),true);
      }
      await page.goto('http://fixture.test/desk#parked');
      await page.waitForURL(url => url.searchParams.get('scope') === 'parked');
      assert.equal(await page.locator('#parked').evaluate(el => el.open),true);
      await page.goto('http://fixture.test/desk#prompts');
      const choice = page.getByRole('link',{name:'1. Use the first sample'});
      await choice.click();
      assert.equal(new URL(page.url()).pathname,'/tap/fixture-choice');
      // Exercise the authenticated GET redirect destination (asserted in Go)
      // with the exact fragment inherited by the browser from /inbox/.
      await page.goto('http://fixture.test/desk?scope=attention#run-demo-examples');
      await page.waitForURL(url => url.searchParams.get('scope') === 'questions' && url.hash === '#run-demo-examples');
      await page.locator('#run-demo-examples').waitFor();
      await page.goto('http://fixture.test/desk?scope=attention');
      assert.equal(await page.locator('#activity').getAttribute('data-scope'),'attention');

      // No attachment is uploaded or persisted. Canceling a cross-scope
      // navigation must leave the original live composer usable.
      await page.goto('http://fixture.test/desk#activity');
      const chat = page.locator(name === 'mobile' ? '[data-tab-target="desk"]' : '[data-layout-mode="chat"]');
      const attention = page.locator(name === 'mobile' ? '.mobile-tabs a' : '.controls a[href*="scope=attention"]');
      await chat.click();
      await page.locator('#desk-attach-input').setInputFiles({name:'draft-image.png',mimeType:'image/png',buffer:Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a1ioAAAAASUVORK5CYII=','base64')});
      const remove = page.getByRole('button',{name:'Remove draft-image.png'});
      await remove.waitFor();
      const blocked = page.waitForEvent('dialog',{timeout:5000});
      const navigation = attention.click({noWaitAfter:true});
      const dialog = await blocked;
      assert.equal(dialog.type(),'beforeunload');
      await dialog.dismiss();
      await navigation;
      assert.equal(new URL(page.url()).search,'');
      await remove.click();
      assert.equal(await remove.count(),0);
      live = true;
      await attention.click();
      const pending = page.locator('#delegations-pending');
      assert.equal(await pending.count(),1);
      assert.equal(await pending.isHidden(),true);
      await chat.click();
      assert.equal(await page.locator('#activity').isHidden(),true);
      // No hashchange: the link already equals location.href.
      await attention.click();
      await page.locator('#activity').waitFor();
      deliverResult();
      const ack = pending.locator('[data-desk-ack="dlg-first-fixture"]');
      await ack.waitFor();
      assert.equal(await ack.isEnabled(),true);
      assert.match(await pending.innerText(),/First synthetic result/);
      assert.deepEqual(writes,[]);
      assert.deepEqual(violations, []);
      await page.close();
    }
  } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
