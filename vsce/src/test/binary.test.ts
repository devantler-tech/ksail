import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { join } from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";
import type { CommandDeps } from "../commands/index.js";

// Route only this test process's vscode import to the small API below.
registerHooks({
  resolve(id, context, next) {
    return id === "vscode"
      ? { shortCircuit: true, url: pathToFileURL(__filename).href }
      : next(id, context);
  },
});

let binary = "";
let choice = "";
const handlers = new Map<string, () => Promise<void>>();
const warnings: string[][] = [];
const opened: string[] = [];
export const workspace = { getConfiguration: () => ({ get: () => binary }) };
export const commands = {
  registerCommand: (id: string, handler: () => Promise<void>) => handlers.set(id, handler),
  executeCommand: (...args: string[]) => opened.push(...args),
};
export const env = { openExternal: (url: string) => opened.push(url) };
export const Uri = { parse: (url: string) => url };
export const ProgressLocation = { Window: 10 };
export const window = {
  createOutputChannel: () => ({}),
  withProgress: (_: unknown, task: () => Promise<void>) => task(),
  showErrorMessage: () => undefined,
  showWarningMessage: async (...args: string[]) => {
    warnings.push(args);
    return choice;
  },
};

test("a successful --version from a different executable is not KSail", async () => {
  const { isBinaryAvailable } = await import("../ksail/binary.js");
  binary = process.execPath;
  assert.equal(await isBinaryAvailable(), false);
});

test("an interrupted preview reports failure after printing part of its plan", {
  skip: process.platform === "win32" && "This fixture uses POSIX signal termination",
}, async () => {
  const { runKsailCommand } = await import("../ksail/binary.js");
  binary = process.execPath;
  const partialPlan = "Planned changes:\n  Upgrade Talos\n";
  const child = `process.stdout.write(${JSON.stringify(partialPlan)}, () => process.kill(process.pid, "SIGTERM"));`;

  const result = await runKsailCommand(["-e", child], __dirname);

  assert.equal(result.stdout, partialPlan);
  assert.notEqual(result.exitCode, 0);
  assert.match(result.stderr, /KSail was stopped by SIGTERM/);
});

test("offer installation and settings before starting either wizard with a missing CLI", async () => {
  const { registerCommands } = await import("../commands/index.js");
  registerCommands({
    context: { subscriptions: [] },
    outputChannel: { appendLine: () => undefined, show: () => undefined },
  } as unknown as CommandDeps);
  binary = join(__dirname, "missing ksail");
  choice = "Install KSail";
  await handlers.get("ksail.cluster.create")!();
  choice = "Open Settings";
  await handlers.get("ksail.cluster.init")!();
  assert.equal(warnings.length, 2);
  for (const [message, ...actions] of warnings) {
    assert.ok(message.includes(binary));
    assert.deepEqual(actions, ["Install KSail", "Open Settings"]);
  }
  assert.deepEqual(opened, [
    "https://ksail.devantler.tech/installation/",
    "workbench.action.openSettings", "ksail.binaryPath",
  ]);
});
