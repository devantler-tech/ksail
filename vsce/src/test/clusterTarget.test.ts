/**
 * Unit tests for choosing the cluster that a command acts on.
 */

import assert from "node:assert/strict";
import test from "node:test";
import type { ClusterInfo } from "../ksail/clusterList.js";
import { clusterTargetArgs, findManagedClusters } from "../ksail/clusterTarget.js";
import { parseContextDistribution } from "../ksail/contexts.js";

const clusters: ClusterInfo[] = [
  { name: "dev", provider: "docker", distribution: "Vanilla" },
  { name: "dev", provider: "docker", distribution: "Talos" },
  { name: "dev", provider: "hetzner", distribution: "Talos" },
  { name: "dev", provider: "", distribution: "" },
  { name: "dev-eu", provider: "hetzner", distribution: "Talos" },
];

test("a command names both the cluster and its provider", () => {
  for (const verb of ["delete", "start", "stop", "update"]) {
    assert.deepEqual(clusterTargetArgs(verb, { name: "dev", provider: "hetzner" }), [
      "cluster", verb, "--name", "dev", "--provider", "hetzner",
    ]);
  }
});

test("a cluster without a provider is refused", () => {
  assert.throws(
    () => clusterTargetArgs("delete", { name: "dev", provider: "" }),
    /does not manage cluster "dev"/
  );
});

test("clusters with the same name on two providers are both found", () => {
  assert.deepEqual(
    findManagedClusters(clusters, "dev", "talos").map((c) => c.provider),
    ["docker", "hetzner"]
  );
});

test("the distribution narrows the match, and unmanaged clusters are left out", () => {
  assert.deepEqual(findManagedClusters(clusters, "dev", "vanilla"), [clusters[0]]);
  assert.equal(findManagedClusters(clusters, "dev").length, 3);
  assert.deepEqual(findManagedClusters(clusters, "de"), []);
});

test("a context tells its distribution", () => {
  assert.equal(parseContextDistribution("kind-dev"), "vanilla");
  assert.equal(parseContextDistribution("admin@dev"), "talos");
  assert.equal(parseContextDistribution("dev"), undefined);
});
