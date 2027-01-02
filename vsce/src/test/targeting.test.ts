import assert from "node:assert/strict";
import test from "node:test";
import { binary, calls, keys, messages, output, run, state, terminals } from "./editor.js";

test("Connect passes the executable and nested context as separate arguments", async () => {
  state.list = '[{"name":"lab","provider":"kubernetes","distribution":"K3s"}]';
  await run("connect", 0);
  assert.equal(terminals[0]?.shellPath, binary);
  assert.deepEqual(terminals[0].shellArgs, ["cluster", "connect", "--context", "k3k-lab"]);
});

test("Switch keeps an unmanaged context distinct from a cluster with the same name", async () => {
  state.list = '[{"name":"lab","provider":"","status":"Unmanaged"}]';
  await run("switch", 0);
  assert.deepEqual(calls.at(-1)?.args, ["cluster", "switch", "--context", "lab"]);
});

test("Escape cancels the context picker without launching a terminal", async () => {
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  await run("connect", "Escape");
  assert.deepEqual(terminals, []);
  assert.deepEqual(messages, []);
});

test("an update preview with only stderr keeps the diagnostic and withholds confirmation", async () => {
  const diagnostic = "Warning: unable to preview the update";
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  state.updatePreview = { stdout: "", stderr: diagnostic };

  await run("update", 0, "Update");

  assert.deepEqual(calls.map(({ args }) => args), [
    ["cluster", "list", "--output", "json"],
    ["cluster", "update", "--name", "lab", "--provider", "docker", "--dry-run"],
  ]);
  assert.deepEqual(keys, ["Update"]);
  assert.match(messages.join("\n"), /did not say what would change/);
  assert.ok(output.join("").includes(diagnostic));
});
