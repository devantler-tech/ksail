/**
 * Which cluster a command acts on.
 *
 * Two providers can each have a cluster with the same name, so a name alone is
 * not enough for a command that changes or deletes a cluster.
 *
 * This module is intentionally vscode-free so it can be unit-tested directly.
 */

import { stripVTControlCharacters } from "node:util";
import type { ClusterInfo } from "./clusterList.js";
import { parseClusterName, writtenContext } from "./contexts.js";

/** One cluster on one provider. */
export interface ClusterTarget {
  name: string;
  provider: string;
}

/** Refuse a cluster that KSail does not manage. */
export function requireProvider<T extends ClusterTarget>(target: T): T {
  if (!target.provider) {
    throw new Error(`KSail does not know the provider of cluster "${target.name}", so it cannot change it`);
  }
  return target;
}

/**
 * Build the arguments of a `ksail cluster <verb>` command for exactly this cluster.
 *
 * Throws when the provider is unknown: KSail would then look for the name on
 * its own and could find another cluster.
 */
export function clusterTargetArgs(verb: string, target: ClusterTarget): string[] {
  requireProvider(target);
  return ["cluster", verb, "--name", target.name, "--provider", target.provider];
}

/** How a user pointed at a cluster, and how to look it up and ask. */
export interface ClusterChoice {
  /** The entry of KSail's own cluster list that the user clicked. */
  listed?: ClusterTarget;
  /** The cluster name from the kubeconfig context that the user clicked. */
  contextCluster?: string;
  list: () => Promise<ClusterInfo[]>;
  /** Ask the user for one of these clusters, shown with their providers. */
  pick: (clusters: ClusterInfo[]) => Promise<ClusterInfo | undefined>;
}

/**
 * Choose exactly one cluster for a command that changes or deletes it.
 *
 * A kubeconfig context does not tell its provider, and the cluster list leaves
 * out providers that KSail cannot reach. So a single match can still be another
 * cluster with the same name, and the user confirms it.
 *
 * Returns undefined when the user cancels.
 */
export async function chooseCluster(choice: ClusterChoice): Promise<ClusterTarget | undefined> {
  if (choice.listed) {
    return requireProvider(choice.listed);
  }

  const managed = (await choice.list()).filter((cluster) => cluster.provider !== "");
  if (!choice.contextCluster) {
    return choice.pick(managed);
  }

  const matches = managed.filter((cluster) => cluster.name === choice.contextCluster);
  if (matches.length === 0) {
    throw new Error(
      `KSail did not find cluster "${choice.contextCluster}" on any provider that it can reach`
    );
  }
  return choice.pick(matches);
}

/** A cluster and the kubeconfig context that reaches it. */
export interface ContextTarget {
  name: string;
  context: string;
}

/** How a user pointed at a cluster to back up or restore. */
export interface ContextChoice {
  /** The kubeconfig context that the user clicked. */
  clickedContext?: string;
  /** The entry of KSail's own cluster list that the user clicked. */
  listed?: ClusterInfo;
  list: () => Promise<ClusterInfo[]>;
  /** Ask the user for one of these clusters, shown with their providers. */
  pick: (clusters: ClusterInfo[]) => Promise<ClusterInfo | undefined>;
}

/**
 * Choose exactly one kubeconfig context to back up or restore.
 *
 * These commands reach a cluster through its context, not its provider. When the
 * context of a chosen cluster is unknown, or another provider has a cluster with
 * the same name, this throws instead of guessing.
 *
 * Returns undefined when the user cancels.
 */
export async function chooseContext(choice: ContextChoice): Promise<ContextTarget | undefined> {
  if (choice.clickedContext) {
    const context = choice.clickedContext;
    return { name: parseClusterName(context) ?? context, context };
  }

  const clusters = await choice.list();
  const chosen = choice.listed ?? (await choice.pick(clusters));
  if (!chosen) {
    return undefined;
  }

  if (chosen.provider === "") {
    // KSail lists a cluster that it does not manage under the name of its context.
    return { name: chosen.name, context: chosen.name };
  }

  const context = writtenContext(chosen);
  if (!context) {
    throw new Error(
      `KSail does not know the kubeconfig context of cluster "${chosen.name}". Start from its context in the Kubernetes view instead`
    );
  }

  // The list does not always know the distribution, so the name alone decides whether
  // two clusters may share a context.
  if (clusters.some((c) => c.name === chosen.name && c.provider !== "" && c.provider !== chosen.provider)) {
    throw new Error(
      `Several providers have a cluster "${chosen.name}", so KSail cannot tell which one the context "${context}" reaches. Start from its context in the Kubernetes view instead`
    );
  }
  return { name: chosen.name, context };
}

/**
 * Build the arguments that name exactly this context. KSail reads the mark, which
 * its own cluster list uses, as "this context and no other".
 */
export function contextNameArgs(context: string): string[] {
  return ["--name", `${context} (unmanaged)`];
}

/** Build the arguments that only show what an update of this cluster would change. */
export function updatePreviewArgs(target: ClusterTarget): string[] {
  return [...clusterTargetArgs("update", target), "--dry-run"];
}

interface UpdatePreview {
  output: string;
  checkConfig: () => Promise<void>;
}

/** What an update needs from the editor. Both commands get their KSail arguments from here. */
export interface UpdateSteps {
  /** Show what would change and keep a check for the configuration that was previewed. */
  preview: (args: string[]) => Promise<UpdatePreview>;
  /** Show the question with one button. Resolves to the button that was chosen, if any. */
  ask: (question: string, button: string) => Promise<string | undefined>;
  apply: (args: string[]) => Promise<void>;
}

/** The question can stay open for hours, and by then other changes could be applied than shown. */
const previewLifetimeMinutes = 10;

// All previews write to one KSail output, so only the last one stands for what the user sees there.
let previewRunning = false;
let lastPreview = 0;
const applyingUpdates = new Set<string>();

/** Update a cluster only after the user saw the changes and agreed soon after. */
export async function updateAfterPreview(
  target: ClusterTarget,
  steps: UpdateSteps,
  now: () => number = Date.now
): Promise<void> {
  const updateKey = JSON.stringify([target.provider.toLowerCase(), target.name]);
  if (applyingUpdates.has(updateKey)) {
    throw new Error(`An update is already running for cluster "${target.name}" on ${target.provider}`);
  }
  if (previewRunning) {
    throw new Error("KSail is already checking what an update would change. Try again when that is done");
  }
  previewRunning = true;
  const thisPreview = ++lastPreview;
  let preview: UpdatePreview;
  let shownAt: number;
  try {
    preview = await steps.preview(updatePreviewArgs(target));
    if (preview.output.trim() === "") {
      throw new Error("KSail did not say what would change, so nothing was updated. Check the ksail.binaryPath setting");
    }
    shownAt = now();
    await preview.checkConfig();
  } finally {
    previewRunning = false;
  }
  const button = "Update";
  // Match the summary lines emitted by writeSummaryLine in pkg/cli/cmd/cluster/render.go.
  const hasUnknownComponents = stripVTControlCharacters(preview.output).split(/\r?\n/).some((line) =>
    /^ℹ Detected [1-9]\d* configuration change\(s\); [1-9]\d* component\(s\) have an unknown baseline \(current cluster state could not be read\):$/.test(line) ||
    /^ℹ Current cluster state could not be read; [1-9]\d* component\(s\) shown as Unknown:$/.test(line)
  );
  const unknownStateWarning = hasUnknownComponents ? " KSail could not verify some components." : "";
  // A Talos update on Hetzner deletes the autoscaler's servers and lets it create new ones (#9151).
  const autoscalerWarning = target.provider.toLowerCase() === "hetzner"
    ? " The update can delete and replace the autoscaler's servers with the data on them."
    : "";
  const question =
    `Update cluster "${target.name}" on ${target.provider}? This applies the changes shown in the KSail output.${unknownStateWarning} Review the KSail plan for node restarts and version changes.${autoscalerWarning} Use a terminal to recreate the cluster, wipe its disks or reduce its number of nodes. KSail can apply version upgrades before it refuses those operations.`;
  if ((await steps.ask(question, button)) !== button) {
    return;
  }
  checkCurrentPreview();
  await preview.checkConfig();
  checkCurrentPreview();
  applyingUpdates.add(updateKey);
  try {
    await steps.apply(clusterTargetArgs("update", target));
  } finally {
    applyingUpdates.delete(updateKey);
  }

  function checkCurrentPreview(): void {
    if (thisPreview !== lastPreview) {
      throw new Error("The KSail output now shows a newer check. Run Update Cluster again to see what would change");
    }
    // Below zero when the clock was set back. A steady clock would not count the time a laptop sleeps.
    const age = now() - shownAt;
    if (age < 0 || age > previewLifetimeMinutes * 60_000) {
      throw new Error(
        `An answer counts for ${previewLifetimeMinutes} minutes after the changes are shown. Run Update Cluster again to see what would change now`
      );
    }
  }
}
