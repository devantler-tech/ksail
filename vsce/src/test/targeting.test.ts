import assert from "node:assert/strict";
import test from "node:test";
import { binary, calls, messages, run, state, terminals } from "./editor.js";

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
