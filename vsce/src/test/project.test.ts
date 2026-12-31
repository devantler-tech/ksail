import assert from "node:assert/strict";
import test from "node:test";
import { calls, folder, keys, run, state, workspace } from "./editor.js";

workspace.workspaceFolders = [folder("/one"), folder("/two")];
state.config = "/two/ksail.yaml";

test("Create reads and runs in the chosen root, even if only the other root has a project", async () => {
  await run("create", 0, 0);
  assert.equal(keys.length, 0);
  assert.deepEqual(calls, [{ args: ["cluster", "create"], cwd: "/one" }]);
  await run("create", 1, 0, 0, 0);
  assert.equal(keys.length, 0);
  assert.deepEqual(calls, [{ args: ["cluster", "create"], cwd: "/two" }]);
});

test("cancelling the folder picker stops before discovery or a cluster change", async () => {
  await run("start", "Escape");
  assert.deepEqual(calls, []);
});

test("the nearest parent project counts when the opened folder is nested", async () => {
  workspace.workspaceFolders = [folder("/two/child")];
  await run("create", 0, 0, 0);
  assert.equal(keys.length, 0);
  assert.deepEqual(calls, [{ args: ["cluster", "create"], cwd: "/two/child" }]);
});
