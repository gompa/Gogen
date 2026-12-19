'use strict';
// Regression test: the Hub settings tab and the header status badge render
// the server's pushed hub snapshot (CONCENTRATOR_PLAN.md §1.2, §1.3), the API
// key is never echoed back into the field, and the enable toggle greys out
// when --hub / GOGEN_HUB owns the switch.
//
// The schema is the assertion surface for the simplification: the hub
// endpoint is built in, so there must be NO URL field — only the enable
// toggle, the API-key paste field and the status block.
//
// Loads the real index.html + app.js + components into jsdom (imports
// stripped, editor/marked/dompurify stubbed) and drives applyRuntimeSettings
// with config pushes:
//   1. the schema wires the Hub tab + its two rows + the status block, and
//      carries no URL field (neither a hub URL nor the retired concentrator one)
//   2. the enable toggle and the API key exist and the key field stays blank,
//      with Clear key, Test connection and Disconnect beside it
//   3. hubApiKeySet drives the placeholder and the key-state line
//   4. the status block and the badge follow the pushed state
//   5. a --hub override disables the toggle and says why
//
// Run: node scripts/test_hub_settings.js
const fs = require('fs');
const path = require('path');
const { JSDOM } = require(require('node:path').join(__dirname, '..', 'tmp', 'gogen-jsdom', 'node_modules', 'jsdom'));
const { loadAppJs, installEditorStubs } = require('./web-harness');

const ROOT = path.join(__dirname, '..');

function main() {
  const html = fs.readFileSync(path.join(ROOT, 'internal/server/web/index.html'), 'utf8');
  const dom = new JSDOM(html, { url: 'http://localhost/', runScripts: 'dangerously', pretendToBeVisual: true });
  const { window } = dom;
  const doc = window.document;

  window.matchMedia = window.matchMedia || (() => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  window.Notification = class {
    static permission = 'denied';
    static requestPermission() { return Promise.resolve('denied'); }
  };
  window.navigator.clipboard = { writeText: async () => {} };
  window.Terminal = class { open() {} write() {} fit() {} onData() {} onResize() { return { dispose() {} }; } dispose() {} reset() {} focus() {} };
  window.FitAddon = class { fit() {} };
  class FakeWS {
    constructor() { this.readyState = 0; this.sent = []; }
    static OPEN = 1;
    static CONNECTING = 0;
    send(msg) { this.sent.push(msg); }
    close() { this.readyState = 3; }
  }
  window.WebSocket = FakeWS;
  installEditorStubs(window);
  window.marked = { use() {}, parse: (t) => String(t == null ? '' : t) };
  window.DOMPurify = { sanitize: (raw) => raw };

  loadAppJs(window);

  let failures = 0;
  const check = (desc, ok) => {
    console.log(`${ok ? 'PASS' : 'FAIL'}: ${desc}`);
    if (!ok) failures++;
  };
  const el = (id) => doc.getElementById(id);
  const text = (id) => (el(id) ? el(id).textContent : '');

  // 1. The tab and its controls are rendered from the schema, and the hub
  //    endpoint has NO field (it is built into gogen).
  const schema = window.SETTINGS_SCHEMA || [];
  const hubRows = schema.filter((e) => e.tab === 'hub');
  check('hub tab button exists', !!doc.querySelector('.settings-tab-btn[data-tab="hub"]'));
  check('no concentrator tab button is left', !doc.querySelector('.settings-tab-btn[data-tab="concentrator"]'));
  check('enable select rendered', !!el('hub-enabled-select'));
  check('api key input rendered', !!el('hub-api-key-input'));
  check('api key field is a password input', el('hub-api-key-input').type === 'password');
  check('status line rendered', !!el('hub-status'));
  check('test button rendered', !!el('hub-test-btn'));
  check('disconnect button rendered', !!el('hub-disconnect-btn'));
  check('clear key button rendered', !!el('hub-clear-key-btn'));
  check('badge rendered', !!el('hub-badge'));
  check('no URL input rendered', !el('hub-url-input') && !el('concentrator-url-input'));
  check('schema has no URL row on the Hub tab',
    !hubRows.some((e) => /url/i.test(String(e.id || '')) || /url/i.test(String(e.field || ''))));
  check('schema has no URL field anywhere',
    !schema.some((e) => e.field === 'hubUrl' || e.field === 'concentratorUrl'));
  check('schema keeps the API key field',
    hubRows.some((e) => e.field === 'hubApiKey' && e.type === 'password'));
  check('schema keeps the enable toggle',
    hubRows.some((e) => e.field === 'hubEnabled'));
  check('schema hub rows are only the toggle, the key and the status block',
    hubRows.length === 3);

  const badge = el('hub-badge');
  check('badge starts hidden', badge.hidden === true);

  // 2. A connected tunnel: status line, badge and tooltip.
  window.applyRuntimeSettings({
    hubEnabled: 'on',
    hubApiKeySet: true,
    hub: {
      state: 'connected',
      enabled: true,
      locked: false,
      text: 'connected as work laptop',
      clientName: 'work laptop',
      host: 'hub.gogen.example',
      keySet: true,
    },
  });
  check('enable select follows the push', el('hub-enabled-select').value === 'on');
  check('api key field stays blank', el('hub-api-key-input').value === '');
  check('key placeholder marks the stored key',
    el('hub-api-key-input').placeholder === 'API key set (blank keeps stored)');
  check('key state line says stored', text('hub-key-state') === 'API key stored.');
  check('status line shows connected',
    text('hub-status').startsWith('Status: ') && text('hub-status').includes('connected as work laptop'));
  check('status line names the hub host', text('hub-status').includes('hub.gogen.example'));
  check('badge is visible while enabled', badge.hidden === false);
  check('badge carries the state', badge.dataset.state === 'connected');
  check('badge tooltip names the client and the host',
    badge.title.includes('connected as work laptop @ hub.gogen.example'));
  check('toggle is enabled when no command line owns it', el('hub-enabled-select').disabled === false);

  // 3. A retrying tunnel: the countdown and reason are shown, and the badge
  //    says so.
  window.applyRuntimeSettings({
    hubEnabled: 'on',
    hub: {
      state: 'retrying', enabled: true, locked: false,
      text: 'retrying in 30s', detail: 'unauthorized', retryInSecs: 30,
    },
  });
  check('status line shows the retry', text('hub-status').includes('retrying in 30s'));
  check('status line names the reason', text('hub-status').includes('unauthorized'));
  check('retrying badge state', badge.dataset.state === 'retrying');
  check('retrying badge tooltip names the reason', badge.title.includes('unauthorized'));

  // 4. A --hub override greys out the toggle and says why.
  window.applyRuntimeSettings({
    hubEnabled: 'on',
    hub: {
      state: 'off', enabled: false, locked: true,
      text: 'off', keySet: false,
    },
  });
  check('command line override greys out the toggle', el('hub-enabled-select').disabled === true);
  check('toggle tooltip names the override',
    el('hub-enabled-select').title === 'set by --hub / GOGEN_HUB for this run');
  check('disabled tunnel hides the badge', badge.hidden === true);
  check('no key stored placeholder', el('hub-api-key-input').placeholder === 'API key');
  check('key state line says not stored', text('hub-key-state') === 'No API key stored.');
  check('disconnect button is disabled while the tunnel is off',
    el('hub-disconnect-btn').disabled === true);

  // 5. A missing key is surfaced loudly in the tab.
  window.applyRuntimeSettings({
    hubEnabled: 'on',
    hub: {
      state: 'error', enabled: true, locked: false,
      text: 'error: no hub API key is stored',
      detail: 'no hub API key is stored',
    },
  });
  check('error text is shown in the status line',
    text('hub-status').includes('no hub API key is stored'));
  check('error state reaches the badge', badge.dataset.state === 'error');
  check('error badge stays visible while enabled', badge.hidden === false);

  // 6. A Test connection reply paints the result line.
  window.applyHubTest({ state: 'connected', clientName: 'work laptop', host: 'hub.gogen.example' });
  check('test result line shows the client',
    text('hub-test-result').includes('connected as work laptop'));
  window.applyHubTest({ state: 'error', detail: 'revoked' });
  check('test result line shows the failure', text('hub-test-result').includes('revoked'));

  console.log(failures === 0 ? '\nALL CHECKS PASSED' : `\n${failures} CHECK(S) FAILED`);
  process.exit(failures === 0 ? 0 : 1);
}

main();
