import assert from "node:assert/strict";
import test from "node:test";
import { binary, calls, folder, keys, messages, output, run, state, terminals, workspace } from "./editor.js";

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

const updateCwd = "/two/child";
const discover = { args: ["cluster", "list", "--output", "json"], cwd: updateCwd };
const apply = { args: ["cluster", "update", "--name", "lab", "--provider", "docker"], cwd: updateCwd };
const preview = { ...apply, args: [...apply.args, "--dry-run"] };

function prepareUpdate(beforeWarningAnswer?: () => void) {
  workspace.workspaceFolders = [folder("/one"), folder(updateCwd)];
  state.config = "/two/ksail.yaml";
  state.configContents = "spec:\n  cluster:\n    workers: 1\n";
  state.list = '[{"name":"lab","provider":"docker","distribution":"Vanilla"}]';
  state.updatePreview = { stdout: "Change worker count", stderr: "" };
  state.beforeWarningAnswer = beforeWarningAnswer;
}

test("an update preview with only stderr keeps the diagnostic and withholds confirmation", async () => {
  prepareUpdate();
  const diagnostic = "Warning: unable to preview the update";
  state.updatePreview = { stdout: "", stderr: diagnostic };

  await run("update", 1, 0, "Update");

  assert.deepEqual(calls, [discover, preview]);
  assert.deepEqual(keys, ["Update"]);
  assert.match(messages.join("\n"), /did not say what would change/);
  assert.ok(output.join("").includes(diagnostic));
});

const staleConfigCases = [
  {
    description: "an edit to the selected project's config while confirmation is open blocks the update",
    contents: "spec:\n  cluster:\n    workers: 2\n",
    message: /ksail\.yaml changed\. Run Update Cluster again/,
  },
  {
    description: "a config that becomes unreadable while confirmation is open blocks the update",
    contents: undefined,
    message: /Cannot read the project's ksail\.yaml\..*run Update Cluster again/,
  },
];

for (const { description, contents, message } of staleConfigCases) {
  test(description, async () => {
    prepareUpdate(() => { state.configContents = contents; });

    await run("update", 1, 0, "Update");

    assert.deepEqual(keys, []);
    assert.deepEqual(calls, [discover, preview]);
    assert.match(messages.join("\n"), message);
  });
}

test("an unchanged config lets the confirmed update run in the selected project", async () => {
  prepareUpdate();

  await run("update", 1, 0, "Update");

  assert.deepEqual(keys, []);
  assert.deepEqual(calls, [discover, preview, apply]);
  assert.match(messages.join("\n"), /Cluster "lab" updated successfully/);
});
