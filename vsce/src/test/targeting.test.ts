import assert from "node:assert/strict";
import { userInfo } from "node:os";
import { join, resolve } from "node:path";
import test from "node:test";
import { binary, calls, folder, keys, messages, openConfigHandles, output, run, state, terminals, workspace } from "./editor.js";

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
const userConfig = join(userInfo().homedir, ".ksail", "ksail.yml");
const systemConfig = resolve(updateCwd, "/etc/ksail", "ksail.yaml");
const projectJson = join("/two", "ksail.json");
const originalContents = "spec:\n  cluster:\n    workers: 1\n";
const editedContents = "spec:\n  cluster:\n    workers: 2\n";
const discover = { args: ["cluster", "list", "--output", "json"], cwd: updateCwd };
const apply = { args: ["cluster", "update", "--name", "lab", "--provider", "docker"], cwd: updateCwd };
const preview = { ...apply, args: [...apply.args, "--dry-run"] };

function prepareUpdate(beforeWarningAnswer?: () => void) {
  workspace.workspaceFolders = [folder("/one"), folder(updateCwd)];
  state.config = "/two/ksail.yaml";
  state.configContents = originalContents;
  state.configSources.clear();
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

const changed = /The KSail configuration changed\. Run Update Cluster again/;
const configCases: {
  description: string;
  sources?: [string, string][];
  project?: boolean;
  edit?: () => void;
  error?: RegExp;
}[] = [
  {
    description: "an edit to the selected project's config while confirmation is open blocks the update",
    edit: () => { state.configContents = editedContents; },
    error: changed,
  },
  {
    description: "a config that becomes unreadable while confirmation is open blocks the update",
    edit: () => { state.configContents = undefined; },
    error: /Cannot read the KSail configuration\..*run Update Cluster again/,
  },
  { description: "an unchanged config lets the confirmed update run in the selected project" },
  {
    description: "an edit to the user config blocks the update when system and project configs also exist",
    sources: [[userConfig, originalContents], [systemConfig, originalContents]],
    edit: () => { state.configSources.set(userConfig, editedContents); },
    error: changed,
  },
  {
    description: "an edit to the system config blocks the update when there is no user config",
    sources: [[systemConfig, originalContents]],
    edit: () => { state.configSources.set(systemConfig, editedContents); },
    error: changed,
  },
  {
    description: "a new user config takes precedence over the previewed system config even with the same contents",
    sources: [[systemConfig, originalContents]],
    edit: () => { state.configSources.set(userConfig, originalContents); },
    error: changed,
  },
  {
    description: "an unchanged user config lets the update run without a project-local file",
    sources: [[userConfig, originalContents]],
    project: false,
  },
  {
    description: "an unchanged user config lets the update run when a lower-priority system config changes",
    sources: [[userConfig, originalContents], [systemConfig, originalContents]],
    edit: () => { state.configSources.set(systemConfig, editedContents); },
  },
  {
    description: "an edit to ksail.json blocks the update when ksail.yaml also exists in the project directory",
    sources: [[projectJson, '{"spec":{"cluster":{"workers":1}}}']],
    edit: () => { state.configSources.set(projectJson, '{"spec":{"cluster":{"workers":2}}}'); },
    error: changed,
  },
  {
    description: "a config that appears during confirmation invalidates a preview made with defaults",
    project: false,
    edit: () => { state.configSources.set(userConfig, originalContents); },
    error: changed,
  },
];

for (const { description, sources = [], project = true, edit, error } of configCases) {
  test(description, async () => {
    prepareUpdate(edit);
    if (!project) { state.config = ""; }
    for (const [file, contents] of sources) { state.configSources.set(file, contents); }

    await run("update", 1, 0, "Update");

    assert.equal(openConfigHandles.size, 0, "all config handles must be closed");
    assert.deepEqual(keys, []);
    assert.deepEqual(calls, error ? [discover, preview] : [discover, preview, apply]);
    assert.match(messages.join("\n"), error ?? /Cluster "lab" updated successfully/);
  });
}
