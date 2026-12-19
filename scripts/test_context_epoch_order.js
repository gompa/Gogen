'use strict';
// Regression test for context-frame ordering across runtime epochs.
//
// Within one runtime epoch the monotonic contextSequence orders snapshots.
// A replaced runtime has a new epoch, so its first frame resets the baseline;
// a late frame from an epoch the pane already moved past must be REJECTED
// instead of flipping the badge back to older numbers. An epoch seen earlier
// in the pane's history (but no longer current) is stale even when it is
// different from the last accepted epoch.
//
// Loads the REAL index.html + app.js into jsdom and drives "context" frames
// over a fake WebSocket. Run: node scripts/test_context_epoch_order.js
const fs = require('fs');
const path = require('path');
const { JSDOM } = require(require('node:path').join(__dirname, '..', 'tmp', 'gogen-jsdom', 'node_modules', 'jsdom'));
const { loadAppJs, installEditorStubs } = require('./web-harness');

const ROOT = path.join(__dirname, '..');

async function main() {
  const html = fs.readFileSync(path.join(ROOT, 'internal/server/web/index.html'), 'utf8');
  const dom = new JSDOM(html, { url: 'http://localhost/', runScripts: 'dangerously', pretendToBeVisual: true });
  const { window } = dom;
  const { document } = window;

  window.matchMedia = window.matchMedia || (() => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  window.Notification = { permission: 'denied', requestPermission: () => Promise.resolve('denied') };
  window.navigator.clipboard = { writeText: async () => {} };
  class FakeTerminal {
    constructor() { this._cbs = {}; }
    open() {} write() {} fit() {}
    onData(cb) { this._cbs.data = cb; }
    onResize() { return { dispose() {} }; }
    dispose() {} reset() {} focus() {}
  }
  window.Terminal = FakeTerminal;
  window.FitAddon = class { fit() {} };

  const sockets = [];
  class FakeWS {
    constructor() {
      this.readyState = 0;
      this.sent = [];
      sockets.push(this);
    }
    static OPEN = 1;
    static CONNECTING = 0;
    send(msg) { this.sent.push(JSON.parse(msg)); }
    close() { this.readyState = 3; }
  }
  window.WebSocket = FakeWS;

  installEditorStubs(window);
  window.marked = { use() {}, parse(text) { return String(text == null ? '' : text); } };
  window.DOMPurify = { sanitize: (raw) => raw };

  loadAppJs(window);

  let failures = 0;
  const check = (desc, ok) => {
    console.log(`${ok ? 'PASS' : 'FAIL'}: ${desc}`);
    if (!ok) failures++;
  };

  const ws = sockets[0];
  if (!ws) throw new Error('app.js did not construct a WebSocket');
  const recv = (obj) => ws.onmessage({ data: JSON.stringify(obj) });

  ws.readyState = FakeWS.OPEN;
  ws.onopen();
  recv({
    type: 'config', sessionId: 'A', sessionLabel: 'session',
    mode: 'act', thinkingLevel: 'off', reasoningEfforts: [], model: 'm1',
    modelDescription: '', workingDir: '/tmp', globalMode: false,
  });

  const badge = document.getElementById('tb-context-badge');
  if (!badge) throw new Error('context badge not found');

  const frame = (epoch, seq, used) => recv({
    type: 'context', sessionId: 'A',
    contextEpoch: epoch, contextSequence: seq, contextRevision: seq,
    usedTokens: used, contextLimit: 100000, messageCount: 4,
  });

  // Same epoch: sequence orders snapshots.
  frame('epoch-1', 1, 10000);
  check('initial epoch frame renders 10%', badge.textContent.includes('10%'));
  frame('epoch-1', 2, 20000);
  check('newer sequence in same epoch renders 20%', badge.textContent.includes('20%'));

  // A new runtime epoch (server restart / session reload) resets the baseline.
  frame('epoch-2', 1, 30000);
  check('new epoch frame renders 30%', badge.textContent.includes('30%'));

  // A late frame from the previous epoch must NOT be accepted.
  frame('epoch-1', 99, 40000);
  check('late frame from an older epoch is rejected', badge.textContent.includes('30%')
    && !badge.textContent.includes('40%'));

  // The current epoch still advances normally after the rejected frame.
  frame('epoch-2', 2, 35000);
  check('current epoch still advances to 35%', badge.textContent.includes('35%'));

  // An older sequence within the current epoch is still rejected.
  frame('epoch-2', 1, 15000);
  check('older sequence in current epoch is rejected', badge.textContent.includes('35%')
    && !badge.textContent.includes('15%'));

  // An epoch moved past earlier is rejected even after more frames arrive.
  frame('epoch-1', 100, 45000);
  check('repeated late frame from older epoch is rejected', badge.textContent.includes('35%')
    && !badge.textContent.includes('45%'));

  // A third epoch is accepted as new, and then the second epoch becomes stale.
  frame('epoch-3', 1, 60000);
  check('third epoch renders 60%', badge.textContent.includes('60%'));
  frame('epoch-2', 50, 70000);
  check('epoch-2 frame is stale after epoch-3', badge.textContent.includes('60%')
    && !badge.textContent.includes('70%'));

  console.log(failures === 0 ? '\nALL CHECKS PASSED' : `\n${failures} CHECK(S) FAILED`);
  process.exit(failures === 0 ? 0 : 1);
}

main().catch((err) => { console.error(err); process.exit(1); });
