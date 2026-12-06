// Live test of the Go server: no request interception. Usage: node tests/test_go_live.cjs http://127.0.0.1:PORT
// (tests/run_go_live.sh builds a fixture database, starts the Go binary on it with NETPROBE_TEST_MODE=1 and runs this).
const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const base = process.argv[2] || process.env.NETPROBE_URL;
if (!base) throw new Error('usage: node tests/test_go_live.cjs <base url>');
// page.waitForFunction does not wait for an async predicate (the Promise counts as true), so poll from here.
async function until(page, predicate, what, timeout = 10000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    if (await page.evaluate(predicate)) return;
    await page.waitForTimeout(100);
  }
  throw new Error('timed out waiting for: ' + what);
}

(async () => {
  const browser = await chromium.launch({headless: true, ...(process.env.CHROME_PATH ? {executablePath: process.env.CHROME_PATH} : {})});
  try {
    const page = await browser.newPage({reducedMotion: 'reduce', viewport: {width: 1400, height: 1000}});
    const errors = [], failed = [];
    page.on('pageerror', e => errors.push('pageerror: ' + e.message));
    page.on('console', m => { if (m.type() === 'error') errors.push('console: ' + m.text()); });
    page.on('response', r => { if (r.status() >= 500) failed.push(r.status() + ' ' + r.url()); });
    await page.goto(base + '/', {waitUntil: 'networkidle'});
    await page.waitForFunction(() => document.querySelector('#scoreValue')?.textContent.trim().match(/\d/), null, {timeout: 20000});
    const hosts = await page.evaluate(async () => (await (await fetch('/api/targets/recent?range=86400')).json()).data.length);
    assert.ok(hosts > 0, 'the fixture has targets');
    for (const style of ['netprobe', 'unifi', 'control']) {
      await page.selectOption('#styleSelect', style);
      await page.waitForTimeout(500);
      assert.equal(await page.evaluate(() => document.querySelectorAll('canvas, svg path').length > 0), true, style + ': charts drawn');
      assert.ok((await page.locator('body').innerText()).length > 200, style + ': page has content');
    }
    await page.selectOption('#styleSelect', 'netprobe');
    await page.click('#langSeg [data-lang="en"]');
    await page.waitForTimeout(300);
    assert.match(await page.locator('#refreshBtn').innerText(), /Refresh/i, 'EN');
    await page.click('#langSeg [data-lang="ru"]');
    await page.waitForTimeout(300);
    assert.match(await page.locator('#refreshBtn').innerText(), /Обновить/, 'RU');
    // settings: change a threshold and read it back from the server
    await page.evaluate(() => { document.querySelector('#alertSettings').open = true; });
    await page.waitForSelector('#settingsFields:not([disabled])', {timeout: 10000});
    await page.fill('#loss_pct', '7');
    await page.click('#settingsForm button[type=submit]');
    await until(page, async () => { const s = await (await fetch('/api/settings')).json(); return (s.settings?.loss_pct ?? s.loss_pct) === 7; }, 'the threshold is saved');
    // backup: create one and see it listed
    await page.waitForSelector('#bkCreate:not([disabled])', {timeout: 10000});
    await page.click('#bkCreate');
    await until(page, async () => { const b = await (await fetch('/api/backups')).json(); return b.backups.length >= 1 && !b.running; }, 'the backup is listed', 30000);
    const dl = await page.evaluate(async () => { const b = (await (await fetch('/api/backups')).json()).backups[0];
      const r = await fetch('/api/backups/' + b.name); return [r.status, (await r.arrayBuffer()).byteLength, b.bytes]; });
    assert.equal(dl[0], 200); assert.equal(dl[1], dl[2], 'the download is the whole file');
    assert.deepEqual(failed, [], 'no 5xx answers');
    assert.deepEqual(errors, [], 'no console errors');
    console.log('go live: PASS');
  } finally { await browser.close(); }
})().catch(e => { console.error('go live: FAIL', e.message); process.exit(1); });
