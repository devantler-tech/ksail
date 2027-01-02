/**
 * Command Registration
 *
 * Registers all KSail commands with VS Code.
 * Commands execute the KSail binary directly, not via MCP.
 * Cluster lifecycle commands work with both Cloud Explorer context targets
 * and standalone command palette invocations.
 */

import { homedir } from "node:os";
import { join } from "node:path";
import { captureUpdateConfig, findProject, inProject, workingDirectory } from "../ksail/project.js";
import * as vscode from "vscode";
import type { API, CloudExplorerV1, ClusterExplorerV1_1 } from "vscode-kubernetes-tools-api";
import {
  backupCluster,
  chooseCluster,
  chooseContext,
  clusterInfo,
  createCluster,
  deleteCluster,
  ensureBinary,
  getBinaryPath,
  initCluster,
  listClusters,
  parseClusterName,
  previewClusterUpdate,
  restoreCluster,
  startCluster,
  stopCluster,
  switchCluster,
  updateAfterPreview,
  updateCluster,
  type ClusterTarget,
  type ContextTarget,
} from "../ksail/index.js";
import type { KSailCloudCluster } from "../kubernetes/index.js";
import {
  promptClusterSelection,
  promptYesNo,
  runClusterCreateWizard,
  runClusterInitWizard,
} from "./prompts.js";

/**
 * Resolve a Cloud Explorer command target to a KSail cluster.
 */
function resolveCloudTarget(
  cloudExplorerAPI: API<CloudExplorerV1>,
  target?: unknown
): KSailCloudCluster | undefined {
  if (!cloudExplorerAPI.available || !target) {
    return undefined;
  }
  const node = cloudExplorerAPI.api.resolveCommandTarget(target);
  if (node && node.nodeType === "resource" && node.cloudName === "KSail") {
    return node.cloudResource as KSailCloudCluster;
  }
  return undefined;
}

/** The name of the kubeconfig context that was clicked in the Cluster Explorer. */
function clickedContext(
  clusterExplorerAPI: API<ClusterExplorerV1_1> | undefined,
  target?: unknown
): string | undefined {
  if (!clusterExplorerAPI?.available || !target) {
    return undefined;
  }
  const node = clusterExplorerAPI.api.resolveCommandTarget(target);
  if (!node || node.nodeType !== "context") {
    return undefined;
  }
  return node.name;
}

/**
 * Resolve a Cluster Explorer command target to a KSail cluster name.
 * Returns the cluster name if the target is a KSail-managed context node.
 */
function resolveClusterExplorerTarget(
  clusterExplorerAPI: API<ClusterExplorerV1_1> | undefined,
  target?: unknown
): string | undefined {
  const context = clickedContext(clusterExplorerAPI, target);
  return context ? parseClusterName(context) : undefined;
}

/**
 * Dependencies for command registration.
 *
 * `context` is retained so command registrations land in `context.subscriptions`.
 * `refreshAllViews` is the single shared, cache-invalidating refresh function
 * (built once in extension.ts) — there is no second copy here.
 */
export interface CommandDeps {
  context: vscode.ExtensionContext;
  outputChannel: vscode.OutputChannel;
  cloudExplorerAPI: API<CloudExplorerV1>;
  clusterExplorerAPI?: API<ClusterExplorerV1_1>;
  /** Invalidate cached status and refresh all explorer views. */
  refreshAllViews: () => void;
}

/**
 * Register all extension commands
 */
export function registerCommands(deps: CommandDeps): void {
  const { context, outputChannel, cloudExplorerAPI, clusterExplorerAPI, refreshAllViews } = deps;

  /** Choose one cluster, with its provider, for a command that changes or deletes it. */
  async function chooseClusterFor(
    target: unknown | undefined,
    promptMessage: string
  ): Promise<ClusterTarget | undefined> {
    return chooseCluster({
      listed: resolveCloudTarget(cloudExplorerAPI, target),
      contextCluster: resolveClusterExplorerTarget(clusterExplorerAPI, target),
      list: () => listClusters(),
      pick: (clusters) => promptClusterSelection(clusters, promptMessage),
    });
  }

  /** Choose one kubeconfig context, for a command that reaches a cluster through it. */
  async function chooseContextFor(
    target: unknown | undefined,
    promptMessage: string
  ): Promise<ContextTarget | undefined> {
    return chooseContext({
      clickedContext: clickedContext(clusterExplorerAPI, target),
      listed: resolveCloudTarget(cloudExplorerAPI, target),
      list: () => listClusters(),
      pick: (clusters) => promptClusterSelection(clusters, promptMessage),
    });
  }

  /**
   * Resolve a cluster's provider, falling back to a `cluster list` lookup when
   * it is not already known from the command target.
   */
  async function resolveProviderForCluster(
    clusterName: string,
    knownProvider?: string
  ): Promise<string | undefined> {
    if (knownProvider) {
      return knownProvider;
    }
    const clusters = await listClusters();
    return clusters.find((c) => c.name === clusterName)?.provider;
  }

  function registerClusterCommand(id: string, handler: (target?: unknown) => Promise<void>) {
    return vscode.commands.registerCommand(id, async (target?: unknown) => {
      const setup = id === "ksail.cluster.create" || id === "ksail.cluster.init";
      if ((setup || id === "ksail.cluster.connect") && !await ensureBinary()) {return;}
      await inProject(() => handler(target), setup);
    });
  }

  // Refresh command
  context.subscriptions.push(
    vscode.commands.registerCommand("ksail.refresh", () => {
      refreshAllViews();
      vscode.window.showInformationMessage("Refreshed KSail clusters");
    })
  );

  // Cluster init (with multi-step wizard)
  context.subscriptions.push(
    registerClusterCommand("ksail.cluster.init", async () => {
      try {
        // Run multi-step wizard
        const options = await runClusterInitWizard();
        if (!options) { return; }

        // Execute init
        await executeWithProgress("Writing project files...", async () => {
          await initCluster(
            {
              name: options.name,
              distribution: options.distribution,
              provider: options.provider,
              cni: options.cni,
              gitopsEngine: options.gitopsEngine,
              outputDir: options.outputPath,
            },
            outputChannel
          );
          vscode.window.showInformationMessage(
            `Project files written to ${options.outputPath}. Run KSail: Create Cluster in that folder to start "${options.name}".`
          );
          refreshAllViews();
        });
      } catch (error) {
        showError("initialize cluster", error, outputChannel);
      }
    })
  );

  // Cluster create (with multi-step wizard)
  context.subscriptions.push(
    registerClusterCommand("ksail.cluster.create", async () => {
      try {
        // Run multi-step wizard
        const options = await runClusterCreateWizard();
        if (!options) { return; }

        try {
          await vscode.window.withProgress(
            {
              location: vscode.ProgressLocation.Notification,
              title: options.name ? `Creating cluster "${options.name}"...` : "Creating cluster...",
              cancellable: false,
            },
            async (progress) => {
              progress.report({ message: "Starting..." });

              await createCluster({
                name: options.name,
                distributionConfigPath: options.distributionConfigPath,
                distribution: options.distribution,
                provider: options.provider,
                cni: options.cni,
                csi: options.csi,
                metricsServer: options.metricsServer,
                certManager: options.certManager,
                policyEngine: options.policyEngine,
                gitopsEngine: options.gitopsEngine,
                controlPlanes: options.controlPlanes,
                workers: options.workers,
              }, outputChannel);
            }
          );

          const successMessage = options.name
            ? `Cluster "${options.name}" created successfully`
            : "Cluster created successfully";
          vscode.window.showInformationMessage(
            `${successMessage}. Run KSail: Show KSail Info to inspect it.`
          );
        } finally {
          refreshAllViews();
        }
      } catch (error) {
        showError("create cluster", error, outputChannel);
      }
    })
  );

  // Cluster delete (with storage prompt)
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.delete",
      async (target?: unknown) => {
        try {
          const cluster = await chooseClusterFor(target, "Select cluster to delete");
          if (!cluster) {return;}
          const clusterName = cluster.name;

          // Confirm deletion
          const confirm = await vscode.window.showWarningMessage(
            `Are you sure you want to delete cluster "${clusterName}" on ${cluster.provider}?`,
            { modal: true },
            "Delete"
          );
          if (confirm !== "Delete") {return;}

          // Ask about storage
          const deleteStorage = await promptYesNo(
            "Delete storage volumes?",
            "Yes, delete storage",
            "No, keep storage"
          );
          if (deleteStorage === undefined) {return;}

          await executeWithProgress("Deleting cluster...", async () => {
            await deleteCluster(
              cluster,
              {
                deleteStorage,
                force: true,
              },
              outputChannel
            );
            vscode.window.showInformationMessage(
              `Cluster "${clusterName}" deleted successfully`
            );
            refreshAllViews();
          });
        } catch (error) {
          showError("delete cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster start
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.start",
      async (target?: unknown) => {
        try {
          const cluster = await chooseClusterFor(target, "Select cluster to start");
          if (!cluster) {return;}
          const clusterName = cluster.name;

          await executeWithProgress("Starting cluster...", async () => {
            await startCluster(cluster, outputChannel);
            vscode.window.showInformationMessage(
              `Cluster "${clusterName}" started successfully`
            );
            refreshAllViews();
          });
        } catch (error) {
          showError("start cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster stop
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.stop",
      async (target?: unknown) => {
        try {
          const cluster = await chooseClusterFor(target, "Select cluster to stop");
          if (!cluster) {return;}
          const clusterName = cluster.name;

          await executeWithProgress("Stopping cluster...", async () => {
            await stopCluster(cluster, outputChannel);
            vscode.window.showInformationMessage(
              `Cluster "${clusterName}" stopped successfully`
            );
            refreshAllViews();
          });
        } catch (error) {
          showError("stop cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster connect (K9s)
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.connect",
      async (target?: unknown) => {
        try {
          // From a project the CLI can use its configured context. Elsewhere
          // resolve exactly the context that Backup and Restore would use.
          const useProject = !target && await findProject();
          const cluster = useProject ? undefined : await chooseContextFor(target, "Select cluster to connect to");
          if (!useProject && !cluster) {return;}

          const terminal = vscode.window.createTerminal({
            name: `KSail: K9s${cluster ? " (" + cluster.name + ")" : ""}`,
            cwd: workingDirectory(),
            shellPath: getBinaryPath(),
            shellArgs: ["cluster", "connect", ...(cluster ? ["--context", cluster.context] : [])],
            env: { KSAIL_STARTED_BY: "vscode" },
          });
          terminal.show();
        } catch (error) {
          showError("connect to cluster", error, outputChannel);
        }
      }
    )
  );

  // Reusable output channel for cluster info display
  const clusterInfoChannel = vscode.window.createOutputChannel("KSail: Cluster Info");
  context.subscriptions.push(clusterInfoChannel);

  // Cluster info
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.info",
      async (target?: unknown) => {
        try {
          const cloud = resolveCloudTarget(cloudExplorerAPI, target);
          let clusterName = cloud?.name ?? resolveClusterExplorerTarget(clusterExplorerAPI, target);
          let provider = cloud?.provider;

          if (!clusterName) {
            const clusters = await listClusters();
            const selected = await promptClusterSelection(
              clusters,
              "Select cluster to inspect"
            );
            if (!selected) {return;}
            clusterName = selected.name;
            provider = selected.provider;
          }

          await executeWithProgress("Getting cluster info...", async () => {
            const resolvedProvider = await resolveProviderForCluster(clusterName, provider);
            const info = await clusterInfo(clusterName, resolvedProvider, outputChannel);
            clusterInfoChannel.clear();
            clusterInfoChannel.appendLine(`── Cluster: ${clusterName} ──`);
            clusterInfoChannel.appendLine(info);
            clusterInfoChannel.show();
          });
        } catch (error) {
          showError("get cluster info", error, outputChannel);
        }
      }
    )
  );

  // Cluster update
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.update",
      async (target?: unknown) => {
        try {
          const cluster = await chooseClusterFor(target, "Select cluster to update");
          if (!cluster) {return;}
          const clusterName = cluster.name;

          await updateAfterPreview(cluster, {
            preview: (args) => executeWithProgress("Checking what would change...", async () => {
              const checkConfig = await captureUpdateConfig();
              outputChannel.show(true);
              const output = await previewClusterUpdate(args, outputChannel);
              return { output, checkConfig };
            }),
            // A notification, because the question opens by itself: a list or a modal message
            // takes the keyboard, so keys meant for the editor could start the update. VS Code
            // hides it after a while, and it stays available under the bell.
            ask: async (question, button) => {
              outputChannel.appendLine("Nothing has changed yet. Choose Update in the notification to apply the changes. If it is hidden, open it with the bell in the status bar.");
              return vscode.window.showWarningMessage(question, button);
            },
            apply: (args) => executeWithProgress("Updating cluster...", async () => {
              try {
                await updateCluster(args, outputChannel);
              } finally {
                // A failed update can still have changed the cluster.
                refreshAllViews();
              }
              vscode.window.showInformationMessage(
                `Cluster "${clusterName}" updated successfully`
              );
            }),
          });
        } catch (error) {
          showError("update cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster backup
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.backup",
      async (target?: unknown) => {
        try {
          const cluster = await chooseContextFor(target, "Select cluster to backup");
          if (!cluster) {return;}

          const filename = `${cluster.name.replace(/[\\/:]/g, "-")}-backup.tar.gz`;
          const saveUri = await vscode.window.showSaveDialog({
            defaultUri: vscode.Uri.file(join(workingDirectory() ?? homedir(), filename)),
            filters: { "Backup archives (.tar.gz)": ["gz"] },
            title: "Save cluster backup",
          });
          if (!saveUri) {return;}

          await executeWithProgress("Backing up cluster...", async () => {
            await backupCluster(saveUri.fsPath, cluster.context, outputChannel);
            vscode.window.showInformationMessage(
              `Cluster "${cluster.name}" (context "${cluster.context}") backed up to ${saveUri.fsPath}`
            );
          });
        } catch (error) {
          showError("backup cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster restore
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.restore",
      async (target?: unknown) => {
        try {
          const cluster = await chooseContextFor(target, "Select cluster to restore");
          if (!cluster) {return;}

          const openUris = await vscode.window.showOpenDialog({
            canSelectMany: false,
            filters: { "Backup archives (.tar.gz)": ["gz"] },
            title: "Select backup archive to restore",
          });
          if (!openUris || openUris.length === 0) {return;}

          const confirm = await vscode.window.showWarningMessage(
            `Restore "${openUris[0].fsPath}" into context "${cluster.context}"? KSail skips existing resources.`,
            { modal: true },
            "Restore"
          );
          if (confirm !== "Restore") {return;}

          await executeWithProgress("Restoring cluster...", async () => {
            await restoreCluster(openUris[0].fsPath, cluster.context, outputChannel);
            vscode.window.showInformationMessage(
              `Cluster "${cluster.name}" restored successfully`
            );
            refreshAllViews();
          });
        } catch (error) {
          showError("restore cluster", error, outputChannel);
        }
      }
    )
  );

  // Cluster switch
  context.subscriptions.push(
    registerClusterCommand(
      "ksail.cluster.switch",
      async (target?: unknown) => {
        try {
          const cluster = await chooseContextFor(target, "Select cluster to switch to");
          if (!cluster) {return;}

          await executeWithProgress("Switching cluster...", async () => {
            await switchCluster(cluster.context, outputChannel);
            vscode.window.showInformationMessage(
              `Switched to context "${cluster.context}"`
            );
            refreshAllViews();
          });
        } catch (error) {
          showError("switch cluster", error, outputChannel);
        }
      }
    )
  );

  // Show output channel
  context.subscriptions.push(
    vscode.commands.registerCommand("ksail.showOutput", () => {
      outputChannel.show();
    })
  );
}

/**
 * Execute an async operation with progress indicator
 */
async function executeWithProgress<T>(
  title: string,
  operation: () => Promise<T>
): Promise<T> {
  return vscode.window.withProgress(
    {
      location: vscode.ProgressLocation.Notification,
      title,
      cancellable: false,
    },
    operation
  );
}

/**
 * Show error message and output
 */
function showError(
  action: string,
  error: unknown,
  outputChannel: vscode.OutputChannel
): void {
  const message = error instanceof Error ? error.message : String(error);
  const detail = message.startsWith("Failed to ") ? message : `Failed to ${action}: ${message}`;
  outputChannel.appendLine(`Error: ${detail}`);
  vscode.window.showErrorMessage(detail);
  outputChannel.show();
}
