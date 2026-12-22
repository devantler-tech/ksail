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
    throw new Error(`KSail does not manage cluster "${target.name}", so it cannot change it`);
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

/**
 * Find the managed clusters that a kubeconfig context can stand for: the same
 * name, and the same distribution when the context tells it.
 */
export function findManagedClusters(
  clusters: ClusterInfo[],
  name: string,
  distribution?: string
): ClusterInfo[] {
  return clusters.filter(
    (cluster) =>
      cluster.provider !== "" &&
      cluster.name === name &&
      (!distribution || cluster.distribution?.toLowerCase() === distribution.toLowerCase())
  );
}
