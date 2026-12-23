/**
 * Unit tests for choosing the cluster that a command acts on.
 */

import assert from "node:assert/strict";
import test from "node:test";
import type { ClusterInfo } from "../ksail/clusterList.js";
import { chooseCluster, clusterTargetArgs } from "../ksail/clusterTarget.js";

const onDocker: ClusterInfo = { name: "dev", provider: "docker", distribution: "Vanilla" };
const onHetzner: ClusterInfo = { name: "dev", provider: "hetzner", distribution: "Talos" };
const unmanaged: ClusterInfo = { name: "dev", provider: "", distribution: "" };
const other: ClusterInfo = { name: "dev-eu", provider: "hetzner", distribution: "Talos" };

/** Answer the question with one cluster, and record what was offered. */
function asking(clusters: ClusterInfo[], answer?: ClusterInfo) {
  const offered: ClusterInfo[][] = [];
  return {
    offered,
    list: async () => clusters,
    pick: async (choices: ClusterInfo[]) => {
      offered.push(choices);
      return answer;
    },
  };
}

test("a command names both the cluster and its provider", () => {
  for (const verb of ["delete", "start", "stop", "update"]) {
    assert.deepEqual(clusterTargetArgs(verb, { name: "dev", provider: "hetzner" }), [
      "cluster", verb, "--name", "dev", "--provider", "hetzner",
    ]);
  }
});

test("a cluster without a provider is refused", async () => {
  assert.throws(() => clusterTargetArgs("delete", unmanaged), /provider of cluster "dev"/);
  await assert.rejects(
    chooseCluster({ ...asking([onDocker]), listed: unmanaged }),
    /provider of cluster "dev"/
  );
});

test("a cluster from KSail's own list is used without a question", async () => {
  const questions = asking([onDocker, onHetzner]);
  assert.equal(await chooseCluster({ ...questions, listed: onHetzner }), onHetzner);
  assert.equal(questions.offered.length, 0);
});

test("a context asks which provider, and offers every cluster with that name", async () => {
  const questions = asking([onDocker, onHetzner, unmanaged, other], onHetzner);
  assert.equal(await chooseCluster({ ...questions, contextCluster: "dev" }), onHetzner);
  assert.deepEqual(questions.offered, [[onDocker, onHetzner]]);
});

test("a context asks even when the list shows only one cluster, as others may be missing", async () => {
  const questions = asking([onDocker]);
  assert.equal(await chooseCluster({ ...questions, contextCluster: "dev" }), undefined);
  assert.deepEqual(questions.offered, [[onDocker]]);
});

test("a context without a cluster is refused", async () => {
  const questions = asking([unmanaged, other]);
  await assert.rejects(chooseCluster({ ...questions, contextCluster: "dev" }), /did not find cluster "dev"/);
  assert.equal(questions.offered.length, 0);
});

test("without a target, only clusters with a provider are offered", async () => {
  const questions = asking([onDocker, unmanaged, other], other);
  assert.equal(await chooseCluster(questions), other);
  assert.deepEqual(questions.offered, [[onDocker, other]]);
});
