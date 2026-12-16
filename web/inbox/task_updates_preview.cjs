// Render the production Desk page and read projection with synthetic fixtures
// only. Every HTTP request is intercepted, including authenticated task links.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

(async () => {
  const dir = process.argv[2];
  const html = fs.readFileSync(path.join(dir,'all.html'),'utf8');
  assert.ok(html.includes('nonce="synthetic-fixture"') && html.includes('qm-task-updates-v1'));
  const view = JSON.parse(fs.readFileSync(path.join(dir,'updates.json'),'utf8'));
  const browser = await chromium.launch({executablePath: process.env.CHROMIUM});
  try {
    for (const [device,width,height] of [['desktop',1280,960],['mobile',390,844]]) {
      const page = await browser.newPage({viewport:{width,height}, isMobile:device==='mobile', hasTouch:device==='mobile', timezoneId:'UTC'});
      let live = false, denied = false, polls = 0, loads = 0;
      const errors=[]; page.on('pageerror', e=>errors.push(e.message));
      await page.clock.install();
      await page.addInitScript(()=>localStorage.setItem('qm_inbox_layout_v1','inbox'));
      await page.route('**/*', route => {
        const url = new URL(route.request().url()); assert.equal(url.origin,'http://fixture.test');
        if (url.pathname === '/desk') { loads++; return route.fulfill({contentType:'text/html',body:html}); }
        if (url.pathname === '/desk.json' && url.searchParams.get('view')==='task-updates') {
          assert.equal(route.request().method(),'GET'); polls++;
          return route.fulfill({status:denied?403:200,json:denied?{error:'denied'}:live?view:{...view,updates:[],latest_seq:'0'}});
        }
        if (url.pathname.startsWith('/desk/tasks/') && route.request().method()==='GET') return route.fulfill({contentType:'text/html',body:'<h1>Synthetic authenticated task</h1>'});
        return route.fulfill({json:{ok:true,alive:false,events:[],tasks:{}}});
      });
      await page.goto('http://fixture.test/desk#activity');
      const panel=page.locator('#task-updates'),toggle=panel.locator(':scope > summary');
      assert.equal(polls,0); await toggle.click();
      await panel.getByText('No recent updates.',{exact:true}).waitFor();
      live=true; await page.clock.fastForward(21000);
      await panel.getByRole('heading',{name:'Attention requested'}).waitFor();
      assert.equal(loads,1,'live update required a page navigation');
      assert.equal(await panel.locator('li').count(),3,'roll up the two routine changes to the same task');
      assert.match(await panel.innerText(),/4 unread/);
      assert.equal(await panel.getByRole('link',{name:'demo-choice'}).getAttribute('href'),'/desk/tasks/demo-choice');
      assert.match(await panel.innerText(),/Private desktop: off/);
      assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true);
      await panel.scrollIntoViewIfNeeded(); await page.screenshot({path:path.join(dir,`updates-${device}.png`),animations:'disabled'});
      await panel.getByRole('button',{name:'Mark catch-up read'}).click();
      await page.reload(); await panel.getByText('Task updates · 0 unread',{exact:true}).waitFor();
      assert.equal(await panel.locator('li').count(),3);
      const initial = view.desktop;
      view.desktop='queued'; await page.clock.fastForward(21000);
      await panel.getByText(/waiting for dispatch/).waitFor();
      view.desktop='unconfirmed'; await page.clock.fastForward(21000);
      await panel.getByText(/last delivery unconfirmed/).waitFor();
      assert.doesNotMatch(await panel.innerText(),/last submission accepted|no action requested/i);
      view.desktop=initial;
      const saved=await page.evaluate(()=>JSON.stringify(localStorage));
      assert.doesNotMatch(saved,/demo-choice|demo-check|Decision requested|private prompt/);
      denied=true; await page.clock.fastForward(21000);
      await panel.getByText(/Access unavailable/).waitFor(); assert.equal(await panel.locator('li').count(),0);
      const count=polls; await page.clock.fastForward(60000); assert.equal(polls,count);
      denied=false; await page.reload(); await panel.getByRole('link',{name:'demo-choice'}).click();
      assert.equal(new URL(page.url()).pathname,'/desk/tasks/demo-choice'); assert.deepEqual(errors,[]);
      await page.close();
      console.log(`${device}: live catch-up, rollup, durable read marker, denied reconnect and task navigation passed`);
    }
  } finally { await browser.close(); }
})().catch(e=>{console.error(e); process.exitCode=1;});
