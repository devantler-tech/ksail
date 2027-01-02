/** A small, keyboard-driven VS Code surface for tests of the registered commands. */
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { registerHooks } from "node:module";
import { pathToFileURL } from "node:url";
import type { CommandDeps } from "../commands/index.js";
import type { TerminalOptions } from "vscode";

registerHooks({
  resolve(id, context, next) {
    return id === "vscode" || id === "child_process" || id === "node:fs/promises"
      ? { shortCircuit: true, url: pathToFileURL(__filename).href }
      : next(id, context);
  },
});

export const binary = "/mock tools/ksail";
export const calls: { args: string[]; cwd: string }[] = [];
export const messages: string[] = [];
export const output: string[] = [];
export const terminals: TerminalOptions[] = [];
export const keys: (string | number)[] = [];
export const folder = (fsPath: string) => ({ uri: { fsPath } });
export const Uri = { file: (fsPath: string) => ({ fsPath }) };
export const saves: string[] = [];
export const extensions: string[] = [];
export const openConfigHandles = new Set<symbol>();
export const state = {
  config: "",
  configContents: "" as string | undefined,
  configSources: new Map<string, string | undefined>(),
  list: "[]",
  updatePreview: { stdout: "", stderr: "" },
  beforeWarningAnswer: undefined as (() => void) | undefined,
};
export const workspace = {
  workspaceFolders: [folder("/one")],
  getConfiguration: () => ({ get: () => binary }),
};

export async function lstat(file: string) {
  if (file !== state.config && !state.configSources.has(file)) {
    throw Object.assign(new Error(), { code: "ENOENT" });
  }
  return { isDirectory: () => false };
}

export async function open(file: string) {
  await lstat(file);
  const contents = file === state.config ? state.configContents : state.configSources.get(file);
  const handle = Symbol();
  openConfigHandles.add(handle);
  return {
    async stat() { return { isDirectory: () => false, isFile: () => true }; },
    async readFile() {
      if (contents === undefined) { throw Object.assign(new Error(), { code: "EACCES" }); }
      return Buffer.from(contents);
    },
    async close() { openConfigHandles.delete(handle); },
  };
}

export function spawn(_file: string, args: string[], options: { cwd: string }) {
  const proc = Object.assign(new EventEmitter(), {
    stdout: new EventEmitter(), stderr: new EventEmitter(),
  });
  queueMicrotask(() => {
    if (args[0] !== "--version") {
      calls.push({ args, cwd: options.cwd });
    }
    if (args[0] === "cluster" && args[1] === "update" && args.includes("--dry-run")) {
      const { stdout, stderr } = state.updatePreview;
      if (stdout) { proc.stdout.emit("data", stdout); }
      if (stderr) { proc.stderr.emit("data", stderr); }
    } else {
      proc.stdout.emit("data", args[0] === "--version" ? "ksail version v7.42.0" : state.list);
    }
    proc.emit("close", 0);
  });
  return proc;
}

function input() {
  let accept: () => void;
  let hide: () => void;
  return {
    items: [] as unknown[],
    selectedItems: [] as unknown[],
    value: "",
    onDidAccept(fn: () => void) { accept = fn; },
    onDidHide(fn: () => void) { hide = fn; },
    onDidChangeValue() { return undefined; },
    dispose() { return undefined; },
    hide() { queueMicrotask(hide); },
    show() {
      const key = keys.shift();
      assert.notEqual(key, undefined, "unexpected wizard step");
      if (key === "Escape") { hide(); return; }
      if (typeof key === "number") { this.selectedItems = [this.items[key]]; }
      else if (key) { this.value = key; }
      accept();
    },
  };
}

const log = (message: string) => { messages.push(message); };
const outputChannel = {
  append: (value: string) => { output.push(value); },
  appendLine: (value: string) => { output.push(`${value}\n`); },
  show: () => undefined,
};
export const ProgressLocation = { Notification: 15, Window: 10 };
export const window = {
  createQuickPick: input,
  createInputBox: input,
  createOutputChannel: () => outputChannel,
  withProgress: (_: unknown, task: (progress: unknown) => unknown) => task({ report() { return undefined; } }),
  showWorkspaceFolderPick: () => workspace.workspaceFolders[Number(keys.shift())],
  showQuickPick: (items: unknown[]) => items[Number(keys.shift())],
  showInformationMessage: log,
  showErrorMessage: log,
  showWarningMessage: async (message: string) => {
    log(message);
    state.beforeWarningAnswer?.();
    return keys.shift();
  },
  showSaveDialog: ({ defaultUri, filters }: { defaultUri: { fsPath: string }; filters: Record<string, string[]> }) => {
    extensions.push(...Object.values(filters).flat());
    saves.push(defaultUri.fsPath);
    return undefined;
  },
  showOpenDialog: (options: { canSelectFolders?: boolean }) =>
    [{ fsPath: options.canSelectFolders ? "/talos" : "/archive.tar.gz" }],
  createTerminal: (options: TerminalOptions) => {
    terminals.push(options);
    return { show() { return undefined; }, sendText: log };
  },
};

const handlers = new Map<string, () => Promise<void>>();
export const commands = {
  registerCommand: (id: string, handler: () => Promise<void>) => handlers.set(id, handler),
  executeCommand: (id: string) => handlers.get(id)!(),
};

export async function run(command: string, ...steps: (string | number)[]) {
  if (!handlers.size) {
    const { registerCommands } = await import("../commands/index.js");
    registerCommands({
      context: { subscriptions: [] }, outputChannel,
      cloudExplorerAPI: { available: false }, refreshAllViews() { return undefined; },
    } as unknown as CommandDeps);
  }
  keys.splice(0, keys.length, ...steps);
  calls.length = messages.length = output.length = terminals.length = 0;
  await commands.executeCommand("ksail.cluster." + command);
}
