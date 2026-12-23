/**
 * Which cluster a command acts on.
 *
 * Two providers can each have a cluster with the same name, so a name alone is
 * not enough for a command that changes or deletes a cluster.
 *
 * This module is intentionally vscode-free so it can be unit-tested directly.
 */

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
 * context of a chosen cluster is unknown, or another cluster has the same one,
 * this throws instead of guessing.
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

  const context = writtenContext(chosen);
  if (!context) {
    throw new Error(
      `KSail does not know the kubeconfig context of cluster "${chosen.name}". Start from its context in the Kubernetes view instead`
    );
  }

  const same = clusters.filter((cluster) => writtenContext(cluster) === context);
  if (same.some((cluster) => cluster.provider !== chosen.provider)) {
    throw new Error(
      `Several providers have a cluster "${chosen.name}" with the context "${context}", so KSail cannot tell which one it reaches`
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
