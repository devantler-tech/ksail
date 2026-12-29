# KSail for VS Code

Use KSail from VS Code to manage Kubernetes clusters. The [VS Code Kubernetes extension](https://marketplace.visualstudio.com/items?itemName=ms-kubernetes-tools.vscode-kubernetes-tools) shows KSail clusters in the Cloud Explorer and Cluster Explorer.

## Features

- **Cloud Explorer Integration**: KSail clusters appear under **KSail** in the Kubernetes extension's Clouds view with status icons and context menus
- **Cluster Explorer** shows a KSail label and the cluster status when known.
- **Create Cluster** opens a wizard in the Kubernetes extension. The choices ship with the KSail extension.
- **Interactive Wizards**: Step-by-step configuration for init and create operations
- **Command Palette**: Full access to cluster lifecycle operations (init, create, update, start, stop, switch, backup, restore, delete, connect)
- **Keyboard Shortcuts**: Quick access to common operations
- **MCP Server Provider**: Exposes KSail as an MCP server for AI assistants

## Requirements

- VS Code 1.140.0 or later
- [KSail](https://ksail.devantler.tech/installation/) CLI on your `PATH` or configured in the `ksail.binaryPath` setting
- Docker running if you use the Docker provider
- [VS Code Kubernetes Tools](https://marketplace.visualstudio.com/items?itemName=ms-kubernetes-tools.vscode-kubernetes-tools) extension (installed automatically as a dependency)

## Installation

### From VSIX

1. Download the `.vsix` file from the [latest KSail release](https://github.com/devantler-tech/ksail/releases/latest)
2. Open VSCode and run `Extensions: Install from VSIX...`
3. Select the downloaded file

### From Marketplace

Install [KSail for VS Code](https://marketplace.visualstudio.com/items?itemName=devantler-tech.ksail-vscode) by Devantler Tech.
If you have the older extension by devantler, uninstall it first.

## Documentation

See the [VS Code extension guide](https://ksail.devantler.tech/integrations/vscode-extension/) for commands, wizard choices and settings.

For contributor documentation (build commands, architecture, and development workflows), see [CONTRIBUTING.md](https://github.com/devantler-tech/ksail/blob/main/CONTRIBUTING.md).

## License

PolyForm Shield 1.0.0 - See [LICENSE](LICENSE) for details.
