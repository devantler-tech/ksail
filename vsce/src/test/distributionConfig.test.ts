import assert from "node:assert/strict";
import test from "node:test";
import { calls, run, state } from "./editor.js";

test("the distribution picker accepts a Talos configuration directory", async () => {
  state.config = "/one/ksail.yaml";
  await run("create", 2, 0, 0);
  assert.deepEqual(calls, [{
    args: ["cluster", "create", "--distribution-config", "/talos"], cwd: "/one",
  }]);
});
