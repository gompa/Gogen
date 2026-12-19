#!/usr/bin/env node
'use strict';
// Hub smoke: the 6-step manual smoke from CONCENTRATOR_PLAN.md ("As built →
// How to run and test"), scripted, so the two-process flow can be checked
// without a browser.
//
//   1. build homebase + gogen, start homebase on 127.0.0.1:18080 (/tmp db)
//   2. register the first account (bootstrap, no invite), register a client,
//      read the one-time `gb_…` key and the /i/<slug>/ path
//   3. start gogen with --hub gb_… and expect
//      `hub: connected as <name> to 127.0.0.1:18080`
//   4. the dashboard shows `● online`; /i/<slug>/ serves the GoGen UI
//   5. hub chat: create a room, assign the client, post → the GoGen session
//      receives `[hub chat] <email>: <text>` and starts a turn with it
//      (both observed on a local /ws, no browser)
//   6. restart gogen with a bare --hub → the stored key is reused
//
// Everything runs in a throwaway temp dir with its own HOME, so the developer's
// ~/.config/gogen and working tree are untouched, and both ports are free
// before it starts.
//
// Deliberate deviation from the manual steps: OPENAI_BASE_URL points at a
// closed local port. Steps 3/5 start a real turn at the idle boundary, and the
// doc's `OPENAI_API_KEY=sk-test` alone would send that turn to the real API.
// A refused connection fails the turn instantly and offline; the queued user
// message (what step 5 is about) is unaffected.
//
// Run: node scripts/smoke-hub.js
// Env: HOMEBASE_DIR (default ../homebase next to this repo), HB_PORT (18080),
//      GEN_PORT (18081), KEEP=1 (keep the temp dir even on a pass; a failure
//      always keeps it and prints the path).
const { execFileSync, spawn } = require('node:child_process');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');

const ROOT = path.join(__dirname, '..');
const HOMEBASE_DIR = process.env.HOMEBASE_DIR || path.join(ROOT, '..', 'homebase');
const HB_PORT = Number(process.env.HB_PORT || 18080);
const GEN_PORT = Number(process.env.GEN_PORT || 18081);
const HB_URL = `http://127.0.0.1:${HB_PORT}`;
const EMAIL = 'smoke@example.com';
const PASSWORD = 'smoke-password-123';
const CLIENT_NAME = 'smoke laptop';

let failures = 0;
let workDir = '';
const check = (desc, ok, detail) => {
  console.log(`${ok ? 'PASS' : 'FAIL'}: ${desc}`);
  if (detail) console.log(`      ${detail}`);
  if (!ok) failures++;
  return ok;
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// waitFor polls fn (sync or async) until it returns something truthy, or the
// timeout expires and it returns null.
async function waitFor(fn, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() >= deadline) return null;
    await sleep(100);
  }
}

// portBusy reports whether something is already listening on 127.0.0.1:port.
// A TCP connect, not an HTTP probe: a listener that accepts but never answers
// would look free to a fetch with a timeout.
function portBusy(port) {
  return new Promise((resolve) => {
    const sock = net.connect({ port, host: '127.0.0.1' });
    const done = (busy) => {
      sock.destroy();
      resolve(busy);
    };
    sock.setTimeout(500, () => done(false));
    sock.once('connect', () => done(true));
    sock.once('error', () => done(false));
  });
}

// ── minimal browser: cookie jar + manual redirects ──────────────────────────
function newJar() {
  const jar = new Map();
  return {
    absorb(res) {
      for (const sc of res.headers.getSetCookie()) {
        const pair = sc.split(';')[0];
        const i = pair.indexOf('=');
        if (i > 0) jar.set(pair.slice(0, i).trim(), pair.slice(i + 1).trim());
      }
    },
    header() {
      return [...jar].map(([k, v]) => `${k}=${v}`).join('; ');
    },
    // The double-submit cookie is hb_csrf on plain HTTP (__Host- prefixed on
    // HTTPS only).
    csrf() {
      return jar.get('hb_csrf') || jar.get('__Host-hb_csrf') || '';
    },
  };
}

async function req(jar, method, url, form) {
  const headers = {};
  if (jar.header()) headers.Cookie = jar.header();
  let body;
  if (form) {
    headers['Content-Type'] = 'application/x-www-form-urlencoded';
    body = new URLSearchParams(form).toString();
  }
  const res = await fetch(url, { method, headers, body, redirect: 'manual' });
  jar.absorb(res);
  const text = await res.text();
  return { res, text };
}

// ── child processes ────────────────────────────────────────────────────────
const procs = [];
function start(name, cmd, args, opts) {
  const proc = spawn(cmd, args, { ...opts, stdio: ['ignore', 'pipe', 'pipe'] });
  const state = { name, proc, out: '', exit: null };
  proc.stdout.on('data', (d) => {
    state.out += d;
  });
  proc.stderr.on('data', (d) => {
    state.out += d;
  });
  proc.on('exit', (code, sig) => {
    state.exit = { code, sig };
  });
  procs.push(state);
  return state;
}

async function stop(state) {
  if (!state || !state.proc || state.exit) return;
  state.proc.kill('SIGTERM');
  const exited = await waitFor(() => state.exit, 5000);
  if (!exited) {
    state.proc.kill('SIGKILL');
    await waitFor(() => state.exit, 2000);
  }
}

function tail(s, n) {
  return (s.out || '').trimEnd().split('\n').slice(-n).join('\n');
}

// frameTypes is the debug view of what the web host sent: each frame's JSON
// `type`, in arrival order.
function frameTypes(frames) {
  return frames.map((f) => {
    try {
      return JSON.parse(f).type || '?';
    } catch {
      return 'unparseable';
    }
  });
}

async function main() {
  // ── scratch dir + builds ─────────────────────────────────────────────────
  const WORK = fs.mkdtempSync(path.join(os.tmpdir(), 'gogen-hub-smoke-'));
  workDir = WORK;
  const hbBin = path.join(WORK, 'hb');
  const gogenBin = path.join(WORK, 'gogen');
  const wsDir = path.join(WORK, 'workspace');
  const homeDir = path.join(WORK, 'home');
  fs.mkdirSync(wsDir);
  fs.mkdirSync(homeDir);
  console.log(`== scratch ${WORK}`);

  if (!fs.existsSync(path.join(HOMEBASE_DIR, 'go.mod'))) {
    throw new Error(`homebase not found at ${HOMEBASE_DIR} — set HOMEBASE_DIR`);
  }
  // Neither port may be taken: a stale listener would answer for the wrong
  // process and turn the whole run into a confusing pass or a bogus failure.
  // A TCP connect is the check — an HTTP probe hangs (and so reads as "free")
  // against a listener that accepts but never answers. Checked before the
  // builds so a busy port fails in a second rather than after compiling.
  for (const [name, port] of [
    ['homebase', HB_PORT],
    ['gogen web', GEN_PORT],
  ]) {
    if (await portBusy(port)) {
      throw new Error(`port ${port} (${name}) is already in use — pick another with HB_PORT / GEN_PORT`);
    }
  }
  console.log('== building homebase + gogen');
  execFileSync('go', ['build', '-o', hbBin, './cmd/homebase'], { cwd: HOMEBASE_DIR, stdio: 'inherit' });
  execFileSync('go', ['build', '-o', gogenBin, '.'], { cwd: ROOT, stdio: 'inherit' });

  // ── step 1: homebase ─────────────────────────────────────────────────────
  console.log('== step 1: start homebase');
  const hb = start('homebase', hbBin, ['--addr', `127.0.0.1:${HB_PORT}`, '--db', path.join(WORK, 'hb.db'), '--base-url', HB_URL], { cwd: WORK });
  const healthy = await waitFor(async () => {
    try {
      return (await fetch(`${HB_URL}/healthz`, { signal: AbortSignal.timeout(1000) })).ok;
    } catch {
      return false;
    }
  }, 15000);
  if (!check('homebase answers /healthz', !!healthy)) {
    console.log(tail(hb, 20));
    return;
  }

  // ── step 2: register the first account + a client ────────────────────────
  console.log('== step 2: register account, register client');
  const jar = newJar();
  await req(jar, 'GET', `${HB_URL}/register`);
  const reg = await req(jar, 'POST', `${HB_URL}/register`, {
    csrf: jar.csrf(),
    email: EMAIL,
    password: PASSWORD,
    password2: PASSWORD,
  });
  check(
    'first account bootstraps without an invite (303 → /)',
    reg.res.status === 303 && reg.res.headers.get('location') === '/',
    `status ${reg.res.status} location ${reg.res.headers.get('location') || '-'}`,
  );

  const created = await req(jar, 'POST', `${HB_URL}/clients`, { csrf: jar.csrf(), name: CLIENT_NAME });
  const key = (created.text.match(/<pre class="key">([^<]+)<\/pre>/) || [])[1] || '';
  check('register client: one-time key revealed', /^gb_[A-Za-z0-9_]+$/.test(key), key ? 'gb_… (hidden)' : 'no key on the page');
  // The reveal page tells the user how to paste the key in — it must name the
  // flags this script is about to use (step 3), not a retired spelling.
  check(
    'reveal page advertises `gogen --hub <key>`',
    !!key && created.text.includes(`gogen --hub ${key}`),
  );

  const dash = await req(jar, 'GET', `${HB_URL}/`);
  const slug = (dash.text.match(/\/i\/([A-Za-z0-9_-]+)\//) || [])[1] || '';
  const clientID = (dash.text.match(/href="\/clients\/([A-Za-z0-9_-]+)"/) || [])[1] || '';
  check('dashboard shows the client path and id', !!slug && !!clientID, `/i/${slug}/ · client ${clientID}`);
  if (!key || !slug || !clientID) {
    console.log(tail(hb, 20));
    return;
  }

  // ── step 3: gogen dials the hub with the key ─────────────────────────────
  console.log('== step 3: start gogen with --hub gb_…');
  // Strip any real GOGEN_*/OPENAI_* from the developer's shell: the run must
  // be self-contained (and must not dial a real API).
  const env = Object.fromEntries(
    Object.entries(process.env).filter(([k]) => !k.startsWith('GOGEN_') && !k.startsWith('OPENAI_')),
  );
  Object.assign(env, {
    HOME: homeDir,
    GOGEN_HUB_URL: HB_URL,
    GOGEN_WEB_LISTEN: `127.0.0.1:${GEN_PORT}`,
    OPENAI_API_KEY: 'sk-test',
    OPENAI_BASE_URL: 'http://127.0.0.1:1/v1', // closed port: the turn fails instantly, offline
  });
  const connectedLine = `hub: connected as ${CLIENT_NAME} to 127.0.0.1:${HB_PORT}`;
  const gogen = start('gogen', gogenBin, ['--hub', key], { cwd: wsDir, env });
  const connected = await waitFor(() => gogen.out.includes(connectedLine), 20000);
  if (!check(`gogen logs “${connectedLine}”`, !!connected)) {
    console.log(tail(gogen, 30));
    return;
  }

  // ── step 4: dashboard online + the proxied UI ────────────────────────────
  console.log('== step 4: dashboard online, /i/<slug>/ serves the UI');
  const online = await waitFor(async () => {
    const d = await req(jar, 'GET', `${HB_URL}/`);
    return d.text.includes('● online');
  }, 10000);
  check('homebase dashboard shows ● online', !!online);

  const prox = await req(jar, 'GET', `${HB_URL}/i/${slug}/`);
  check(
    `/i/${slug}/ serves the GoGen UI`,
    prox.res.status === 200 && prox.text.includes('<title>GoGen AI Agent</title>'),
    `status ${prox.res.status}`,
  );

  // A subresource through the same prefix: the UI is served under /i/<slug>/
  // with relative URLs, so a broken path rewrite shows up here first.
  const css = await req(jar, 'GET', `${HB_URL}/i/${slug}/styles.css`);
  check(
    `/i/${slug}/styles.css proxies a subresource`,
    css.res.status === 200 && css.text.includes('--bg'),
    `status ${css.res.status}, ${css.text.length} bytes`,
  );

  // ── step 5: hub chat reaches the session as a queued user message ────────
  console.log('== step 5: hub chat → session');
  // A WS client on the local web host is both the live session (connecting
  // bootstraps one) and the observer: deliverHubChat queues the message into
  // the session a viewer is attached to, and the queue_update broadcast gives
  // every attached client the queued bubble.
  const frames = [];
  const ws = new WebSocket(`ws://127.0.0.1:${GEN_PORT}/ws`);
  ws.addEventListener('message', (ev) => frames.push(String(ev.data)));
  const stateful = await waitFor(
    () => ws.readyState === WebSocket.OPEN && frames.some((f) => f.includes('session_state')),
    10000,
  );
  if (!check('local /ws attached a session (session_state received)', !!stateful)) {
    console.log(tail(gogen, 30));
    return;
  }

  const room = await req(jar, 'POST', `${HB_URL}/chat`, { csrf: jar.csrf(), name: 'smoke room' });
  const roomID = (room.res.headers.get('location') || '').replace('/chat/', '');
  check('chat room created', !!roomID, roomID);
  if (roomID) {
    await req(jar, 'POST', `${HB_URL}/chat/${roomID}/clients`, { csrf: jar.csrf(), client: clientID });
    const text = `smoke ping ${Date.now()}`;
    const expected = `[hub chat] ${EMAIL}: ${text}`;
    await req(jar, 'POST', `${HB_URL}/chat/${roomID}/post`, { csrf: jar.csrf(), text });
    const delivered = await waitFor(() => frames.some((f) => f.includes(expected)), 15000);
    check(`session receives “${expected}”`, !!delivered);
    // The doc's second half: the queued message "starts a turn at the next
    // idle boundary". The drain says so on the wire — its queue_update carries
    // the text in `content` (the plain queued state carries it in `queue[]`
    // instead), so a frame whose content IS the chat line is the turn start.
    const started = await waitFor(
      () =>
        frames.some((f) => {
          if (!f.includes(expected)) return false;
          try {
            const m = JSON.parse(f);
            return typeof m.content === 'string' && m.content.includes(expected);
          } catch {
            return false;
          }
        }),
      15000,
    );
    check('the queued chat starts a turn at the next idle boundary', !!started);
    if (!started) console.log(`      frame types: ${frameTypes(frames).join(', ')}`);
    check(
      'gogen did not drop it (no “dropped” log)',
      !/hub: chat from .* dropped/.test(gogen.out),
      (gogen.out.match(/hub: .*dropped.*/) || [''])[0],
    );
  }
  ws.close();

  // ── step 6: a bare --hub reuses the stored key ───────────────────────────
  console.log('== step 6: restart with a bare --hub');
  await stop(gogen);
  const gogen2 = start('gogen (bare --hub)', gogenBin, ['--hub'], { cwd: wsDir, env });
  const reconnected = await waitFor(() => gogen2.out.includes(connectedLine), 20000);
  check('bare --hub reuses the stored key and reconnects', !!reconnected);
  check('bare --hub printed no missing-key error', !gogen2.out.includes('--hub needs an API key'));
  if (!reconnected) console.log(tail(gogen2, 30));
}

// cleanupScratch removes the throwaway dir on a clean pass. A failure, an
// interrupt, or KEEP=1 keeps it and prints the path so the logs and the
// homebase db are there to inspect. The prefix guard means a bad workDir can
// never delete something this script did not create.
function cleanupScratch(keep) {
  if (!workDir) return;
  if (!workDir.startsWith(path.join(os.tmpdir(), 'gogen-hub-smoke-'))) {
    console.log(`scratch not removed (unexpected path): ${workDir}`);
    return;
  }
  if (keep || process.env.KEEP || failures > 0) {
    console.log(`scratch kept: ${workDir}`);
    return;
  }
  fs.rmSync(workDir, { recursive: true, force: true });
}

// A Ctrl-C mid-run must not leave homebase/gogen listening or the scratch dir
// behind: stopping the children also fails whatever fetch is in flight, so
// main() unwinds instead of sitting there.
let interrupted = false;
for (const sig of ['SIGINT', 'SIGTERM']) {
  process.on(sig, async () => {
    if (interrupted) process.exit(130); // a second signal stops waiting
    interrupted = true;
    console.log(`\n== interrupted (${sig}) — cleaning up`);
    for (const p of procs) await stop(p);
    cleanupScratch(true); // an interrupted run keeps its scratch dir
    process.exit(130);
  });
}

main()
  .catch((err) => {
    // An interrupt kills the children out from under whatever request main()
    // was awaiting; that rejection is the interrupt, not a failure.
    if (!interrupted) check(`smoke aborted: ${err && err.message ? err.message : err}`, false);
  })
  .finally(async () => {
    if (interrupted) return; // the signal handler owns teardown + exit
    for (const p of procs) await stop(p);
    cleanupScratch(false);
    console.log(failures ? `\nSMOKE FAILED (${failures} check(s))` : '\nSMOKE PASSED');
    process.exitCode = failures ? 1 : 0;
    // Let stdout flush before the process exits.
    setTimeout(() => process.exit(process.exitCode), 50);
  });
