/**
 * Unit tests for choosing the cluster that a command acts on.
 */

import assert from "node:assert/strict";
import test from "node:test";
import type { ClusterInfo } from "../ksail/clusterList.js";
import { chooseCluster, chooseContext, clusterTargetArgs, contextNameArgs, updateAfterPreview, updatePreviewArgs } from "../ksail/clusterTarget.js";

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
  const clusters = [onDocker, unmanaged, other];
  assert.equal((await chooseContext({ ...asking(clusters), listed: other }))?.context, "admin@dev-eu");
  assert.equal((await chooseContext(asking(clusters, onDocker)))?.context, "kind-dev");
  assert.equal((await chooseContext(asking(clusters, unmanaged)))?.context, "dev");
  assert.equal(await chooseContext(asking(clusters)), undefined);

  for (const [distribution, context] of [["K3s", "k3k-dev"], ["VCluster", "vcluster-dev"]]) {
    const nested: ClusterInfo = { name: "dev", provider: "Kubernetes", distribution };
    assert.equal((await chooseContext(asking([nested], nested)))?.context, context);
  }
});

test("backup and restore refuse an unknown context and a name on two providers", async () => {
  const eks: ClusterInfo = { name: "dev", provider: "aws", distribution: "EKS" };
  await assert.rejects(chooseContext(asking([eks, onDocker], eks)), /does not know the kubeconfig context/);

  // KSail lists every Hetzner cluster as Talos, so the distributions do not tell them apart.
  await assert.rejects(chooseContext(asking([onDocker, onHetzner], onDocker)), /Several providers/);
  await assert.rejects(chooseContext({ ...asking([onDocker, onHetzner]), listed: onHetzner }), /Several providers/);
});

test("a preview runs the update with --dry-run", () => {
  assert.deepEqual(updatePreviewArgs(onHetzner), [
    "cluster", "update", "--name", "dev", "--provider", "hetzner", "--dry-run",
  ]);
});

const applied = "cluster update --name dev --provider hetzner";
const shown = `${applied} --dry-run`;
const asked = 'Update cluster "dev" on hetzner';

async function previewChanges(output = "changes") {
  return { output, checkConfig: async () => undefined };
}

/** Run an update and record its steps. */
async function updating(answer: string | undefined, previewError?: Error, answeredAfterMinutes = 1, output = "changes") {
  const steps: string[] = [];
  let time = 0;
  const run = updateAfterPreview(onHetzner, {
    preview: async (args) => {
      steps.push(args.join(" "));
      if (previewError) { throw previewError; }
      return previewChanges(output);
    },
    ask: async (question) => {
      steps.push(question.split("?")[0]);
      time += answeredAfterMinutes * 60_000;
      return answer;
    },
    apply: async (args) => { steps.push(args.join(" ")); },
  }, () => time);
  return { steps, run };
}

test("an update shows the changes, asks, and then applies them", async () => {
  const { steps, run } = await updating("Update");
  await run;
  assert.deepEqual(steps, [shown, asked, applied]);
});

test("the question names what an update on Hetzner can delete", async () => {
  const questions: string[] = [];
  for (const target of [onHetzner, onDocker]) {
    await updateAfterPreview(target, {
      preview: () => previewChanges(),
      ask: async (question) => { questions.push(question); return undefined; },
      apply: () => Promise.resolve(),
    });
  }
  assert.match(questions[0], /delete and replace the autoscaler's servers/);
  assert.doesNotMatch(questions[1], /autoscaler/);
  for (const question of questions) {
    assert.match(question, /Review the KSail plan for node restarts and version changes/);
    assert.doesNotMatch(question, /even for changes shown as in-place/);
    const terminalWarning = question.split(". ").find((sentence) => /\bterminal\b/.test(sentence));
    assert.ok(terminalWarning, "the question explains which changes need a terminal");
    assert.match(terminalWarning, /recreat.*wip.*(?:reduc|lower)/);
    assert.match(question, /(?:upgrade versions|version upgrades|version changes)[^.]*before[^.]*refus/i);
  }
});

test("the update question warns only for unknown-state preview summaries", async (t) => {
  const cases = [
    {
      name: "mixed changes and unknown components",
      output: "🔍 Change summary\r\n\x1b[34mℹ Detected 2 configuration change(s); 1 component(s) have an unknown baseline (current cluster state could not be read):\r\n\x1b[0m",
      warns: true,
    },
    {
      name: "unknown components only",
      output: "🔍 Change summary\nℹ Current cluster state could not be read; 3 component(s) shown as Unknown:\n",
      warns: true,
    },
    {
      name: "ordinary changes",
      output: "🔍 Change summary\nℹ Detected 2 configuration changes:\n",
      warns: false,
    },
    {
      name: "unrelated text about unknown components",
      output: "ℹ Current cluster state could not be read; 3 component(s) shown as Unknown: see logs\n" +
        "  Current cluster state could not be read; 3 component(s) shown as Unknown:\n",
      warns: false,
    },
  ];
  const warning = /KSail could not verify some components/;

  for (const { name, output, warns } of cases) {
    await t.test(name, async () => {
      const questions: string[] = [];
      await updateAfterPreview(onDocker, {
        preview: () => previewChanges(output),
        ask: async (question) => { questions.push(question); return undefined; },
        apply: () => assert.fail("the preview was applied without approval"),
      });
      assert.equal(questions.length, 1);
      if (warns) {
        assert.match(questions[0], warning);
      } else {
        assert.doesNotMatch(questions[0], warning);
      }
    });
  }
});

test("an update that the user does not confirm changes nothing", async () => {
  const { steps, run } = await updating(undefined);
  await run;
  assert.deepEqual(steps, [shown, asked]);
});

test("an update without a preview is neither offered nor applied", async () => {
  const { steps, run } = await updating("Update", new Error("unreachable"));
  await assert.rejects(run, /unreachable/);
  assert.deepEqual(steps, [shown]);
});

test("an empty preview is not offered as something to confirm", async () => {
  const { steps, run } = await updating("Update", undefined, 1, " \n");
  await assert.rejects(run, /did not say what would change/);
  assert.deepEqual(steps, [shown]);
});

test("a late answer to an old preview changes nothing", async () => {
  const { steps, run } = await updating("Update", undefined, 11);
  await assert.rejects(run, /counts for 10 minutes/);
  assert.deepEqual(steps, [shown, asked]);
});

test("a clock that was set back does not make an old preview count", async () => {
  const { steps, run } = await updating("Update", undefined, -60);
  await assert.rejects(run, /counts for 10 minutes/);
  assert.deepEqual(steps, [shown, asked]);
});

test("only the last preview can be confirmed, and two never run at once", async () => {
  const applied: string[] = [];
  const apply = async (args: string[]) => { applied.push(args.join(" ")); };
  const second = () => updateAfterPreview(onDocker, {
    preview: () => previewChanges(), ask: () => Promise.resolve("Update"), apply,
  });

  await updateAfterPreview(onHetzner, {
    preview: async () => { await assert.rejects(second(), /already checking/); return previewChanges(); },
    ask: () => Promise.resolve(undefined),
    apply,
  });
  assert.deepEqual(applied, []);

  await assert.rejects(updateAfterPreview(onHetzner, {
    preview: () => previewChanges(),
    ask: async () => { await second(); return "Update"; },
    apply,
  }), /newer check/);
  assert.deepEqual(applied, ["cluster update --name dev --provider docker"]);
});

const confirmedUpdate = {
  preview: () => previewChanges(),
  ask: () => Promise.resolve("Update"),
};

test("a newer preview supersedes a confirmation during the config check", async () => {
  let confirmed = false;
  await assert.rejects(updateAfterPreview(onHetzner, {
    preview: async () => ({
      output: "changes",
      checkConfig: async () => {
        if (confirmed) {
          await updateAfterPreview(onDocker, {
            preview: confirmedUpdate.preview,
            ask: () => Promise.resolve(undefined),
            apply: () => assert.fail("the newer preview was not confirmed"),
          });
        }
      },
    }),
    ask: async () => { confirmed = true; return "Update"; },
    apply: () => assert.fail("the older preview was superseded"),
  }), /newer check/);
});

test("an update in progress blocks previewing the same cluster regardless of provider case", async () => {
  const duplicateSteps = {
    ...confirmedUpdate,
    preview: () => assert.fail("the duplicate update started a preview"),
    apply: () => assert.fail("the duplicate update started applying"),
  };

  await updateAfterPreview(onHetzner, {
    ...confirmedUpdate,
    apply: async () => {
      for (const provider of [onHetzner.provider, "Hetzner"]) {
        await assert.rejects(
          updateAfterPreview({ ...onHetzner, provider }, duplicateSteps),
          /update is already running/
        );
      }
    },
  });

  const { steps, run } = await updating("Update");
  await run;
  assert.deepEqual(steps, [shown, asked, applied]);
});

test("an update in progress allows updates with a different provider or cluster name", async () => {
  const commands: string[] = [];

  await updateAfterPreview(onHetzner, {
    ...confirmedUpdate,
    apply: async () => {
      for (const target of [onDocker, other]) {
        await updateAfterPreview(target, {
          ...confirmedUpdate,
          apply: async (args) => { commands.push(args.join(" ")); },
        });
      }
    },
  });

  assert.deepEqual(commands, [
    "cluster update --name dev --provider docker",
    "cluster update --name dev-eu --provider hetzner",
  ]);
});

test("an update can be retried after applying fails", async () => {
  await assert.rejects(updateAfterPreview(onHetzner, {
    ...confirmedUpdate,
    apply: () => Promise.reject(new Error("update failed")),
  }), /update failed/);

  const { steps, run } = await updating("Update");
  await run;
  assert.deepEqual(steps, [shown, asked, applied]);
});
