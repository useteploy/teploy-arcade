/* Off-site backup UI: the request shapes it sends, and that it is wired in.
 *
 *   node test/offsite.test.js
 *
 * Runs the shipped helpers extracted from views-offsite.js, not copies.
 */
const fs = require('fs');
const path = require('path');
const assert = require('assert');

const dir = path.join(__dirname, '..', 'cmd', 'teploy-arcade', 'frontend');
const src = fs.readFileSync(path.join(dir, 'views-offsite.js'), 'utf8');
const pick = (name) => {
  const m = src.match(new RegExp(`^function ${name}\\([^)]*\\) \\{[\\s\\S]*?^\\}`, 'm'));
  if (!m) { console.error(`FAIL could not find ${name}() in views-offsite.js`); process.exit(1); }
  return new Function(`${m[0]}; return ${name};`)();
};

let failed = 0;
const check = (label, fn) => {
  try { fn(); console.log(`ok   ${label}`); }
  catch (e) { failed++; console.error(`FAIL ${label}: ${e.message}`); }
};

const recurrence = pick('offsiteRecurrence');
const secretPatch = pick('offsiteSecretPatch');

check('daily sends only every/time, and no zone means host time', () => {
  assert.deepStrictEqual(recurrence('daily', ' 03:30 ', ['1'], '5', ''), { every: 'daily', time: '03:30' });
});
check('weekly sends sorted unique weekdays as numbers', () => {
  assert.deepStrictEqual(recurrence('weekly', '04:00', ['3', '0', '3', '9'], '', 'Europe/London'),
    { every: 'weekly', time: '04:00', weekdays: [0, 3], tz: 'Europe/London' });
});
check('monthly sends the day as a number', () => {
  assert.deepStrictEqual(recurrence('monthly', '05:00', [], '31', ' America/New_York '),
    { every: 'monthly', time: '05:00', month_day: 31, tz: 'America/New_York' });
});
check('an untouched secret input never overwrites the stored secret', () => {
  assert.deepStrictEqual(secretPatch({ pass: '', key_pem: '' }, []), { secrets: {}, clear_secrets: [] });
});
check('typed secrets are sent; Clear removes; typing wins over Clear', () => {
  assert.deepStrictEqual(secretPatch({ pass: 'new', bearer_token: '' }, ['pass', 'bearer_token']),
    { secrets: { pass: 'new' }, clear_secrets: ['bearer_token'] });
});

check('index.html loads views-offsite.js before app.js and has the rail item', () => {
  const html = fs.readFileSync(path.join(dir, 'index.html'), 'utf8');
  const a = html.indexOf('src="views-offsite.js"'), b = html.indexOf('src="app.js"');
  assert(a > 0 && a < b, 'script order');
  assert(/data-nav="offsite"\s+href="#\/offsite"/.test(html), 'rail item');
});
check('the router mounts the view and the Backups page mounts the panel', () => {
  const app = fs.readFileSync(path.join(dir, 'app.js'), 'utf8');
  const views = fs.readFileSync(path.join(dir, 'views.js'), 'utf8');
  assert(/case 'offsite': el = await window\.extraViews\.viewOffsite\(\)/.test(app));
  assert(/window\.extraViews\.mountOffsitePanel\(root, id\)/.test(views));
  assert(/'backup\.read','backup\.run'/.test(views), 'MCP token actions offered');
  assert(/Object\.assign\(window\.extraViews, \{ viewOffsite, mountOffsitePanel \}\)/.test(src));
});
check('secret inputs are never pre-filled with a value', () => {
  // A secret's value never reaches the browser; the inputs must not try to show one.
  assert(/const cur = f\.secret \? '' :/.test(src));
  assert(!/value="\$\{esc\(dest\.secrets/.test(src));
});

check('the destination dialog survives a kind with no settings (local)', () => {
  // A null or empty field list must not throw before Save is wired.
  assert(/for \(const f of spec\.fields \|\| \[\]\)/.test(src));
});

check('a failed Test (and the SFTP key to pin) survives the reload that follows it', () => {
  // The handler used to write the result into the row and then call load(),
  // whose re-render wiped it - the Trust this key button with it.
  assert(/testResults\.set\(d\.id, r\)/.test(src), 'result kept per destination');
  assert(/showTestResult\(out, d, url, testResults\.get\(d\.id\)\)/.test(src), 'rendered on every re-render');
});

check('the schedule/task on-off switch has a style (it rendered as an invisible empty span)', () => {
  const css = fs.readFileSync(path.join(dir, 'styles.css'), 'utf8');
  assert(/\.tgl \{[^}]*width: \d+px[^}]*height: \d+px/.test(css), '.tgl has a size');
  assert(/\.tgl\.is-on \{/.test(css), '.tgl.is-on is distinguishable');
  assert(/class="tgl /.test(src), 'the schedule row uses it');
});

if (failed) { console.error(`${failed} offsite check(s) failed`); process.exit(1); }
console.log('offsite: all checks passed');
