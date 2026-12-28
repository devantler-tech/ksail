---
name: ksail
description: Use the ksail CLI to spin up and manage Kubernetes clusters (Kind/K3d/Talos/vCluster/KWOK — local via Docker; Talos/K3s/kubeadm on Hetzner; EKS, GKE and AKS) and GitOps workloads declaratively. Triggers on requests involving Kubernetes clusters, Flux/ArgoCD GitOps bootstrapping, Kind/K3d/Talos/vCluster/KWOK/EKS/GKE/AKS, multi-tenancy onboarding, OIDC authentication, or the ksail CLI/MCP server.
---

# ksail

KSail bundles common Kubernetes tooling (kubectl, helm, kind, k3d, vcluster, flux, argocd, …) into a single Go binary. Clusters on this machine need only Docker. The others need that provider's credentials, and EKS also needs the `eksctl` CLI.

Full docs: <https://ksail.devantler.tech>. Treat the docs site and `ksail <command> --help` as the source of truth; do not paraphrase flag semantics — link users to the relevant page instead.

## Prerequisites

- `ksail` on `PATH` (see <https://ksail.devantler.tech/installation/>)
- Docker running, for clusters on this machine
- Credentials, only for a cluster somewhere else

The [support matrix](https://ksail.devantler.tech/support-matrix/) says which distribution runs on which provider, and what each provider needs. Read it before you suggest a combination.

## When to use this skill

Invoke when the user asks to:

- Create, start, stop, update, inspect or delete a Kubernetes cluster
- Start a KSail project (`ksail.yaml`, native distribution config, `k8s/` kustomization) or add an environment to one
- Set up GitOps with Flux or Argo CD, or deliver a change through it
- Apply, generate, validate, scan, debug or watch Kubernetes workloads
- Back up or restore cluster resources
- Move container images in and out of a cluster without internet access
- Manage SOPS-encrypted secrets
- Work with the ksail MCP server, web UI or AI chat

## First cluster

In an empty folder, with Docker running:

```bash
ksail project init --name my-app --distribution Vanilla   # writes ksail.yaml, kind.yaml and k8s/
ksail cluster create                                      # creates and starts the cluster
# Add a manifest to k8s/ and list it in k8s/kustomization.yaml, then:
ksail workload apply -k k8s
ksail workload get pods
```

Walk-through: <https://ksail.devantler.tech/start/quickstart/>

## GitOps

This is the workflow KSail is built around, and the same commands serve a laptop and production. The manifests in `k8s/` are
the source of truth: KSail packages them, and Flux or Argo CD applies them.

```bash
ksail project init --name my-app --distribution K3s --gitops-engine Flux --local-registry localhost:5050
ksail cluster create       # also installs Flux and connects it to the registry
ksail workload validate    # checks the manifests, needs no cluster
ksail workload push        # packages k8s/ and pushes it to the registry
ksail workload reconcile   # tells Flux to apply it, and waits for the result
```

- After a change, run the last three commands again. Don't use `ksail workload apply` on a cluster that GitOps manages:
  the engine overwrites it.
- Flux deploys only what `kustomization.yaml` lists, and each manifest needs its `namespace`.
- For another environment, use `ksail project env add` and pass its file to every command, for example
  `ksail --config ksail.prod.yaml workload push`.
- If a change doesn't arrive, run `ksail cluster diagnose`.

Walk-through: <https://ksail.devantler.tech/start/deliver-with-gitops/>

### Start from a template

- **A whole platform on Hetzner Cloud**, with networking, certificates, sign-in, databases, monitoring and backups:
  <https://github.com/devantler-tech/platform-template>
- **An application that runs on such a platform**, in Go, .NET, SvelteKit or another language:
  <https://github.com/devantler-tech/application-template>

Suggest them when the user wants more than a first cluster. The user creates the repository and enters the credentials.

## Commands

- `ksail project`: `init` starts a project, `env` manages its environments
- `ksail cluster`: `create`, `update`, `diff`, `info`, `list`, `diagnose`, `connect`, `switch`, `start`, `stop`, `delete`, `backup`, `restore`, `oidc`, `repair` (local state files), `forget` (a local context, not the cluster)
- `ksail workload`:
  - deliver: `validate`, `scan`, `push`, `reconcile`, `apply`, `install` (Helm charts), `watch`
  - write and change: `create`, `gen`, `edit`, `scale`, `rollout`, `expose`, `delete`
  - look and debug: `get`, `describe`, `explain`, `logs`, `wait`, `exec`, `debug`, `forward`, `network`, `mirror`, `intercept`
  - images: `images`, `export`, `import`
  - secrets with SOPS: `cipher`
- `ksail tenant`: `create`, `delete`
- `ksail open`: `web`, `desktop`, `chat` (with GitHub Copilot, a key for another AI provider, or a local model), `mcp` (see [MCP server](#mcp-server))
- `ksail telemetry`: `status`, `on`, `off`. It is off until the user turns it on. Leave that to the user.

Every option has its own page under <https://ksail.devantler.tech/cli-flags/>. Look there, or run the command with `--help`, instead of answering from memory.

## MCP server

`ksail open mcp` runs a stdio MCP server. It exposes the `ksail cluster`, `ksail workload` (including the nested
`ksail workload cipher` SOPS operations), project and tenant commands as consolidated MCP tools:
`cluster_read`, `cluster_write`, `workload_read`, `workload_write`, `project_read`, `project_write` and
`tenant_write`. Some installs of this skill register the server for you; others, such as a skills-only plugin listing, do not.

- **When the tools are available**, prefer them for cluster and workload operations.
- **When they are not**, run the same operations with the `ksail` CLI. Never block on the MCP server.
- **Never enable, approve, register or reconfigure an MCP server yourself**, whether or not the user asked for the tools. The commands below are for the user to run.
- **If the user wants the tools and the client lacks them**, tell the user, and point them to the per-client setup steps at
  <https://ksail.devantler.tech/integrations/ai-mcp/>. The user makes the change in their client. If a ksail entry already exists
  but is disabled, they enable it (in Claude Code, from the `/mcp` panel) rather than adding another. Otherwise they register one,
  for example `claude mcp add ksail -- ksail open mcp` in Claude Code for the current project, or
  `claude mcp add --scope user ksail -- ksail open mcp` for every project (options go before `--`; anything after it is passed to ksail),
  or `codex mcp add ksail -- ksail open mcp` in Codex. Clients that read an `mcpServers` map take
  `{"mcpServers": {"ksail": {"command": "ksail", "args": ["open", "mcp"]}}}`. Remind them to enable or approve only an entry
  that runs `ksail open mcp` with the `ksail` on their `PATH`, never a binary inside the repository. If a registered server fails
  to connect, see <https://ksail.devantler.tech/integrations/mcp/#troubleshooting>.

## Safety

- `ksail cluster delete` destroys clusters and (with `--delete-storage`) local volumes. Confirm intent before running non-interactively.
- `ksail cluster update` may recreate clusters when immutable fields change; use `--dry-run` first.
- `ksail workload cipher encrypt`/`rotate` mutate files in-place; ensure they are committed before rotation.
