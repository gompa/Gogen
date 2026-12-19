"use strict";

// Regression test for the VS Code host's context epoch ordering: a late frame
// from a runtime epoch the host already moved past must be stale, including
// after lastContext was cleared (model change). A brand-new epoch is accepted.
// Run: node scripts/test_vscode_context_epoch_order.js
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { createRequire } = require("node:module");

const vscode = { workspace: { workspaceFolders: [] } };

function load(name) {
  const file = path.join(__dirname, "../editors/vscode", name + ".js");
  const local = createRequire(file);
  const module = { exports: {} };
  function requireStub(id) {
    if (id === "vscode") return vscode;
    if (id === "./sidecar") return { Sidecar: class {} };
    if (id === "./editorBridge") return { EditorBridge: class {} };
    if (id === "./binary") return { resolveBinary: () => "" };
    return local(id);
  }
  vm.runInNewContext(fs.readFileSync(file, "utf8"), {
    module, require: requireStub, setTimeout, clearTimeout, console,
  });
  return module.exports;
}

const { GogenHost } = load("host");
const host = new GogenHost({ appendLine() {} }, null);

const frame = (epoch, seq, used) => ({
  sessionId: "A", contextEpoch: epoch, contextSequence: seq, contextRevision: seq,
  usedTokens: used, contextLimit: 100000,
});
const accept = (msg) => {
  if (host.isStaleContext(msg)) return false;
  host.rememberContext(msg);
  return true;
};

assert.equal(accept(frame("epoch-1", 1, 10000)), true);
assert.equal(accept(frame("epoch-1", 2, 20000)), true);
assert.equal(accept(frame("epoch-1", 1, 15000)), false, "older sequence in current epoch must be stale");

assert.equal(accept(frame("epoch-2", 1, 30000)), true, "new epoch must be accepted");
assert.equal(accept(frame("epoch-1", 99, 40000)), false, "late frame from an older epoch must be stale");
assert.equal(accept(frame("epoch-2", 2, 35000)), true);

// Clearing lastContext (a model change) must not forget the epoch history:
// a late old-epoch frame is still stale, while a new epoch is accepted.
host.lastContext = null;
assert.equal(accept(frame("epoch-1", 100, 45000)), false, "late old-epoch frame must stay stale after context clear");
assert.equal(accept(frame("epoch-3", 1, 60000)), true, "new epoch after context clear must be accepted");
assert.equal(accept(frame("epoch-2", 50, 70000)), false, "previous epoch must be stale after a newer epoch");
assert.equal(accept(frame("epoch-3", 2, 65000)), true);

assert.equal(host.lastContext.contextEpoch, "epoch-3");
assert.equal(host.lastContext.usedTokens, 65000);
console.log("PASS: vscode host context epoch ordering");
