/**
 * Kubernetes Cloud Explorer Provider
 *
 * Registers KSail as a Cloud Provider in the Kubernetes extension's
 * "Clouds" view. KSail clusters appear as top-level resources with
 * status icons, context menus, and kubeconfig support.
 */

import * as vscode from "vscode";
import { writtenContext } from "../ksail/contexts.js";
import type { CloudExplorerV1, KubectlV1 } from "vscode-kubernetes-tools-api";
import {
  listClusters,
  type ClusterStatus,
} from "../ksail/index.js";

/**
 * Cloud resource representing a KSail cluster in the Cloud Explorer tree.
 */
export interface KSailCloudCluster {
  readonly name: string;
  readonly provider: string;
  readonly distribution?: string;
  readonly status: ClusterStatus;
}

type CloudNode = KSailCloudCluster | vscode.TreeItem;

/**
 * TreeDataProvider for KSail clusters in the Kubernetes Cloud Explorer.
 */
export class KSailCloudTreeDataProvider implements vscode.TreeDataProvider<CloudNode> {
  private _onDidChangeTreeData = new vscode.EventEmitter<KSailCloudCluster | undefined | null | void>();
  readonly onDidChangeTreeData = this._onDidChangeTreeData.event;

  private clusters: KSailCloudCluster[] = [];
  private isLoading = false;
  private refreshPending = false;
  private loadError?: string;

  constructor(private outputChannel: vscode.OutputChannel) {
    this.loadClusters();
  }

  refresh(): void {
    this.loadClusters();
  }

  private async loadClusters(): Promise<void> {
    if (this.isLoading) {
      // Creation can finish while the initial (empty) list is still in flight.
      this.refreshPending = true;
      return;
    }
    this.isLoading = true;

    try {
      const clusterList = await listClusters(this.outputChannel);

      this.clusters = clusterList.map((c) => ({
        name: c.name,
        provider: c.provider,
        distribution: c.distribution,
        status: c.status ?? "unknown",
      }));
      this.loadError = undefined;
    } catch (error) {
      this.loadError = error instanceof Error ? error.message : String(error);
      this.outputChannel.appendLine(`Failed to load clusters: ${this.loadError}`);
      this.clusters = [];
    } finally {
      this.isLoading = false;
      if (this.refreshPending) {
        this.refreshPending = false;
        this.refresh();
      } else {
        this._onDidChangeTreeData.fire();
      }
    }
  }

  getTreeItem(element: CloudNode): vscode.TreeItem {
    if (!("name" in element)) {
      return element;
    }
    const item = new vscode.TreeItem(element.name, vscode.TreeItemCollapsibleState.None);

    // Status-based icon
    if (element.status === "running") {
      item.iconPath = new vscode.ThemeIcon("pass", new vscode.ThemeColor("testing.iconPassed"));
    } else if (element.status === "stopped") {
      item.iconPath = new vscode.ThemeIcon("circle-slash", new vscode.ThemeColor("testing.iconFailed"));
    } else {
      item.iconPath = new vscode.ThemeIcon("server");
    }

    const provider = element.provider.charAt(0).toUpperCase() + element.provider.slice(1);
    const status = element.status.charAt(0).toUpperCase() + element.status.slice(1);
    item.description = provider ? `${provider} · ${status}` : status;

    // Context value for menus + kubeconfig support
    const kubeconfigCtx = "kubernetes.providesKubeconfig";
    item.contextValue = `ksail-cluster-${element.status} ${kubeconfigCtx}`;

    item.tooltip = new vscode.MarkdownString(
      `**${element.name}**\n\n` +
      `- Provider: ${provider || "Unknown"}\n` +
      `- Status: ${status}`
    );

    return item;
  }

  getChildren(): CloudNode[] {
    if (this.clusters.length || this.isLoading) {
      return this.clusters;
    }
    const item = new vscode.TreeItem(
      this.loadError ? "Could not load clusters. Show Output" : "No clusters. Create Cluster"
    );
    item.tooltip = this.loadError;
    item.command = this.loadError
      ? { title: "Show Output", command: "ksail.showOutput" }
      : { title: "Create Cluster", command: "ksail.cluster.create" };
    return [item];
  }
}

/**
 * Create the KSail CloudProvider for the Kubernetes extension's Cloud Explorer.
 */
export function createKSailCloudProvider(
  outputChannel: vscode.OutputChannel,
  kubectlAPI?: KubectlV1
): {
  cloudProvider: CloudExplorerV1.CloudProvider;
  treeDataProvider: KSailCloudTreeDataProvider;
} {
  const treeDataProvider = new KSailCloudTreeDataProvider(outputChannel);

  const cloudProvider: CloudExplorerV1.CloudProvider = {
    cloudName: "KSail",
    treeDataProvider,
    async getKubeconfigYaml(cluster: KSailCloudCluster): Promise<string | undefined> {
      try {
        const contextName = cluster.provider ? writtenContext(cluster) : cluster.name;
        if (!contextName) {
          vscode.window.showErrorMessage(
            `No known context for "${cluster.name}". Open its context in the Kubernetes view instead.`
          );
          return undefined;
        }

        // Validate context name to prevent command injection
        if (!/^[\w@._-]+$/.test(contextName)) {
          vscode.window.showErrorMessage(
            `Invalid context name for "${cluster.name}": contains unexpected characters`
          );
          return undefined;
        }

        // The Kubernetes extension is a hard extensionDependency (package.json),
        // so its KubectlV1 API is installed by definition.
        if (!kubectlAPI) {
          vscode.window.showErrorMessage(
            `Failed to get kubeconfig for "${cluster.name}": Kubectl API not available`
          );
          return undefined;
        }

        const result = await kubectlAPI.invokeCommand(
          `config view --minify --flatten --context ${contextName}`
        );
        if (result && result.code === 0 && result.stdout.trim()) {
          return result.stdout;
        }
        vscode.window.showErrorMessage(
          `Failed to get kubeconfig for "${cluster.name}": ${result?.stderr || "unknown error"}`
        );
        return undefined;
      } catch (error) {
        vscode.window.showErrorMessage(
          `Failed to get kubeconfig: ${error instanceof Error ? error.message : String(error)}`
        );
        return undefined;
      }
    },
  };

  return { cloudProvider, treeDataProvider };
}
