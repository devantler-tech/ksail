import assert from "node:assert/strict";
import test from "node:test";
import { calls, messages, run, state } from "./editor.js";

test("empty folder → Initialize first → project files → Create Cluster", async () => {
  await run("create", 2, "/one", "local", 0, 0, 0, 0);
  assert.deepEqual(calls, [{
    args: ["project", "init", "--name", "local", "--distribution", "Vanilla",
      "--provider", "Docker", "--cni", "Default", "--gitops-engine", "None", "--output", "/one"],
    cwd: "/one",
  }]);
  assert.match(messages.join(" "), /Create Cluster/);

  state.config = "/one/ksail.yaml";
  await run("create", 0, 0, 0);
  assert.deepEqual(calls, [{ args: ["cluster", "create"], cwd: "/one" }]);
  assert.match(messages.join(" "), /Show KSail Info/);
});

test("Escape at each initialization step leaves the folder untouched", async () => {
  state.config = "";
  const answers = ["/one", "local", 0, 0, 0, 0];
  for (let i = 0; i < answers.length; i++) {
    await run("create", 2, ...answers.slice(0, i), "Escape");
    assert.deepEqual(calls, []);
    assert.deepEqual(messages, []);
  }
});
