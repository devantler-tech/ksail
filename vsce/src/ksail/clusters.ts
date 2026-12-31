/**
 * Cluster Operations
 *
 * Provides functions for managing KSail clusters via direct binary execution.
 */

import * as vscode from "vscode";
import { runKsailCommand, type KSailResult } from "./binary.js";
import { parseClusterListJson, type ClusterInfo } from "./clusterList.js";
import { clusterTargetArgs, type ClusterTarget, contextNameArgs } from "./clusterTarget.js";

export type { ClusterInfo, ClusterStatus } from "./clusterList.js";

/**
 * Common cluster options shared between create and init
 *
 * Types are strings to support dynamic schema-driven values.
 * The MCP schema determines the actual valid enum values.
 */
export interface CommonClusterOptions {
  name?: string;
  distribution?: string;
  provider?: string;
  cni?: string;
  csi?: string;
  metricsServer?: string;
  certManager?: string;
  policyEngine?: string;
  gitopsEngine?: string;
  controlPlanes?: number;
  workers?: number;
}

/**
 * Options for creating a cluster
 */
export interface CreateClusterOptions extends CommonClusterOptions {
  distributionConfigPath?: string;
}

/**
 * Options for deleting a cluster
 */
export interface DeleteClusterOptions {
  deleteStorage?: boolean;
  force?: boolean;
}

/**
 * Options for initializing a cluster
 */
export interface InitClusterOptions extends CommonClusterOptions {
  outputDir?: string;
  force?: boolean;
}

/**
 * Add common cluster options to CLI args array
 */
function addCommonClusterArgs(args: string[], options: CommonClusterOptions): void {
  const stringFlags: [keyof CommonClusterOptions, string][] = [
    ["name", "--name"],
    ["distribution", "--distribution"],
    ["provider", "--provider"],
    ["cni", "--cni"],
    ["csi", "--csi"],
    ["metricsServer", "--metrics-server"],
    ["certManager", "--cert-manager"],
    ["policyEngine", "--policy-engine"],
    ["gitopsEngine", "--gitops-engine"],
  ];

  for (const [key, flag] of stringFlags) {
    const value = options[key];
    if (typeof value === "string" && value) {
      args.push(flag, value);
    }
  }

  if (options.controlPlanes !== undefined) {
    args.push("--control-planes", options.controlPlanes.toString());
  }
  if (options.workers !== undefined) {
    args.push("--workers", options.workers.toString());
  }
}

// An unreachable Docker daemon is a warning even when the list exits successfully.
function dockerHint(message: string): string | undefined {
  if (/Docker (cannot be reached|is not running)|cannot connect to the Docker daemon/i.test(message)) {
    return "KSail cannot reach Docker. Start Docker or check your Docker connection, then try again.";
  }
  return undefined;
}

const cliHint = "Update the KSail CLI and check that ksail.binaryPath points to it.";

function failureDetail(result: KSailResult): string {
  const detail = result.stderr.trim() || result.stdout.trim();
  if (/unknown (flag|command)/i.test(detail)) {
    return `${detail.split("\n")[0]} ${cliHint}`;
  }
  return dockerHint(detail) ?? (detail || `KSail exited with code ${result.exitCode}. Check KSail: Show Output.`);
}

/**
 * List all clusters.
 *
 * Consumes `ksail cluster list --output json` (a JSON array of
 * { name, provider, distribution, status, ttl }) — the human table format is
 * shape-unstable (the TTL column is conditional) and is never parsed here.
 */
export async function listClusters(
  outputChannel?: vscode.OutputChannel
): Promise<ClusterInfo[]> {
  const result = await vscode.window.withProgress(
    {
      location: outputChannel ? vscode.ProgressLocation.Window : vscode.ProgressLocation.Notification,
      title: "Listing KSail clusters...",
    },
    () => runKsailCommand(["cluster", "list", "--output", "json"], undefined, outputChannel, 30_000)
  );

  if (result.exitCode !== 0) {
    throw new Error(`Failed to list clusters: ${failureDetail(result)}`);
  }

  let clusters: ClusterInfo[];
  try {
    clusters = parseClusterListJson(result.stdout);
  } catch {
    // Older versions can print a table even when JSON was requested.
    clusters = [];
  }
  // KSail always prints an empty JSON array when it found no clusters.
  if (!clusters.length && !/^\s*\[\s*\]\s*$/.test(result.stdout)) {
    throw new Error(`Expected JSON from ksail cluster list --output json. ${cliHint}`);
  }
  const warning = dockerHint(result.stderr);
  if (warning && clusters.length === 0) {
    throw new Error(warning);
  }
  // Keep the reachable clusters available. Background refreshes already log stderr.
  if (warning && !outputChannel) {
    void vscode.window.showWarningMessage(warning);
  }
  return clusters;
}

/**
 * Run a `ksail cluster` command and throw a descriptive error on failure.
 */
async function runClusterCommand(
  args: string[],
  failVerb: string,
  outputChannel?: vscode.OutputChannel
): Promise<string> {
  const result = await runKsailCommand(args, undefined, outputChannel);

  if (result.exitCode !== 0) {
    throw new Error(`Failed to ${failVerb} cluster: ${failureDetail(result)}`);
  }
  return result.stdout + result.stderr;
}

/**
 * Create a cluster
 *
 * Note: The CLI reads ksail.yaml from the current working directory automatically.
 * There is no --config flag.
 */
export async function createCluster(
  options: CreateClusterOptions = {},
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = ["cluster", "create"];

  if (options.distributionConfigPath) {
    args.push("--distribution-config", options.distributionConfigPath);
  }
  addCommonClusterArgs(args, options);

  await runClusterCommand(args, "create", outputChannel);
}

/**
 * Delete a cluster
 */
export async function deleteCluster(
  target: ClusterTarget,
  options: DeleteClusterOptions = {},
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = clusterTargetArgs("delete", target);

  if (options.deleteStorage) {
    args.push("--delete-storage");
  }
  if (options.force) {
    args.push("--force");
  }

  await runClusterCommand(args, "delete", outputChannel);
}

/**
 * Start a cluster
 */
export async function startCluster(
  target: ClusterTarget,
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  await runClusterCommand(clusterTargetArgs("start", target), "start", outputChannel);
}

/**
 * Stop a cluster
 */
export async function stopCluster(
  target: ClusterTarget,
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  await runClusterCommand(clusterTargetArgs("stop", target), "stop", outputChannel);
}

/**
 * Initialize a new cluster configuration
 */
export async function initCluster(
  options: InitClusterOptions = {},
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = ["project", "init"];

  addCommonClusterArgs(args, options);

  if (options.outputDir) {
    args.push("--output", options.outputDir);
  }
  if (options.force) {
    args.push("--force");
  }

  await runClusterCommand(args, "init", outputChannel);
}

/**
 * Print what an update would change, without changing anything. Returns what KSail printed.
 *
 * This is KSail's text output, not `--output json`: the JSON leaves out upgrades of
 * Kubernetes and of the distribution.
 */
export async function previewClusterUpdate(
  args: string[],
  outputChannel?: vscode.OutputChannel
): Promise<string> {
  return runClusterCommand(args, "check what would change on the", outputChannel);
}

/**
 * Update a cluster to what the workspace's ksail.yaml describes. KSail stops when
 * the file describes another cluster than this one, or when there is no file.
 * Without `--yes`, which this extension does not pass, it also refuses to recreate the cluster and
 * to remove nodes or change their server type. It can have upgraded the cluster before it refuses.
 * A Talos update on Hetzner replaces the autoscaler's servers without asking (#9151).
 */
export async function updateCluster(
  args: string[],
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  await runClusterCommand(args, "update", outputChannel);
}

/**
 * Get cluster info
 *
 * `ksail cluster info` accepts --name/--provider (not --context).
 */
export async function clusterInfo(
  name?: string,
  provider?: string,
  outputChannel?: vscode.OutputChannel
): Promise<string> {
  const args = ["cluster", "info"];

  if (name) {
    args.push("--name", name);
  }
  if (provider) {
    args.push("--provider", provider);
  }

  const result = await runKsailCommand(args, undefined, outputChannel);

  if (result.exitCode !== 0) {
    throw new Error(`Failed to get cluster info: ${failureDetail(result)}`);
  }

  return result.stdout;
}

/**
 * Back up the cluster behind a kubeconfig context. Without a name, KSail would use the active one.
 */
export async function backupCluster(
  outputPath: string,
  context: string,
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = ["cluster", "backup", outputPath, ...contextNameArgs(context)];

  const result = await runKsailCommand(args, undefined, outputChannel);

  if (result.exitCode !== 0) {
    throw new Error(`Failed to backup cluster: ${failureDetail(result)}`);
  }
}

/**
 * Restore into the cluster behind a kubeconfig context. Without a name, KSail would use the active one.
 */
export async function restoreCluster(
  inputPath: string,
  context: string,
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = ["cluster", "restore", inputPath, ...contextNameArgs(context)];

  const result = await runKsailCommand(args, undefined, outputChannel);

  if (result.exitCode !== 0) {
    throw new Error(`Failed to restore cluster: ${failureDetail(result)}`);
  }
}

/**
 * Switch active kubeconfig context to a cluster
 */
export async function switchCluster(
  context: string,
  outputChannel?: vscode.OutputChannel
): Promise<void> {
  const args = ["cluster", "switch", "--context", context];

  const result = await runKsailCommand(args, undefined, outputChannel);

  if (result.exitCode !== 0) {
    throw new Error(`Failed to switch cluster: ${failureDetail(result)}`);
  }
}
