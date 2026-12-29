import assert from "node:assert/strict";
import { join } from "node:path";
import test from "node:test";
import { calls, extensions, run, saves, state } from "./editor.js";

test("backup starts in the project folder and cancelling writes nothing", async () => {
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  await run("backup", 0);
  assert.deepEqual(saves, [join("/one", "lab-backup.tar.gz")]);
  assert.equal(calls.length, 1);
});

test("the VS Code save filter recognizes the final extension of .tar.gz", async () => {
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  await run("backup", 0);
  assert.ok(extensions.includes("gz"));
});
