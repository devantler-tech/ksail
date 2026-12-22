# KSail architecture

How the repository is laid out and how its packages fit together. [AGENTS.md](AGENTS.md) holds the
rules for changing them.

## Project structure

```text
/
├── main.go                 # Main entry point
├── internal/               # Internal (import-restricted/private) packages
│   ├── buildmeta/          # Build-time version metadata (Version, Commit, Date) injected via ldflags
│   ├── controller/         # controller-runtime reconcilers for the KSail operator (Cluster CRs)
│   └── testutil/           # Shared test utilities (home-env isolation, root checks, snapshot helpers)
├── pkg/                    # Core packages
│   ├── addressmask/        # Keeps server addresses out of progress output and error text
│   ├── toolgen/            # Tool generation for AI assistants
│   ├── apis/               # API types and schemas
│   ├── cli/                # CLI wiring, UI, and Cobra commands
│   │   ├── annotations/    # Command annotation constants
│   │   ├── cmd/            # CLI command implementations
│   │   ├── dockerutil/     # Docker client lifecycle management utilities
│   │   ├── editor/         # Editor configuration resolution
│   │   ├── flags/          # CLI flag handling utilities
│   │   ├── kubeconfig/     # Kubeconfig file path helpers
│   │   ├── lifecycle/      # Cluster lifecycle orchestration
│   │   ├── setup/          # Component setup (CNI, mirror registries, etc.)
│   │   └── ui/             # Terminal UI (ASCII art, chat TUI, confirmations)
│   ├── client/             # Tool clients (kubectl, helm, flux, argocd, sops, etc.; eksctl is a binary shim)
│   ├── di/                 # Dependency injection
│   ├── envvar/             # Environment variable utilities
│   ├── fsutil/             # Filesystem utilities (includes configmanager)
│   ├── k8s/                # Kubernetes helpers/templates
│   ├── notify/             # CLI notifications and progress display
│   ├── operator/           # Kubernetes operator manager and REST API server (reconcilers in internal/controller)
│   ├── runner/             # Cobra command execution helpers
│   ├── strutil/            # String utilities
│   ├── telemetry/          # Opt-in usage counts; the contract is docs/adr/0012
│   ├── timer/              # Command timing and performance tracking
│   ├── webui/              # Embedded web UI assets (built from web/ui, served by `ksail open web` and the operator)
│   └── svc/                # Services (installers, managers, etc.)
│       ├── chat/           # AI chat integration (GitHub Copilot SDK)
│       ├── detector/       # Detects installed Kubernetes components (Helm releases, K8s API)
│       │   ├── cluster/    # Detects distribution, provider, cluster name from kubeconfig context
│       │   └── gitops/     # Detects existing GitOps CRs (FluxInstance, ArgoCD Application) in source dir
│       ├── diff/           # Computes ClusterSpec config diffs and classifies update impact
│       ├── image/          # Container image export/import services
│       │   └── parser/     # Parses image references from Dockerfiles
│       ├── installer/      # Component installers (CNI, CSI, metrics-server, etc.)
│       ├── mcp/            # Model Context Protocol server
│       ├── provider/       # Infrastructure providers (docker, hetzner, omni)
│       ├── provisioner/    # Distribution provisioners (Vanilla, K3s, Talos, VCluster, KWOK, EKS)
│       ├── registryresolver/ # OCI registry detection, credential resolution, and artifact push
│       └── state/          # Cluster state persistence for distributions without introspection
├── charts/                 # Helm charts
│   └── ksail-operator/     # Operator + embedded web UI chart (keep README.md in sync with values.yaml)
├── copilot-plugin/         # ksail agent skill (published via devantler-tech/agent-plugins)
├── desktop/                # Native desktop app (shared Go module; opt in with -tags desktop)
├── web/                    # Web UI source
│   └── ui/                 # Vite/React SPA, embedded into the binary via pkg/webui
├── docs/                   # Astro documentation source
│   ├── dist/               # Generated site (after npm run build)
│   └── package.json        # Node.js dependencies for documentation
├── schemas/                # JSON schema for ksail-config
│   ├── doc.go              # contains //go:generate go run gen_schema.go for schema generation
│   ├── gen_schema.go       # schema generator code invoked by go:generate; produces ksail-config.schema.json
│   └── ksail-config.schema.json  # JSON Schema for ksail.yaml — consumable by YAML language servers and editors (including VS Code YAML tooling)
├── vsce/                   # VSCode extension source
│   ├── src/                # Extension TypeScript source
│   └── package.json        # Extension manifest and dependencies
├── go.mod                  # Go module file
└── README.md               # Main repository documentation
```

## Architecture overview

For a deeper dive into KSail's design and internals, refer to:

- [Architecture Guide](https://ksail.devantler.tech/architecture/) — Design principles, component architecture, provider/provisioner model, and state persistence
- [Development Guide](https://ksail.devantler.tech/development/) — Development environment setup, coding standards, testing patterns, and CI/CD workflows

**Providers vs Provisioners:**

- **Providers** (`pkg/svc/provider/`) manage infrastructure lifecycle (start/stop containers or cloud servers)
  - `docker.Provider`: Runs Kubernetes nodes as Docker containers
  - `hetzner.Provider`: Runs Kubernetes nodes as Hetzner Cloud servers
  - `omni.Provider`: Manages Talos cluster nodes through the Sidero Omni SaaS API
  - `applecontainer.Provider`: Runs Talos nodes as containers on Apple's `container` runtime (macOS) by driving its CLI; not yet selectable as a `spec.cluster.provider` value
  - `aws.Provider`: Manages EKS clusters on Amazon Web Services
- **Provisioners** (`pkg/svc/provisioner/`) configure and manage Kubernetes distributions
  - `KindClusterProvisioner` (`pkg/svc/provisioner/cluster/kind/`): Uses Kind SDK for standard upstream Kubernetes
  - `K3dClusterProvisioner` (`pkg/svc/provisioner/cluster/k3d/`): Uses K3d via Cobra/SDK for lightweight K3s clusters
  - `TalosProvisioner` (`pkg/svc/provisioner/cluster/talos/`): Uses Talos SDK for immutable Talos Linux clusters
  - `VClusterProvisioner` (`pkg/svc/provisioner/cluster/vcluster/`): Uses vCluster Go SDK (Vind Docker driver) for virtual Kubernetes clusters
  - `KWOKProvisioner` (`pkg/svc/provisioner/cluster/kwok/`): Uses kwokctl for simulated Kubernetes clusters (lightweight, no real workloads)
  - `EKSProvisioner` (`pkg/svc/provisioner/cluster/eks/`): Shells out to an external `eksctl` binary (via `pkg/client/eksctl`) for managed EKS clusters on AWS — the one tool KSail does not embed

**Distribution Names (user-facing):**

| Distribution | Tool    | Provider              | Description                                      |
|--------------|---------|-----------------------|--------------------------------------------------|
| `Vanilla`    | Kind    | Docker                | Standard upstream Kubernetes                     |
| `K3s`        | K3d     | Docker                | Lightweight K3s in Docker                        |
| `Talos`      | Talos   | Docker, Hetzner, Omni | Immutable Talos Linux                            |
| `VCluster`   | Vind    | Docker                | Virtual clusters via vCluster (Vind) in Docker   |
| `KWOK`       | kwokctl | Docker                | Simulated Kubernetes cluster (no real workloads) |
| `EKS`        | eksctl  | AWS                   | Managed Kubernetes on Amazon Web Services        |

**Key Packages:**

- `pkg/toolgen/`: AI tool generation — auto-generates tools from the Cobra command tree for both the MCP server and the Copilot chat assistant. All runnable CLI commands (except excluded meta commands: `chat`, `mcp`, `completion`, `help`, root — see `toolgen.DefaultOptions()` and `ai.toolgen.exclude`) are automatically exposed as tools; do NOT manually register individual tool handlers. Parent commands annotated with `ai.toolgen.consolidate` group their subcommands into a single tool, then `ai.toolgen.permission` splits them into read/write pairs (e.g., `cluster_read`, `cluster_write`). Adding a new CLI command under a consolidated parent automatically makes it available as an MCP tool and a chat tool — no separate tool registration is needed
- `pkg/apis/`: API types, schemas, and enums; each enum type lives in its own file under `pkg/apis/cluster/v1alpha1/` (e.g., `distribution.go`, `cni.go`, `csi.go`, `loadbalancer.go`, `gitopsengine.go`, etc.); the `EnumValuer` interface is in `enum.go`; API-level validation errors (e.g., `ErrInvalidDistribution`, `ErrInvalidGitOpsEngine`, `ErrClusterNameTooLong`, `ErrInvalidDistributionProviderCombination`) are centralized in `errors.go`
- `pkg/client/`: Tool clients (argocd, docker, eksctl, flux, helm, k9s, klogutil, kubeconform, kubectl, kubescape, kustomize, netretry, oci, reconciler, sops) — all embedded as Go libraries except eksctl, which shells out to an external `eksctl` binary; distribution tools like kind, k3d, and vcluster are used directly via their SDKs in provisioners, not wrapped in `pkg/client/`.
- `pkg/svc/`: Services including installers, providers, and provisioners
  - `pkg/svc/chat/`: AI chat integration using GitHub Copilot SDK with embedded CLI documentation; `sandbox.go` exports `IsPathWithinDirectory` which uses `fsutil.EvalCanonicalPath` for path containment checks
  - `pkg/svc/detector/`: Detects installed Kubernetes components by querying Helm release history and the Kubernetes API; used by the update command to build accurate baseline state
    - `pkg/svc/detector/cluster/`: Detects Kubernetes distribution, provider, and cluster name by analyzing kubeconfig context names and server endpoints; exposes `DetectInfo`, `DetectDistributionFromContext`, and `ResolveKubeconfigPath`
    - `pkg/svc/detector/gitops/`: Detects existing GitOps Custom Resources (FluxInstance, ArgoCD Application) managed by KSail in the source directory
  - `pkg/svc/diff/`: Computes configuration differences between old and new ClusterSpec values; classifies update impact (in-place, reboot-required, recreate-required)
  - `pkg/svc/image/`: Container image export/import services for Vanilla and K3s distributions; `parser/` sub-package provides `ParseAllImagesFromDockerfile` for extracting all `FROM` directives from multi-stage Dockerfiles (used by Flux installer to include distribution controller images in mirror cache warming)
  - `pkg/svc/installer/`: Component installers (CNI, CSI, metrics-server, etc.); `internal/hetzner/` holds shared utilities for the Hetzner installers—`hcloudccm.Installer` is a type alias for `hetzner.Installer`, while `hetznercsi.Installer` is a thin wrapper that embeds `*hetzner.Installer` and adds a pre-install gate waiting for `hcloud-ccm` to label all nodes with `instance.hetzner.cloud/provided-by` (preventing a CSI topology registration race); both share a single `EnsureSecret` implementation; `flux/Dockerfile.distribution` tracks Flux distribution controller images (updated by Dependabot) that are deployed by the Flux operator when creating a FluxInstance but are not part of the Helm chart — included in `Images()` output for mirror cache warming
  - `pkg/svc/mcp/`: Model Context Protocol server for Claude and other AI assistants; tools are auto-generated from root Cobra commands via `pkg/toolgen/` (not manually registered) — all operational cluster/workload/tenant commands (both read and write) are consolidated into 5 tools via `ai.toolgen.consolidate` + `ai.toolgen.permission`: `cluster_read`, `cluster_write`, `workload_read`, `workload_write`, `tenant_write` (the `cipher` SOPS subcommands are nested under `workload`, so they fold into `workload_write`)
  - `pkg/svc/provider/`: Infrastructure providers (docker, hetzner, omni)
  - `pkg/svc/provisioner/`: Distribution provisioners (Vanilla, K3s, Talos, VCluster, KWOK, EKS)
  - `pkg/svc/registryresolver/`: OCI registry detection, resolution, credential merging from cluster secrets (Flux dockerconfigjson / ArgoCD repo secret), and artifact push utilities; `ErrExternalRegistryCredentialsIncomplete` is returned when a username is set (e.g. `GITHUB_ACTOR`) but the password/token is missing
  - `pkg/svc/state/`: Cluster state persistence for distributions that cannot introspect running configuration (Kind, K3d); stores spec as JSON in `~/.ksail/clusters/<name>/spec.json`
- `pkg/client/reconciler/`: Common base for GitOps reconciliation clients (Flux and ArgoCD)
- `pkg/di/`: Dependency injection for wiring components
- `pkg/k8s/`: Kubernetes helpers and templates
- `pkg/cli/`: CLI wiring, commands, and terminal UI components
- `pkg/envvar/`: Environment variable utilities
- `pkg/fsutil/`: Filesystem utilities (includes configmanager for configuration loading); exports `EvalCanonicalPath` (filepath.Abs + filepath.EvalSymlinks with parent fallback) for safe path canonicalization, and `ReadFileSafe` for path-traversal-safe file reads — **all user-supplied file path arguments in CLI commands must be canonicalized with `EvalCanonicalPath` before use** (resolves symlinks, prevents symlink-escape attacks); for output paths that may not yet exist, call `os.MkdirAll(filepath.Dir(outputPath), <mode>)` first, then `EvalCanonicalPath`; for constrained reads, use `ReadFileSafe` instead of reimplementing containment checks
- `pkg/notify/`: CLI notifications and progress display utilities
- `pkg/runner/`: Cobra command execution helpers
- `pkg/timer/`: Command timing and performance tracking
