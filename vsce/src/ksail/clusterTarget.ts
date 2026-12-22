/**
 * Which cluster a command acts on.
 *
 * Two providers can each have a cluster with the same name, so a name alone is
 * not enough for a command that changes or deletes a cluster.
 *
 * This module is intentionally vscode-free so it can be unit-tested directly.
 */

import type { ClusterInfo } from "./clusterList.js";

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
 * Choose exactly one cluster for a command that stops, starts or deletes it.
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
