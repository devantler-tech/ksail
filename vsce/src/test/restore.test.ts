import assert from "node:assert/strict";
import test from "node:test";
import { calls, messages, run, state } from "./editor.js";

test("confirm the archive, target and skip policy before restoring", async () => {
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  await run("restore", 0, "Escape");
  assert.match(messages[0], /archive.tar.gz/);
  assert.match(messages[0], /kind-lab/);
  assert.match(messages[0], /skip/i);
  assert.equal(calls.length, 1);
  await run("restore", 0, "Restore");
  assert.deepEqual(calls.at(-1)?.args, ["cluster", "restore", "/archive.tar.gz",
    "--name", "kind-lab (unmanaged)"]);
});
