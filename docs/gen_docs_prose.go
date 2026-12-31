// Copyright (c) KSail contributors. All rights reserved.
// Licensed under the PolyForm Shield License 1.0.0. See LICENSE in the project root.

//go:build ignore

// gen_docs_prose.go contains prose constants used by gen_docs.go to build the
// configuration reference page. Separated to keep gen_docs.go focused on logic.
package main

// bt is a single backtick helper for embedding in raw strings.
const bt = "`"

// cbt is the triple-backtick code-block marker.
const cbt = bt + bt + bt

// configFrontmatter is the YAML frontmatter for the configuration reference page.
const configFrontmatter = `---
title: Declarative Configuration
description: Complete reference for ksail.yaml - the project-level configuration file that defines your cluster's desired state.
---`

// configIntroProse introduces the configuration file.
const configIntroProse = `KSail uses declarative YAML configuration files for reproducible cluster setup. This page describes ` + bt + `ksail.yaml` + bt + ` — the project-level configuration file that defines your cluster's desired state.

## What is ksail.yaml?

Each KSail project includes a ` + bt + `ksail.yaml` + bt + ` file describing cluster distribution, networking, components, and workload configuration. Run ` + bt + `ksail project init` + bt + ` to generate it — commit to version control to share with your team.`

// configEnvVarProse documents environment variable expansion.
const configEnvVarProse = `## Environment Variable Expansion

KSail expands ` + bt + `${VAR_NAME}` + bt + ` in the [fields listed below](#scope).

### Syntax

**Basic syntax:** ` + bt + `${VARIABLE_NAME}` + bt + ` — Reference an environment variable. If not set, expands to an empty string and logs a warning.

**Default value syntax:** ` + bt + `${VARIABLE_NAME:-default}` + bt + ` — Use a default value if the variable is not set. No warning is logged when using defaults.

` + cbt + `yaml
spec:
  editor: "${EDITOR:-vim}"
  cluster:
    connection:
      kubeconfig: "${HOME}/.kube/config"
      context: "${KUBE_CONTEXT:-kind-kind}"
    distributionConfig: "${CONFIG_DIR:-configs}/kind.yaml"
    localRegistry:
      registry: "${REGISTRY:-localhost:5000}"
    vanilla:
      mirrorsDir: "${MIRRORS_DIR:-mirrors}"
    talos:
      config: "${TALOS_CONFIG_PATH:-~/.talos/config}"
  provider:
    hetzner:
      sshKeyName: "${HCLOUD_SSH_KEY}"
  workload:
    sourceDirectory: "${WORKLOAD_DIR:-k8s}"
  chat:
    model: "${CHAT_MODEL:-gpt-4o}"
` + cbt + `

### Expansion Behavior

| Syntax            | Variable Set | Variable Not Set          |
| ----------------- | ------------ | ------------------------- |
| ` + bt + `${VAR}` + bt + `          | Uses value   | Empty string + warning    |
| ` + bt + `${VAR:-default}` + bt + ` | Uses value   | Uses default (no warning) |
| ` + bt + `${VAR:-}` + bt + `        | Uses value   | Empty string (no warning) |

### Scope

In ` + bt + `ksail.yaml` + bt + `, environment variables are expanded only in these fields:

- ` + bt + `spec.editor` + bt + `
- ` + bt + `spec.cluster.distributionConfig` + bt + `
- ` + bt + `spec.cluster.connection.kubeconfig` + bt + `
- ` + bt + `spec.cluster.connection.context` + bt + `
- ` + bt + `spec.cluster.localRegistry.registry` + bt + `
- ` + bt + `spec.cluster.vanilla.mirrorsDir` + bt + `
- ` + bt + `spec.cluster.talos.config` + bt + `
- ` + bt + `spec.cluster.eks.awsLoadBalancerControllerServiceAccount` + bt + `
- ` + bt + `spec.provider.hetzner.sshKeyName` + bt + `
- ` + bt + `spec.provider.hetzner.networkName` + bt + `
- ` + bt + `spec.provider.hetzner.placementGroup` + bt + `
- ` + bt + `spec.workload.sourceDirectory` + bt + `
- ` + bt + `spec.workload.tag` + bt + `
- ` + bt + `spec.workload.kustomizationFile` + bt + `
- ` + bt + `spec.workload.scan.exceptions` + bt + `
- ` + bt + `spec.workload.validation.kyvernoApiCallResponses` + bt + `
- ` + bt + `spec.chat.model` + bt + `
- ` + bt + `spec.chat.baseUrl` + bt + `

Every other ` + bt + `ksail.yaml` + bt + ` field keeps a ` + bt + `${VAR}` + bt + ` placeholder as literal text.

They are expanded throughout distribution configs (` + bt + `kind.yaml` + bt + `, ` + bt + `k3d.yaml` + bt + `), and Talos patch files (` + bt + `talos/cluster/` + bt + `, ` + bt + `talos/control-planes/` + bt + `, ` + bt + `talos/workers/` + bt + `):

` + cbt + `yaml
# kind.yaml - Environment variables are expanded before parsing
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."${REGISTRY:-localhost:5000}"]
      endpoint = ["http://${REGISTRY:-localhost:5000}"]
` + cbt + `

` + cbt + `yaml
# talos/cluster/registry.yaml - Environment variables are expanded
machine:
  registries:
    mirrors:
      docker.io:
        endpoints:
          - http://${REGISTRY:-localhost:5000}
` + cbt + `

Because patch files are expanded too, you can inject **registry credentials** into the Talos
machine config as config-as-code — keeping the secret in the environment, never committed. When
` + bt + `localRegistry.credentials` + bt + ` is configured, Talos maps placeholders for both ` + bt + `tokenEnvVar` + bt + ` and
` + bt + `clusterTokenEnvVar` + bt + ` to the effective cluster pull source. Other placeholders still resolve directly.
A configured cluster source remains authoritative even when its variable is missing or empty, so a
default expression cannot silently substitute a broader credential:

` + cbt + `yaml
# talos/cluster/registry-auth.yaml - Credentials are injected from the environment at load time
machine:
  registries:
    config:
      registry.example.com:
        auth:
          username: ${REGISTRY_USER}
          # The common placeholder maps to the effective cluster token source.
          password: ${REGISTRY_TOKEN:-forbidden-fallback}
` + cbt + `

### Example: Credentials

Credentials may be embedded directly in the registry spec, where ` + bt + `${VAR_NAME}` + bt + ` placeholders are
expanded at load time:

` + cbt + `yaml
spec:
  cluster:
    localRegistry:
      registry: "${REGISTRY_USER}:${REGISTRY_PASS}@${REGISTRY_HOST:-ghcr.io}/myorg/myrepo"
` + cbt + `

### Example: Separate push and pull credentials

To give the cluster a **least-privilege, pull-only token** while the CLI keeps a token that can also
push, declare which environment variable each execution path reads. Following the KSail ` + bt + `*EnvVar` + bt + `
convention, these fields hold the **name** of an environment variable, never a token value:

` + cbt + `yaml
spec:
  cluster:
    localRegistry:
      registry: "${REGISTRY_USER}@registry.example.com/myorg/myrepo"
      credentials:
        tokenEnvVar: REGISTRY_TOKEN
        cliTokenEnvVar: REGISTRY_PUBLISH_TOKEN
        clusterTokenEnvVar: REGISTRY_PULL_TOKEN
` + cbt + `

Resolution is deterministic and registry-agnostic — no registry host is special-cased:

- CLI and publish paths read ` + bt + `cliTokenEnvVar` + bt + `, falling back to ` + bt + `tokenEnvVar` + bt + ` only when the override is
  not configured.
- Cluster pull paths — the Flux registry Secret, Argo CD repository credentials, and Talos node
  authentication — read ` + bt + `clusterTokenEnvVar` + bt + `, falling back to ` + bt + `tokenEnvVar` + bt + ` the same way.
- A configured override stays **authoritative** even when its environment variable is missing or
  empty; KSail never silently falls back based on process-environment state.
- When no field is set, the password embedded in ` + bt + `registry` + bt + ` is used.

When ` + bt + `clusterTokenEnvVar` + bt + ` resolves to a different variable than the push path, the credential KSail
persists into the cluster is marked pull-only, so it is never reused to publish artifacts.

` + cbt + `bash
export REGISTRY_USER="registry-user"
export REGISTRY_PUBLISH_TOKEN="write-capable-token"
export REGISTRY_PULL_TOKEN="read-only-token"
ksail cluster create
` + cbt + `

### Example: Multi-Environment Setup

` + cbt + `yaml
spec:
  cluster:
    connection:
      context: "${CLUSTER_NAME:-kind-kind}"
    distributionConfig: "${ENV:-dev}/kind.yaml"
  workload:
    sourceDirectory: "${ENV:-dev}/k8s"
` + cbt + `

` + cbt + `bash
# Development (using defaults)
ksail cluster create

# Production (override with environment variables)
export ENV="prod"
export CLUSTER_NAME="prod-cluster"
ksail cluster create
` + cbt + ``

// configMinimalExampleProse has the minimal ksail.yaml example.
const configMinimalExampleProse = `## Minimal Example

` + cbt + `yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/devantler-tech/ksail/main/schemas/ksail-config.schema.json
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
` + cbt + `

This minimal configuration creates a Vanilla cluster (implemented with Kind) using defaults for all other settings.

## Boolean settings

Use unquoted ` + bt + `true` + bt + ` and ` + bt + `false` + bt + ` for two-way switches. For example, ` + bt + `certManager: true` + bt + `
installs cert-manager. Settings with a third choice keep their named values.
For example, ` + bt + `csi: Default` + bt + ` follows the distribution, while ` + bt + `Enabled` + bt + ` and ` + bt + `Disabled` + bt + ` override it.

The CLI can read older spellings. Update these keys in ` + bt + `ksail.yaml` + bt + ` and in operator
manifests before applying the new Cluster schema.

| Previous setting | New setting | Meaning |
| --- | --- | --- |
| ` + bt + `Enabled` + bt + ` or ` + bt + `Disabled` + bt + ` on binary switches | ` + bt + `true` + bt + ` or ` + bt + `false` + bt + ` | Applies to cert-manager, image verification, autoscaling and the Hetzner ingress firewall. |
| ` + bt + `spec.cluster.talos.extraPortMappings[].protocol` + bt + ` | ` + bt + `udp` + bt + ` | Set ` + bt + `true` + bt + ` for UDP. The default is TCP. |
| ` + bt + `spec.provider.hetzner.placementGroupStrategy` + bt + ` | ` + bt + `spreadPlacementGroups` + bt + ` | Set ` + bt + `false` + bt + ` for None. Spread is the default. |
| ` + bt + `spec.workload.flux.verify.provider` + bt + ` | ` + bt + `useNotation` + bt + ` | Set ` + bt + `true` + bt + ` for notation or ` + bt + `false` + bt + ` for cosign. Omit the key to leave verification off. |

Use only one spelling for each setting. In particular, **` + bt + `useNotation: false` + bt + ` enables cosign verification**.
The generated Flux OCIRepository still uses Flux's native ` + bt + `provider` + bt + ` key.`

// configCompleteExampleProse has the complete ksail.yaml example.
const configCompleteExampleProse = `## Complete Example

` + cbt + `yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/devantler-tech/ksail/main/schemas/ksail-config.schema.json
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  editor: code --wait
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
    connection:
      kubeconfig: ~/.kube/config
      context: kind-kind
      timeout: 5m
    cni: Cilium
    csi: Default
    metricsServer: Enabled
    certManager: true
    policyEngine: Kyverno
    localRegistry:
      registry: localhost:5050
    gitOpsEngine: Flux
  workload:
    sourceDirectory: k8s
    validateOnPush: true
` + cbt + ``

// distributionDetails provides prose after the distribution enum list.
const distributionDetails = `See [Distributions](/concepts/#distributions) for detailed information.

- ` + bt + `Vanilla` + bt + ` (default) – Standard upstream Kubernetes via [Kind](https://kind.sigs.k8s.io/)
- ` + bt + `K3s` + bt + ` – Lightweight Kubernetes via [K3d](https://k3d.io/)
- ` + bt + `Talos` + bt + ` – [Talos Linux](https://www.talos.dev/) on Docker, Kubernetes, Hetzner or Omni
- ` + bt + `VCluster` + bt + ` – Virtual clusters via [vCluster](https://www.vcluster.com/)
- ` + bt + `KWOK` + bt + ` – Simulated clusters via [KWOK](https://kwok.sigs.k8s.io/) (control-plane only, no real workloads)
- ` + bt + `EKS` + bt + ` – Amazon Elastic Kubernetes Service via [eksctl](https://eksctl.io/) (requires AWS credentials and the ` + bt + `eksctl` + bt + ` CLI on ` + bt + `PATH` + bt + `)
- ` + bt + `GKE` + bt + ` – Google Kubernetes Engine. See [GCP credentials, project and location](/providers/gcp/).
- ` + bt + `AKS` + bt + ` – Azure Kubernetes Service. See [Azure credentials, subscription and resource group](/providers/azure/).`

// providerDetails provides prose after the provider enum list.
const providerDetails = `See [Providers](/concepts/#providers) for more details.

- ` + bt + `Docker` + bt + ` (default) – Run nodes as Docker containers (local development)
- ` + bt + `Kubernetes` + bt + ` – Run a nested cluster on an existing Kubernetes cluster
- ` + bt + `Hetzner` + bt + ` – Run nodes on Hetzner Cloud servers (requires ` + bt + `HCLOUD_TOKEN` + bt + `)
- ` + bt + `Omni` + bt + ` – Manage Talos cluster nodes through [Sidero Omni](https://omni.siderolabs.com/)
- ` + bt + `AWS` + bt + ` – Manage EKS clusters on Amazon Web Services (requires standard AWS SDK credentials)
- ` + bt + `GCP` + bt + ` – Manage GKE clusters on Google Cloud (requires Application Default Credentials)
- ` + bt + `Azure` + bt + ` – Manage AKS clusters on Microsoft Azure (requires DefaultAzureCredential-compatible credentials)

> [!NOTE]
> Hetzner supports Vanilla, K3s and Talos. Omni supports Talos only. See the [support matrix](/support-matrix/) for all valid combinations.`

// configDistributionProse describes the distributionConfig field.
const configDistributionProse = `#### distributionConfig

Path to the distribution-specific configuration file or directory. This tells KSail where to find settings like node counts, port mappings, and distribution-specific features.

**Default values by distribution:**

- ` + bt + `Vanilla` + bt + ` → ` + bt + `kind.yaml` + bt + `
- ` + bt + `K3s` + bt + ` → ` + bt + `k3d.yaml` + bt + `
- ` + bt + `Talos` + bt + ` → ` + bt + `talos/` + bt + ` (directory)
- ` + bt + `VCluster` + bt + ` → ` + bt + `vcluster.yaml` + bt + `
- ` + bt + `KWOK` + bt + ` → ` + bt + `kwok/` + bt + ` (directory)
- ` + bt + `EKS` + bt + ` → ` + bt + `eks.yaml` + bt + `
- ` + bt + `GKE` + bt + ` → ` + bt + `gke.yaml` + bt + ` (required for creation, optional for inspection)
- ` + bt + `AKS` + bt + ` → ` + bt + `aks.yaml` + bt + ` (required for creation, optional for inspection)

See [Distribution Configuration](#distribution-configuration) below for details on each format.`

// configConnectionProse describes the connection sub-object.
const configConnectionProse = `#### connection (Connection)

See the [connection fields](#specclusterconnection-connection) for types and defaults.

**Which kubeconfig KSail uses:** the ` + bt + `--kubeconfig` + bt + ` flag, then this field, then the ` + bt + `KUBECONFIG` + bt + ` environment variable, then ` + bt + `~/.kube/config` + bt + `. When ` + bt + `KUBECONFIG` + bt + ` lists several files, KSail uses the first.

**Context defaults by distribution:**

- ` + bt + `Vanilla` + bt + ` → ` + bt + `kind-kind` + bt + `
- ` + bt + `K3s` + bt + ` → ` + bt + `k3d-k3d-default` + bt + `
- ` + bt + `Talos` + bt + ` → ` + bt + `admin@talos-default` + bt + `
- ` + bt + `VCluster` + bt + ` → ` + bt + `vcluster-docker_vcluster-default` + bt + `
- ` + bt + `KWOK` + bt + ` → ` + bt + `kwok-kwok-default` + bt + `

KSail renames the context from Omni to the configured context or, by default, ` + bt + `admin@<cluster-name>` + bt + `.
For managed clusters see [EKS](/distributions/eks/), [GKE](/distributions/gke/) and [AKS](/distributions/aks/).

**Context and cluster name:** a blank context is derived from the cluster name. When ` + bt + `metadata.name` + bt + ` names the cluster, ` + bt + `ksail cluster diff` + bt + ` and ` + bt + `ksail cluster update` + bt + ` reach it through a custom context, such as an OIDC context; a context that follows the naming convention above follows the cluster name instead. ` + bt + `ksail cluster create` + bt + `, a recreation during ` + bt + `ksail cluster update` + bt + `, and the ` + bt + `--name` + bt + ` flag use the context derived from the cluster name. GKE and AKS read the cluster name from the context, so they always derive it.

**Which cluster ` + bt + `ksail workload` + bt + ` commands use:** the ` + bt + `--context` + bt + ` flag, then this field, then the context selected in the kubeconfig. Name the context here when your kubeconfig holds more than one cluster, so that a command never reaches the wrong one. With ` + bt + `--kubeconfig` + bt + `, this field is ignored, and the context selected in that file is used.

**Timeout format:** a whole number with one unit (e.g., ` + bt + `30s` + bt + `, ` + bt + `5m` + bt + `, ` + bt + `1h` + bt + `). Write ` + bt + `90m` + bt + `, not ` + bt + `1h30m` + bt + ``

// cniDetails provides prose after the CNI enum list.
const cniDetails = `See [CNI](/concepts/#container-network-interface-cni) for more details.

- ` + bt + `Default` + bt + ` (default) – Uses the distribution's built-in CNI (` + bt + `kindnetd` + bt + ` for Vanilla, ` + bt + `flannel` + bt + ` for K3s)
- ` + bt + `Cilium` + bt + ` – Installs [Cilium](https://cilium.io/) for advanced networking and observability
- ` + bt + `Calico` + bt + ` – Installs [Calico](https://www.tigera.io/project-calico/) for network policies`

// csiDetails provides prose after the CSI enum list.
const csiDetails = `See [CSI](/concepts/#container-storage-interface-csi) for more details.

- ` + bt + `Default` + bt + ` (default) – Uses the distribution × provider's default behavior:
  - K3s: includes local-path-provisioner
  - Vanilla × Docker: Kind includes local-path-provisioner
  - Talos × Docker: no CSI
  - Talos × Hetzner: includes Hetzner CSI driver
- ` + bt + `Enabled` + bt + ` – Explicitly installs CSI driver (local-path-provisioner for local clusters, Hetzner CSI for Talos × Hetzner)
- ` + bt + `Disabled` + bt + ` – Disables CSI installation (for K3s, this disables the default local-storage)`

// metricsServerDetails provides prose after the MetricsServer enum list.
const metricsServerDetails = `Whether to install [metrics-server](/concepts/#metrics-server) for resource metrics.

- ` + bt + `Default` + bt + ` (default) – Uses distribution's default behavior (K3s includes metrics-server; Vanilla and Talos do not)
- ` + bt + `Enabled` + bt + ` – Install metrics-server
- ` + bt + `Disabled` + bt + ` – Skip installation

When metrics-server is enabled on Vanilla or Talos, KSail automatically:

1. Configures kubelet certificate rotation (` + bt + `serverTLSBootstrap: true` + bt + ` on Vanilla, ` + bt + `rotate-server-certificates: "true"` + bt + ` on Talos)
2. Installs an approver for the certificate requests ([kubelet-csr-approver](/concepts/#kubelet-csr-approver) on Vanilla, kubelet-serving-cert-approver on Talos)
3. Deploys metrics-server with secure TLS communication`

// certManagerDetails explains the cert-manager switch.
const certManagerDetails = `Whether to install [cert-manager](/concepts/#cert-manager) for TLS certificate management.

- ` + bt + `true` + bt + ` – Install cert-manager
- ` + bt + `false` + bt + ` (default) – Skip installation`

// policyEngineDetails provides prose after the PolicyEngine enum list.
const policyEngineDetails = `Policy engine to install for enforcing security, compliance, and best practices. See [Policy Engines](/concepts/#policy-engines) for details.

- ` + bt + `None` + bt + ` (default) – No policy engine
- ` + bt + `Kyverno` + bt + ` – Install [Kyverno](https://kyverno.io/)
- ` + bt + `Gatekeeper` + bt + ` – Install [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/)`

// configLocalRegistryProse describes the localRegistry sub-object.
const configLocalRegistryProse = `#### localRegistry

Registry configuration for GitOps workflows. Supports local Docker registries or external registries with authentication.

**Format:** ` + bt + `[user:pass@]host[:port][/path]` + bt + `

**Examples:**

- ` + bt + `localhost:5050` + bt + ` – Local Docker registry
- ` + bt + `ghcr.io/myorg/myrepo` + bt + ` – GitHub Container Registry
- ` + bt + `${USER}:${PASS}@ghcr.io:443/myorg` + bt + ` – With credentials from environment variables

> [!NOTE]
> Credentials support ` + bt + `${ENV_VAR}` + bt + ` placeholders for secure handling.`

// gitOpsEngineDetails provides prose after the GitOpsEngine enum list.
const gitOpsEngineDetails = `Choose a [GitOps engine](/concepts/#gitops). KSail creates the sync resource in the cluster during setup. If you select an engine and omit the registry, KSail uses ` + bt + `localhost:5050` + bt + `.

- ` + bt + `None` + bt + ` (default) – No GitOps engine
- ` + bt + `Flux` + bt + ` – Install [Flux CD](https://fluxcd.io/) and create a FluxInstance
- ` + bt + `ArgoCD` + bt + ` – Install [Argo CD](https://argo-cd.readthedocs.io/) and create an Application`

// configDistToolOptions describes distribution and tool-specific options.
const configDistToolOptions = `#### Distribution and Tool Options

Advanced configuration options are direct fields under ` + bt + `spec.cluster` + bt + `. See [Schema Support](#schema-support) for the complete structure.

**Talos options (` + bt + `spec.cluster.talos` + bt + `):**

- ` + bt + `config` + bt + ` – Path to talosconfig file (default: ` + bt + `~/.talos/config` + bt + `)
- ` + bt + `version` + bt + ` – Pin the Talos OS version; caps upgrades and selects the node image (default: built-in)
- ` + bt + `iso` + bt + ` – Cloud provider ISO/image ID for Talos Linux (the x86 default follows Hetzner's official changelog; for ARM, look up the matching ISO ID under **Images → ISOs** in the Hetzner Cloud Console). A custom Hetzner ISO requires ` + bt + `version` + bt + ` to match that ISO's Talos release.

KSail cannot infer a Talos release from a custom ISO ID and refuses to generate machine configuration without a version pin. Set ` + bt + `spec.cluster.talos.version` + bt + ` or pass ` + bt + `--distribution-version` + bt + ` when creating or updating the cluster. See [Using a custom Talos ISO](/providers/hetzner/#using-a-custom-talos-iso).

The Kubernetes version is set at the top level (` + bt + `spec.cluster.kubernetesVersion` + bt + `), not under ` + bt + `talos` + bt + `:

- ` + bt + `kubernetesVersion` + bt + ` – Pin the Kubernetes version (e.g. ` + bt + `v1.32.0` + bt + `). When unset, ` + bt + `cluster update` + bt + ` follows the newest version your Talos version supports and new clusters start on the version KSail was tested with, or an older one that the pinned ` + bt + `talos.version` + bt + ` can run

See [provider settings](#specprovider-providerspec) for Hetzner, Omni, AWS, GCP, Azure and Kubernetes.

**EKS upgrade credentials:** experimental control-plane upgrades check the effective EKS and STS credentials, including service-specific overrides. Temporary sessions must report an expiry beyond the bounded wait plus one minute. Reusing a captured selection preserves its expiry and endpoint settings. See [Experimental EKS control-plane upgrades](/distributions/eks/#experimental-control-plane-upgrades).

**Autoscaler options (` + bt + `spec.cluster.autoscaler` + bt + `):** pod and node autoscaling options are documented in the generated [spec.cluster.autoscaler (AutoscalerConfig)](#specclusterautoscaler-autoscalerconfig) sections below.

**Vanilla options (` + bt + `spec.cluster.vanilla` + bt + `):**

- ` + bt + `mirrorsDir` + bt + ` – Directory for containerd host mirror configuration`

// configDistributionConfigProse describes distribution configuration files.
const configDistributionConfigProse = `## Distribution Configuration

KSail references distribution-specific configuration files to customize cluster behavior. The path to these files is set via ` + bt + `spec.cluster.distributionConfig` + bt + `.

For Vanilla and K3s, the number of nodes comes from ` + bt + `kind.yaml` + bt + ` or ` + bt + `k3d.yaml` + bt + `. If you set ` + bt + `controlPlanes` + bt + ` or ` + bt + `workers` + bt + ` in ` + bt + `ksail.yaml` + bt + `, or with a flag, that number is used instead. The nodes in ` + bt + `kind.yaml` + bt + ` keep their other settings, such as port mappings.

### Vanilla (implemented with Kind) Configuration

**Default:** ` + bt + `kind.yaml` + bt + `

See [Kind Configuration](https://kind.sigs.k8s.io/docs/user/configuration/) for the full schema.

**Example:**

` + cbt + `yaml
# kind.yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - containerPort: 30000
        hostPort: 30000
` + cbt + `

### K3s (implemented with K3d) Configuration

**Default:** ` + bt + `k3d.yaml` + bt + `

See [K3d Configuration](https://k3d.io/stable/usage/configfile/) for the full schema.

**Example:**

` + cbt + `yaml
# k3d.yaml
apiVersion: k3d.io/v1alpha5
kind: Simple
servers: 1
agents: 2
ports:
  - port: 8080:80
    nodeFilters:
      - loadbalancer
` + cbt + `

### Talos Configuration

**Default:** ` + bt + `talos/` + bt + ` directory

Talos uses a directory structure for [Talos machine configuration patches](https://docs.siderolabs.com/talos/v1.14/reference/configuration/overview). Place YAML patch files in ` + bt + `talos/cluster/` + bt + ` (all nodes), ` + bt + `talos/control-planes/` + bt + `, or ` + bt + `talos/workers/` + bt + `:

` + cbt + `yaml
# talos/cluster/kubelet.yaml  (applies to all nodes)
machine:
  kubelet:
    extraArgs:
      max-pods: "250"
` + cbt + `

See [Talos Configuration Reference](https://docs.siderolabs.com/talos/v1.14/reference/configuration/overview) for patch syntax. Set node counts under ` + bt + `spec.cluster` + bt + `.

` + cbt + `yaml
spec:
  cluster:
    distribution: Talos
    distributionConfig: talos
    controlPlanes: 3
    workers: 2
` + cbt + `

#### Port Mappings (Docker Provider)

On macOS, Docker runs in a Linux VM, so MetalLB virtual IPs are not accessible from the host. Use ` + bt + `extraPortMappings` + bt + ` to expose container ports directly:

` + cbt + `yaml
spec:
  cluster:
    distribution: Talos
    talos:
      extraPortMappings:
        - containerPort: 80
          hostPort: 8080
          udp: false
        - containerPort: 443
          hostPort: 8443
          udp: false
` + cbt + `

Access services at ` + bt + `http://localhost:8080` + bt + `. Ports are exposed on the first control-plane node; in multi-control-plane clusters, ` + bt + `extraPortMappings` + bt + ` apply only to that node.`

// configSchemaProse describes JSON Schema support.
const configSchemaProse = `## Schema Support

KSail provides a JSON Schema for IDE validation and autocompletion. Reference it at the top of your ` + bt + `ksail.yaml` + bt + `:

` + cbt + `yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/devantler-tech/ksail/main/schemas/ksail-config.schema.json
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec: {}
` + cbt + `

IDEs with YAML language support (e.g., VS Code + [Red Hat YAML extension](https://marketplace.visualstudio.com/items?itemName=redhat.vscode-yaml)) provide field autocompletion, inline docs, validation, and enum suggestions.

KSail also checks the file when a command loads it: a key it does not recognise — a misspelling, or a setting nested at the wrong level — is reported as a warning that names the key's path and, when one is close, the key you probably meant. KSail ignores that key, so rename or remove it. KSail reads only the first YAML document in the file, so it also warns when another document with content follows it, or when the file holds no settings at all. Commands whose output you may want to use in a script, such as ` + bt + `ksail workload get` + bt + `, print these warnings to standard error. Shell completion prints none, and ` + bt + `ksail workload get` + bt + ` does not read the file when you pass ` + bt + `--kubeconfig` + bt + `.`
