import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import test from "node:test";
import { getEnumValues } from "../ksail/enums.js";

const choices: (field: string, distribution: string) => string[] = getEnumValues;

test("both wizards follow the provider matrix generated from KSail's distribution metadata", () => {
  const page = resolve(__dirname, "../../../docs/src/content/docs/support-matrix.mdx");
  const rows = readFileSync(page, "utf8").split("\n").filter(line => line.startsWith("| "));
  const headers = rows[0].split("|").map(cell => cell.trim());
  for (const distribution of getEnumValues("distribution")) {
    const row = rows.find(line => line.startsWith(`| ${distribution} `));
    assert.ok(row, distribution);
    const cells = row.split("|");
    const providers = getEnumValues("provider").filter(name => cells[headers.indexOf(name)].includes("✅"));
    assert.deepEqual(choices("provider", distribution), providers, distribution);
  }
});

test("omit add-ons KSail skips on KWOK or manages through eks.yaml", () => {
  for (const distribution of ["EKS", "KWOK"]) {
    assert.deepEqual(choices("cni", distribution), ["Default"]);
    assert.ok(!choices("csi", distribution).includes("Enabled"));
  }
  assert.deepEqual(choices("cert-manager", "KWOK"), ["Disabled"]);
  assert.deepEqual(choices("policy-engine", "KWOK"), ["None"]);
  assert.deepEqual(choices("gitops-engine", "KWOK"), ["None", "ArgoCD"]);
  assert.ok(choices("gitops-engine", "Vanilla").includes("Flux"));
  assert.ok(choices("cni", "Talos").includes("Cilium"));
});
