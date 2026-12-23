/**
 * Unit tests for choosing the cluster that a command acts on.
 */

import assert from "node:assert/strict";
import test from "node:test";
import type { ClusterInfo } from "../ksail/clusterList.js";
import { chooseCluster, chooseContext, clusterTargetArgs, contextNameArgs } from "../ksail/clusterTarget.js";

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

test("backup and restore use exactly the context that was clicked", async () => {
  const questions = asking([onDocker]);
  assert.deepEqual(await chooseContext({ ...questions, clickedContext: "hetzner-main" }), {
    name: "hetzner-main", context: "hetzner-main",
  });
  assert.deepEqual(contextNameArgs("hetzner-main"), ["--name", "hetzner-main (unmanaged)"]);
  assert.equal(questions.offered.length, 0);
});

test("backup and restore use the context of the chosen provider's cluster", async () => {
  const both = [onDocker, onHetzner];
  assert.equal((await chooseContext({ ...asking(both), listed: onHetzner }))?.context, "admin@dev");
  assert.equal((await chooseContext(asking(both, onDocker)))?.context, "kind-dev");
  assert.equal(await chooseContext(asking(both)), undefined);

  const nested: ClusterInfo = { name: "dev", provider: "Kubernetes", distribution: "K3s" };
  assert.equal((await chooseContext(asking([nested], nested)))?.context, "k3k-dev");
});

test("backup and restore refuse a context that is unknown or shared", async () => {
  const eks: ClusterInfo = { name: "dev", provider: "aws", distribution: "EKS" };
  await assert.rejects(chooseContext(asking([eks, onDocker], eks)), /does not know the kubeconfig context/);

  const localTalos: ClusterInfo = { name: "dev", provider: "docker", distribution: "Talos" };
  await assert.rejects(chooseContext(asking([localTalos, onHetzner], localTalos)), /Several providers/);
});
