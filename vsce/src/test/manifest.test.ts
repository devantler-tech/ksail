import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const manifest = JSON.parse(readFileSync("package.json", "utf8"));

// The Kubernetes extension waits for an answer to "Kubeconfig not found. Add a
// new one?" before it starts, and ours waits for it. Before the first cluster
// there is no kubeconfig, so its view and KSail's entry would never load.
test("the Kubernetes view does not wait for a kubeconfig", () => {
  assert.ok(manifest.extensionDependencies.includes("ms-kubernetes-tools.vscode-kubernetes-tools"));
  assert.deepEqual(manifest.contributes.configurationDefaults["vs-kubernetes"], {
    "vs-kubernetes.suppress-kubeconfig-not-found-alerts": true,
  });
});

test("the empty Kubernetes view offers the first cluster", () => {
  const [welcome] = manifest.contributes.viewsWelcome;
  assert.ok(manifest.activationEvents.includes(`onView:${welcome.view}`));
  const [, command] = /^\[.+\]\(command:(.+)\)$/m.exec(welcome.contents) ?? [];
  assert.ok(manifest.contributes.commands.some((entry: { command: string }) => entry.command === command));
});
