import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import type { KSailResult } from "../ksail/binary.js";

// Substitute only VS Code and CLI execution, keeping the real command wrappers.
registerHooks({
  resolve(id, context, next) {
    if (id === "vscode" || (id === "./binary.js" && context.parentURL?.endsWith("/ksail/clusters.js"))) {
      return { shortCircuit: true, url: pathToFileURL(__filename).href };
    }
    return next(id, context);
  },
});

let reply: KSailResult | Promise<KSailResult>;
const warnings: string[] = [];
export const runKsailCommand = async () => reply;
const progress: string[] = [];
export const ProgressLocation = { Window: 10, Notification: 15 };
export const window = {
  withProgress: ({ title }: { title: string }, run: () => Promise<unknown>) => {
    progress.push(title);
    return run();
  },
  showWarningMessage: (message: string) => warnings.push(message),
};

test("a successful list can still warn that Docker clusters are missing", async () => {
  const { listClusters } = await import("../ksail/clusters.js");
  reply = {
    exitCode: 0,
    stdout: "[]",
    stderr: "Warning: Docker cannot be reached, so clusters in Docker are not listed",
  };
  await assert.rejects(listClusters(), /start Docker/i);
  reply.stdout = '[{"name":"edge","provider":"omni"}]';
  assert.equal((await listClusters())[0].name, "edge");
  assert.match(warnings[0], /start Docker/i);
});

test("a failed create explains what to do when Docker is down", async () => {
  const { createCluster } = await import("../ksail/clusters.js");
  reply = { exitCode: 1, stderr: "Cannot connect to the Docker daemon.", stdout: "" };
  await assert.rejects(createCluster(), /start Docker/i);
});

test("an older CLI rejecting --output gives upgrade guidance", async () => {
  const { listClusters } = await import("../ksail/clusters.js");
  reply = { exitCode: 1, stderr: "unknown flag: --output", stdout: "" };
  await assert.rejects(listClusters(), /update the KSail CLI/i);
});

test("incompatible list output is distinct from an empty cluster list", async () => {
  const { listClusters } = await import("../ksail/clusters.js");
  for (const stdout of ["PROVIDER CLUSTER\ndocker dev", "{}", "[{}]", ""]) {
    reply = { exitCode: 0, stdout, stderr: "" };
    await assert.rejects(listClusters(), /ksail cluster list --output json/i);
  }
  reply = { exitCode: 0, stdout: "[\n]", stderr: "" };
  assert.deepEqual(await listClusters(), []);
});

export class EventEmitter {
  fire() { return undefined; }
}
export class TreeItem {
  constructor(public label: string) {}
}

test("refresh during slow startup still shows the newly created cluster", async () => {
  const { KSailCloudTreeDataProvider } = await import("../kubernetes/cloudProvider.js");
  let finish!: (result: KSailResult) => void;
  reply = new Promise((resolve) => { finish = resolve; });
  const tree = new KSailCloudTreeDataProvider({
    appendLine: () => undefined,
  } as unknown as import("vscode").OutputChannel);
  reply = { exitCode: 0, stdout: '[{"name":"new","provider":"omni"}]', stderr: "" };
  tree.refresh();
  finish({ exitCode: 0, stdout: "[]", stderr: "" });
  await setImmediate();
  assert.deepEqual(tree.getChildren().map((c) => "name" in c && c.name), ["new"]);

  reply = { exitCode: 1, stderr: "unknown flag: --output", stdout: "" };
  tree.refresh();
  await setImmediate();
  assert.equal(tree.getTreeItem(tree.getChildren()[0]).command?.command, "ksail.showOutput");

  reply = { exitCode: 0, stdout: "[]", stderr: "" };
  tree.refresh();
  await setImmediate();
  assert.equal(tree.getTreeItem(tree.getChildren()[0]).command?.command, "ksail.cluster.create");
});

test("show progress while waiting for the cluster picker", async () => {
  const { listClusters } = await import("../ksail/clusters.js");
  progress.length = 0;
  reply = { exitCode: 0, stdout: "[]", stderr: "" };
  await listClusters();
  assert.match(progress[0], /listing.*clusters/i);
});
