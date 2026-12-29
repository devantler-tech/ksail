import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";
import { pathToFileURL } from "node:url";
import type { InputBoxOptions, OutputChannel } from "vscode";

// Provide the input API to the real wizard. Never launch a CLI from this test.
export const extensions = { getExtension: () => undefined };
export const workspace = { getConfiguration: () => { throw new Error("Unexpected CLI call"); } };
let input = "";
let validation: string | undefined;
export const window = {
  async showInputBox(options: InputBoxOptions) {
    const error = await options.validateInput?.(input);
    validation = typeof error === "string" ? error : undefined;
    return validation ? undefined : input;
  },
};

const hook = registerHooks({
  resolve(id, context, next) {
    return id === "vscode"
      ? { shortCircuit: true, url: pathToFileURL(__filename).href }
      : next(id, context);
  },
});
const prompts = import("../commands/prompts.js");
const provider = import("../kubernetes/clusterProvider.js");
test.after(() => hook.deregister());

test("a cluster name must start with a letter, as in ValidateClusterName", async () => {
  const { promptClusterName } = await prompts;
  input = "1-dev";
  assert.equal(await promptClusterName(), undefined);
  assert.match(validation ?? "", /letter/);
  input = "a-1";
  assert.equal(await promptClusterName(), input);
});

test("node counts never round down or ignore trailing text", async () => {
  const { promptNumber } = await prompts;
  for (input of ["1.5", "2nodes", "-1", "", "101"]) {
    assert.equal(await promptNumber("Workers", 0, 0), undefined, input);
    assert.ok(validation);
  }
  input = "0";
  assert.equal(await promptNumber("Workers", 0, 0), 0);
});

test("the Kubernetes form blocks invalid submissions before starting creation", async () => {
  const { createKSailClusterProvider } = await provider;
  const output = { appendLine: () => assert.fail("Unexpected CLI output") } as unknown as OutputChannel;
  const ksail = createKSailClusterProvider(output);
  const pages: string[] = [];
  const wizard = { async showPage(html: unknown) { pages.push(String(html)); } };
  ksail.next(wizard, "create", { sendingStep: "selectClusterType" });
  assert.match(pages[0], /onsubmit=.*onNext/);
  assert.match(pages[0], /type="submit"/);
  assert.match(pages[0], /button:focus[^}]*outline-offset: 2px/);

  const valid = {
    sendingStep: "ksail-configure", clusterName: "dev", distribution: "Vanilla",
    provider: "Docker", cni: "Default", gitopsEngine: "None", controlPlanes: "1", workers: "0",
  };
  for (const bad of [{ clusterName: "1-dev" }, { controlPlanes: "0" }, { workers: "1.5" }]) {
    ksail.next(wizard, "create", { ...valid, ...bad });
    assert.match(pages.at(-1) ?? "", /role="alert"/);
  }
});
