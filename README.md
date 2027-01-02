<!-- mcp-name: io.github.devantler-tech/ksail -->

[![GitHub Stars](https://img.shields.io/github/stars/devantler-tech/ksail?style=flat)](https://github.com/devantler-tech/ksail/stargazers)
[![Latest Release](https://img.shields.io/github/v/release/devantler-tech/ksail)](https://github.com/devantler-tech/ksail/releases/latest)
[![License](https://img.shields.io/badge/License-PolyForm--Shield--1.0.0-blue.svg)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/devantler-tech/ksail/v7.svg)](https://pkg.go.dev/github.com/devantler-tech/ksail/v7)
[![CI - KSail](https://github.com/devantler-tech/ksail/actions/workflows/ci.yaml/badge.svg)](https://github.com/devantler-tech/ksail/actions/workflows/ci.yaml)
[![KSail MCP server on Glama](https://glama.ai/mcp/servers/devantler-tech/ksail/badges/score.svg)](https://glama.ai/mcp/servers/devantler-tech/ksail)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/ksail-operator)](https://artifacthub.io/packages/search?repo=ksail-operator)

# 🛥️🐳 KSail

![KSail creates a Kind cluster, deploys nginx until both pods run, then deletes the cluster](docs/public/demos/cluster-lifecycle.gif)

KSail is one CLI to create Kubernetes clusters on your laptop or in the cloud and deploy to them with GitOps.
You can also use it with existing clusters, from VS Code, in a browser, in the desktop app or with an AI assistant.

📖 **[Documentation](https://ksail.devantler.tech)** · **[Quickstart](https://ksail.devantler.tech/start/quickstart/)** ·
**[KSail Cluster action](https://github.com/marketplace/actions/ksail-cluster)** ·
**[VS Code Marketplace](https://marketplace.visualstudio.com/items?itemName=devantler-tech.ksail-vscode)** · **[Open VSX](https://open-vsx.org/extension/devantler-tech/ksail-vscode)** · **[Support](#community--support)**

If your editor's registry offers an older version, [install the current extension from a VSIX](vsce/README.md#from-vsix).

## Why KSail

A local Kubernetes setup usually means installing and connecting Kind or K3d, kubectl, Helm, a GitOps
engine and SOPS, often with scripts in between. KSail embeds those tools in one program and drives them
from one `ksail.yaml`.

- **Same commands everywhere.** Create, update and delete a cluster the same way in Docker on your laptop
  or at a supported cloud provider.
- **No lock-in to KSail's own format.** It writes the native files, such as `kind.yaml` and Talos patches,
  so the original tools still work on your project.
- **GitOps from the first cluster.** Add Flux or ArgoCD when you create the project.

If you only need a throwaway cluster and already know Kind or K3d, those tools alone are enough. KSail
helps when you also deploy to the cluster, keep secrets in Git or use more than one kind of cluster.

## What you get

| Task                  | Included tools and capabilities                                        |
|-----------------------|------------------------------------------------------------------------|
| Create clusters       | Kind, K3d, Talos, vCluster, KWOK, EKS, GKE and AKS                     |
| Deploy applications   | kubectl, Helm, Kustomize, Flux and ArgoCD                              |
| Protect configuration | Encrypt secrets with SOPS and Age; validate manifests with Kubeconform |
| Operate clusters      | K9s, backup and restore, multi-tenancy                                 |
| Work with AI          | Chat assistant, MCP server and VS Code extension                       |

See the [guides](https://ksail.devantler.tech/guides/) and the
[support matrix](https://ksail.devantler.tech/support-matrix/) for supported platforms and combinations.
KWOK simulates clusters; it does not run applications. Cloud providers need their own setup and incur charges.

## Quick install

On Linux (amd64 or arm64) or an Apple Silicon Mac, install with `curl`, `tar`
and either `sha256sum` or `shasum`.

```sh
curl -fsSL https://github.com/devantler-tech/ksail/releases/latest/download/install.sh | sh
```

The installer verifies the download and prints where it installed KSail. Follow its `PATH`
instruction if needed.

On Windows, choose **Scoop** in the [installation guide](https://ksail.devantler.tech/installation/#installation-methods).
See [installation options](docs/reader-reference.md#installation-options) for Homebrew and manual downloads.

Homebrew installs include Bash, zsh and fish completions. Enable completions
using Homebrew's standard shell setup.

## Quick start

Create a project in a new directory:

```sh
mkdir my-app
cd my-app
ksail project init --name my-app --distribution Vanilla --provider Docker
```

This creates your project files without needing Docker or a cloud account.
With Docker Engine or Docker Desktop running, start and explore a local cluster:

```sh
ksail cluster create
ksail cluster connect
```

This creates a local Kubernetes cluster and opens K9s to explore it. Enter `:quit` to leave K9s.
When finished, delete the trial cluster and its applications:

```sh
ksail cluster delete --name my-app --provider Docker
```

Review the cluster name and confirm deletion when prompted. Project files remain for reuse.

Continue with the [quickstart guide](https://ksail.devantler.tech/start/quickstart/) to deploy an application.
The [reader reference](docs/reader-reference.md) covers local setup details, cloud providers and optional
[AI assistant plugins](docs/reader-reference.md#ai-assistant-plugins).
The [plain-text documentation index](https://ksail.devantler.tech/llms.txt) helps AI assistants find the guides,
configuration reference, and commands.

## Community & support

- 💬 [Discussions](https://github.com/devantler-tech/ksail/discussions) — questions and ideas.
- 🐛 [Issues](https://github.com/devantler-tech/ksail/issues) — bugs and feature requests.
- 🎓 [Resources](https://ksail.devantler.tech/resources/) — presentations and tutorials.
- 🛠️ [Contributing](CONTRIBUTING.md) — make your first contribution.

KSail is made by [Devantler Tech](https://devantler.tech/), a small software business in Denmark.
We also build [web apps](https://devantler.tech/web-apps/) and
[integrations](https://devantler.tech/integrations/) for others at a fixed price.

## License

KSail is source-available under [PolyForm Shield 1.0.0](LICENSE), with use, redistribution and
noncompetition terms. See the [licensing guide](docs/reader-reference.md#license) and full license
before reusing it. Copied agent skills keep their own licenses, listed in the
[third-party notices](.agents/THIRD-PARTY-NOTICES.md).
