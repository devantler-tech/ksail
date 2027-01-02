# KSail for VS Code

One CLI to create Kubernetes clusters on your laptop or in the cloud and deploy to them with GitOps.

![VS Code shows two running clusters, shop and blog, next to the ksail.yaml file of the shop cluster.](pictures/clusters.jpg)

## Requirements

- VS Code 1.140.0 or later
- [KSail](https://ksail.devantler.tech/installation/) CLI on your `PATH` or configured in the `ksail.binaryPath` setting
- Docker running if you use the Docker provider
- [VS Code Kubernetes Tools](https://marketplace.visualstudio.com/items?itemName=ms-kubernetes-tools.vscode-kubernetes-tools) extension (installed automatically as a dependency)

## Features

- **Cloud Explorer Integration**: KSail clusters appear under **KSail** in the Kubernetes extension's Clouds view with status icons and context menus
- **Cluster Explorer** shows a KSail label and the cluster status when known.
- **Interactive Wizards**: Step-by-step configuration for init and create operations
- **Command Palette**: Full access to cluster lifecycle operations (init, create, update, start, stop, switch, backup, restore, delete, connect)
- **Keyboard Shortcuts**: Quick access to common operations
- **MCP Server Provider**: Exposes KSail as an MCP server for AI assistants

**KSail: Init Cluster** asks which kind of Kubernetes you want:

![The KSail wizard lists Vanilla, K3s, Talos, VCluster, KWOK and EKS, each with a short explanation.](pictures/new-cluster.jpg)

**KSail: Show KSail Info** tells you about a running cluster:

![KSail shows the status, node, address and components of the shop cluster.](pictures/cluster-info.jpg)

## Installation

### From VSIX

1. Download the `.vsix` file from the [latest KSail release](https://github.com/devantler-tech/ksail/releases/latest)
2. Open VSCode and run `Extensions: Install from VSIX...`
3. Select the downloaded file

### From Marketplace

Install [KSail for VS Code](https://marketplace.visualstudio.com/items?itemName=devantler-tech.ksail-vscode) by Devantler Tech.
If you have the older `devantler.ksail` extension installed, open it in the
Extensions view and choose **Migrate** when it appears. Follow the prompts to
switch to the new extension. If **Migrate** is unavailable, install it from
the Marketplace link above.

### From Open VSX

VSCodium, Cursor and Windsurf find it on [Open VSX](https://open-vsx.org/extension/devantler-tech/ksail-vscode).

If Open VSX offers an older version, follow the [VSIX installation steps](#from-vsix) to install the latest release.

## Create your first local cluster

1. Install the KSail CLI and start Docker. In a terminal, run `ksail --version`.
   If VS Code cannot find it, choose **Open Settings** in the warning and set
   `ksail.binaryPath` to the full executable path. Leave out quotes and arguments.
2. Open an empty folder outside any existing KSail project. Press **F1**, type
   **KSail: Create Cluster** and press **Enter**. In a workspace with several
   folders, choose the one to use.
3. Choose **Create with CLI defaults** and press **Enter**. This starts creation
   immediately. With a fresh setup you get Vanilla Kubernetes on Docker.
   Use **KSail: Show Output** to follow the CLI while it works.
4. When creation finishes, run **KSail: Show KSail Info** and select the cluster.
   You can also find it under **Kubernetes → Clouds → KSail**.
5. To clean up, run **KSail: Delete Cluster**. Check the name and provider,
   confirm **Delete**, then choose whether to keep the storage volumes.
   Press **Esc** at either prompt to leave the cluster alone.

Use the arrow keys to move through a wizard, **Enter** to accept a choice and
**Esc** to cancel before submission. **KSail: Init Cluster** writes project
files. Run **KSail: Create Cluster** in that folder to start the cluster.

## Documentation

See the [VS Code extension guide](https://ksail.devantler.tech/integrations/vscode-extension/) for commands, wizard choices and settings.

For contributor documentation (build commands, architecture, and development workflows), see [CONTRIBUTING.md](https://github.com/devantler-tech/ksail/blob/main/CONTRIBUTING.md).

## License

PolyForm Shield 1.0.0 - See [LICENSE](LICENSE) for details.
