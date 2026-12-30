/** Run only via firstCluster.sh, in a disposable VS Code extension host. */
import assert from "node:assert/strict";
import { readFile, writeFile } from "node:fs/promises";
import { join } from "node:path";
import * as vscode from "vscode";

export async function run(): Promise<void> {
  const root = process.env.KSAIL_TEST_ROOT;
  assert.ok(root && vscode.workspace.workspaceFolders?.[0].uri.fsPath === join(root, "empty"));
  const binary = join(root, "mock ksail");
  const config = vscode.workspace.getConfiguration("ksail");
  await config.update("binaryPath", binary, vscode.ConfigurationTarget.Global);
  // A missing executable should offer recovery without starting a wizard.
  await Promise.race([
    vscode.commands.executeCommand("ksail.cluster.create"),
    new Promise((_, reject) => {
      setTimeout(() => reject(new Error("Missing CLI opened a wizard")), 12_000).unref();
    }),
  ]);

  await writeFile(binary, `#!/bin/sh
echo "$*" >> "$KSAIL_TEST_ROOT/argv"
case "$*" in
  --version) echo "ksail version v7.42.0" ;;
  "cluster list --output json")
    if test -f created; then
      echo '[{"name":"local","provider":"docker","distribution":"Vanilla","status":"Running"}]'
    else
      echo '[]'
    fi ;;
  "cluster create") touch created ;;
  *) exit 1 ;;
esac
`, { mode: 0o700 });

  // Accept the first QuickPick entry once the editor presents it.
  const accept = setInterval(() => {
    void vscode.commands.executeCommand("workbench.action.acceptSelectedQuickOpenItem");
  }, 200);
  try {
    await vscode.commands.executeCommand("ksail.cluster.create");
  } finally {
    clearInterval(accept);
  }
  await readFile(join(root, "empty", "created"));
  for (let attempt = 0; attempt < 50; attempt++) {
    const log = await readFile(join(root, "argv"), "utf8");
    if (/^cluster create\n(?:.*\n)*cluster list --output json$/m.test(log)) {
      console.log("KSail first-cluster test passed", log);
      return;
    }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  assert.fail("Expected a cluster list refresh after creation");
}
