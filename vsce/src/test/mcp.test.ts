import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";
import { pathToFileURL } from "node:url";
import type { CancellationToken } from "vscode";

registerHooks({
  resolve(id, context, next) {
    return id === "vscode"
      ? { shortCircuit: true, url: pathToFileURL(__filename).href }
      : next(id, context);
  },
});

let binary = "   ";
export const workspace = {
  getConfiguration: () => ({ get: () => binary }),
  workspaceFolders: [{ uri: "/one" }, { uri: "/two" }],
};
export class EventEmitter { event = () => undefined; }
export class McpStdioServerDefinition {
  constructor(public label: string, public command: string, public args: string[]) {}
}

test("MCP uses the CLI path from Settings and the first workspace folder", async () => {
  const { KSailMcpServerDefinitionProvider } = await import("../mcp/serverProvider.js");
  const provider = new KSailMcpServerDefinitionProvider();
  const token = { isCancellationRequested: false } as CancellationToken;
  const [first] = await provider.provideMcpServerDefinitions(token) ?? [];
  assert.ok(first && "command" in first);
  assert.equal(first.command, "ksail");
  assert.deepEqual(first.args, ["open", "mcp"]);
  assert.equal(first.cwd, "/one");

  binary = "/mock tools/ksail";
  const [next] = await provider.provideMcpServerDefinitions(token) ?? [];
  assert.ok(next && "command" in next);
  assert.equal(next.command, binary);
  assert.equal(await provider.resolveMcpServerDefinition(first, token), undefined);
});
