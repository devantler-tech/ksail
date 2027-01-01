---
title: Troubleshooting
description: Common issues and solutions when using KSail
---

## Cluster Creation Issues

### Docker Connection Failed

Verify Docker is running with `docker ps`. If not running, start Docker Desktop (macOS) or `sudo systemctl start docker` (Linux).

### Kind asks for Delegate=yes

On Linux, `docker ps` can work even when Kind cannot create a Vanilla cluster. If the error mentions `Delegate=yes`, check the [Kind requirements for rootless Docker](https://kind.sigs.k8s.io/docs/user/rootless/). Kind needs cgroup v2 and permission to manage the node's cgroups.

### Cluster Creation Hangs

Common causes: insufficient resources, firewall blocking Docker network access, or leftover cluster state.

```bash
ksail cluster list
docker system df
docker stats --no-stream
```

### Port Already in Use

If `ksail cluster create` says `registry port is already in use`, another container or program has the
port of the local registry. A second KSail project on the same computer is a common cause.

The simplest way on is another port in `ksail.yaml`. Then run the command again:

```yaml
spec:
  cluster:
    localRegistry:
      registry: localhost:5051
```

To keep the port, find out what uses it and stop that first:

```bash
docker ps --filter publish=5050 # containers
lsof -nP -iTCP:5050 -sTCP:LISTEN # programs, on macOS and Linux
```

```powershell
netstat -ano | findstr :5050
```

If it says
`registry of an existing cluster does not serve the requested port`,
follow the advice below that line: set the old port back, or delete the cluster first with
`ksail cluster delete`.

## Incomplete Nested Cluster Deletion

Deleting a nested cluster can remove its final owned namespace and then fail on a later host API
read. KSail keeps the local connection and reports the failure. A retry refuses resource deletion
when ownership can no longer be proven, even if a familiar context name remains.

Investigate the reported API error and any remaining host resources separately. If you only want
to retire the stale **local connection**, the recovery command accepts one exact context in one
explicit file:

```bash
ksail cluster forget --kubeconfig ./nested.config --context kind-nested
```

This command makes no API requests, runs no credential plugins, and never deletes cluster or host
resources. It does not prove deletion completed or repair the reported API failure. Other contexts
and shared cluster/user entries in the selected file are kept. The current context is cleared only
if it is the one forgotten. Repeating the command for an absent context makes no changes. Missing,
unreadable or malformed files remain errors; `KUBECONFIG` and current-context defaults are not used.
Read-only files and files locked by another writer are also refused. Use the same canonical file
path as other kubeconfig writers, and avoid simultaneous edits from tools that do not honor
client-go's `.lock` convention. Do not remove another writer's lock to force recovery.

## GitOps Workflow Issues

### Registry Access and Image Push Failures

KSail automatically retries transient registry errors (HTTP 429, 5xx, timeouts) during cluster create/update (external registries, up to 5 attempts) and `ksail workload push` (up to 3 attempts), with exponential backoff 5s–30s. For authentication errors, verify connectivity and credentials:

```bash
curl -I https://registry.example.com/v2/
docker ps | grep registry
ksail project init --local-registry '${REG_USER}:${REG_TOKEN}@registry.example.com/my-org/my-repo'
```

- `external registry credentials are incomplete: username is set but password is empty` — a username was provided (e.g. `GITHUB_ACTOR` is set) but the password/token is missing. Export the token environment variable (e.g. `export GITHUB_TOKEN=...`) and ensure both are set in `spec.cluster.localRegistry.registry` in `ksail.yaml`, or re-initialize with `ksail project init --local-registry 'user:token@host/repo'`.
- `registry requires authentication` — missing or incorrect `--local-registry` credentials
- `registry access denied` — credentials lack write permission
- `registry is unreachable` — DNS failure, firewall, or registry down

To diagnose mirror registry health, replace `my-registry` with a name from the first command.

```bash
docker ps --filter label=io.ksail.registry --format 'table {{.Names}}\t{{.Status}}'
docker inspect --format '{{json .State.Health}}' my-registry
```

A registry container created for a named cluster records that cluster in a label. Cluster deletion removes the registries labelled with that cluster, plus registries without a cluster label — created by older KSail versions, or created without a cluster name — whose container name starts with `<cluster-name>-`. A registry whose name another existing cluster would also use (for example `foo-bar-ghcr.io` while both `foo` and `foo-bar` exist) is kept, because that cluster may share it.

Replace `my-cluster` with your cluster's name to list its registries.

```bash
docker ps -a --filter label=io.ksail.registry.cluster=my-cluster --format 'table {{.Names}}\t{{.Status}}'
```

That filter does not show unlabelled registries. To see those too, list registries whose name contains `<cluster-name>-`, together with their cluster label:

```bash
docker ps -a --filter label=io.ksail.registry --filter name=my-cluster- --format 'table {{.Names}}\t{{.Label "io.ksail.registry.cluster"}}\t{{.Status}}'
```

The name filter matches any part of a name, so read the cluster column: a row naming another cluster belongs to that cluster, and an empty column marks an unlabelled registry.

### Flux cannot find the initial workload artifact

Older KSail versions could configure Flux before pushing the first workload artifact. If that push
failed, retrying `ksail cluster update` can report `No changes detected` while Flux still has nothing
to apply. When Flux reports a missing manifest for the configured source and tag,
`ksail cluster diff` and `ksail cluster update` show a warning and identify the tag.

Run the following commands from the project directory, using the same `--config` option as the
failed update if you supplied one. The `FluxInstance` should already show the configured tag under
`spec.sync.ref`, and the `OCIRepository` should report a missing manifest, such as `manifest unknown`.

```bash
ksail workload get fluxinstance flux -n flux-system -o yaml
ksail workload get ocirepository flux-system -n flux-system -o yaml
```

Fix the registry write error reported by the failed update first. If this project owns publication
of the repository and tag, check out the intended manifests and confirm that the configured push
target matches the Flux source. Check `KSAIL_REGISTRY` if set, since it can override the project's
registry for `workload push`. Then publish the artifact.

```bash
ksail workload push
```

If CI or another project publishes the tag, restore the artifact through that publisher. Once the
intended artifact is available, trigger reconciliation and check the root Kustomization.

```bash
ksail workload reconcile
ksail workload get kustomization flux-system -n flux-system -o yaml
```

Recovery is complete when the Kustomization reports `Ready=True` and its `status.lastAppliedRevision`
matches the OCIRepository's `status.artifact.revision` for the expected tag. Run the OCIRepository
check above again to read that revision.

### Flux Operator Installation Timeout

Flux CRDs can take 7–10 minutes on resource-constrained systems; KSail allows up to 12 minutes. If timeouts persist, check resources (`docker stats`) and ensure 4 GB+ RAM.

```bash
ksail workload get pods -n flux-system
kubectl get crd fluxinstances.fluxcd.controlplane.io -o jsonpath='{.status.conditions[?(@.type=="Established")].status}'
```

### Cluster Stability Check Failures

KSail checks cluster stability at two points during installation:

- **Before infrastructure components** (Cilium CNI only): Ensures the eBPF dataplane is ready before deploying components (like metrics-server) that depend on ClusterIP connectivity.
- **Before GitOps engines**: Ensures the API server is fully ready — especially important for K3s/K3d clusters, which report creation success before the API server can serve requests.

If you see `cluster not stable before infrastructure installation`, `cluster not stable after infrastructure installation`, or `in-cluster API connectivity check failed`, check resources and optionally recreate with fewer components:

```bash
ksail workload get nodes
ksail workload get pods -A | grep -v Running
ksail cluster delete && ksail cluster create
```

If the error mentions `connectivity check pod image pull failed` with `ImagePullBackOff` or `ErrImagePull`, the check pod could not pull `busybox:1.36.1`. Check Docker Hub rate limits and network access from the nodes.

### Flux Reconciliation Fails Immediately

When `ksail workload reconcile` fails, KSail automatically displays a [diagnostic report](/guides/gitops-workflows/#automatic-failure-diagnostics) showing failing resources, pods, and recent warning events. Use this output as a starting point before running manual `kubectl` commands.

`ksail workload reconcile` automatically resets HelmReleases stuck in Failed or Stalled states before polling begins. If a HelmRelease reset does not resolve the issue, or if a Flux Kustomization encounters a permanent error, reconciliation also fails fast (without waiting for the timeout):

- **Build failure** — Kustomize cannot render your manifests (invalid YAML, missing patches, schema errors). Fix the manifests and re-push.
- **Health check failure** — A deployed workload failed its readiness/liveness probe. Check pod logs for the affected workload.
- **Upstream dependency failure** — A Kustomization that another depends on failed permanently; dependent Kustomizations fail immediately to surface the root cause rather than timing out.

Run `ksail workload get kustomization -n flux-system` and `ksail workload get pods -A | grep -v Running` to identify the failing resource and its error message.

### Flux/ArgoCD Not Reconciling

If changes don't appear after `ksail workload reconcile`, check status and logs:

```bash
ksail workload get pods -n flux-system  # Flux
ksail workload get pods -n argocd       # ArgoCD
ksail workload logs -n flux-system deployment/source-controller
ksail workload reconcile --timeout=5m
```

## Image Export Issues

### Images Spread Across Nodes

For Docker-backed Vanilla and K3s clusters with multiple nodes, `ksail workload export`
collects the named image references found across the node inventories into one archive,
including references held only by a worker. Repeated references are exported once.
Use repeatable `--image` flags to select images held on different nodes.

If a requested reference is unavailable, a required node inventory cannot be read, or an
exported image is incomplete, the command fails and preserves any existing destination
archive. Restore access to the affected node or import the missing image, then retry.
Allow disk space for private staging content and the completed archive during a multi-node export.

### Importing on a Different CPU Architecture

An export carries image content only for the CPU architecture of the nodes it ran on, such as
`linux/amd64`. A multi-platform image still keeps its full image index in the archive, so the
archive lists architectures it has no content for. After such an export, KSail warns which
images other architectures cannot use.

`ksail workload import` checks each node's architecture before it copies anything. If the archive
has no content for a node's architecture for one of its multi-platform images, the import stops
and names those images. To move images to a cluster with a different architecture, export them
from a cluster of that architecture, or pull them there from their registry.

### Blob Integrity Check Failed

After `ksail workload export`, KSail validates the SHA256 digest of every blob in the exported OCI tar archive. If a blob is truncated or corrupt — which `ctr export` can produce silently when containerd's content store has incomplete data (e.g., from an interrupted image pull or runner resource pressure) — you will see an error like:

```text
blob integrity check failed: blob blobs/sha256/<hex>: computed SHA256 <actual> (read N of M bytes)
```

or

```text
blob integrity check failed: tar archive is truncated or corrupted: ...
```

**Resolution**: The containerd content store on the node has an incomplete or corrupt blob for one of the exported images. Pull a fresh copy of the affected image locally and import it into the cluster to replace the corrupt data, then re-export:

```bash
# Replace this example with the affected image and tag.
image=nginx:stable
docker pull "$image"
# Save it to a tar archive
docker save -o fresh.tar "$image"
# Import the fresh image into the cluster
ksail workload import fresh.tar
# Re-export
ksail workload export
```

If the error spans multiple images or you cannot identify the affected image from the blob SHA, recreate the cluster to force a full re-pull of all images:

```bash
ksail cluster delete && ksail cluster create
ksail workload export
```

## Component Installation Issues

### Installation Failures and Timeouts

KSail retries transient Helm registry errors automatically (5 attempts, exponential backoff). For persistent failures, check resources with `docker stats` and `curl -I https://ghcr.io`, then recreate: `ksail cluster delete && ksail cluster create`. On resource-constrained systems, increase Docker limits, skip optional components, or use K3s.

## Configuration Issues

### Invalid ksail.yaml

Validate against the [schema](https://github.com/devantler-tech/ksail/blob/main/schemas/ksail-config.schema.json). To compare your file with a new one, run `ksail project init --output ./example --distribution Vanilla` in an empty directory.

### Environment Variables Not Expanding

Check the [fields that support expansion](/configuration/declarative-configuration/#scope). Use `test -n "$MY_TOKEN" && echo set` to check a value without printing it. Export the variable before starting KSail.

### Kubernetes Commands Hang During Sign-in

If a command hangs while opening a browser or waiting for sign-in, check whether
the kubeconfig runs an external [credential plugin](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#client-go-credential-plugins).
Use the kubeconfig file and context that the stalled KSail command targeted.
With `kubectl` installed, run the following after replacing the example values:

```bash
kubectl --kubeconfig ./cluster.config --context my-cluster config view --minify \
  -o jsonpath='{.users[0].user.exec.command}{"\n"}'
```

This reads the local file and prints only the configured executable. An empty
line means the user for that context has no exec plugin. A name identifies the
plugin to check. The Kubernetes request timeout can expire while KSail is still
waiting for that plugin to return credentials.

Complete the sign-in if you expected the prompt. If the prompt has stalled,
interrupt a read-only command with Ctrl+C and follow the plugin provider's login
instructions. Then try a read-only request against the same target:

```bash
ksail workload get pods --kubeconfig ./cluster.config --context my-cluster
```

A pod list or a `No resources found` message confirms that the request reached
the cluster and the active identity can list pods in the selected namespace.

## LoadBalancer Issues

### LoadBalancer Service Stuck in Pending

If `kubectl get svc` shows `<pending>` for `EXTERNAL-IP`, check [load balancing defaults](/configuration/loadbalancer/) and the controller for your provider.

- **Vanilla**: `docker ps | grep ksail-cloud-provider-kind`
- **Talos**: `kubectl get pods -n metallb-system`
- **Hetzner**: `kubectl get pods -n kube-system | grep hcloud`

### Cannot Access LoadBalancer IP

If connection fails despite an external IP, ensure the application listens on `0.0.0.0` (not `127.0.0.1`). Debug with `kubectl logs -l app=my-app`, `kubectl describe svc my-app`, and `kubectl exec -it <pod-name> -- netstat -tlnp` to check listening ports.

### MetalLB IP Pool Exhausted

If new Services stay pending, check `kubectl describe service <name>` for allocation errors. If the pool is full, [add another pool](/configuration/loadbalancer/#metallb-ip-pool-exhausted).

## Network Issues

### CNI Installation Failed

If pods stay in `ContainerCreating` with CNI errors, run `ksail workload get pods -A -l k8s-app=cilium` or `ksail workload get pods -A -l k8s-app=calico-node`. Inspect the failing pod's events before changing the network configuration.

## Talos Issues

### Transient Image Pull Failures

KSail automatically retries transient Talos node image pull failures (up to 3 attempts, exponential backoff 5s–30s) to handle network glitches from `ghcr.io` (e.g., 504 Gateway Timeout). `Talos image pull attempt N failed (retrying in Xs): ...` messages are expected — no action required.

If all retries fail, check your internet connection and `ghcr.io` availability with `curl -I https://ghcr.io/v2/`, then retry with `ksail cluster delete && ksail cluster create`.

### "failed to append CA certificate to RootCAs pool" on `cluster update`

`ksail cluster update` against a Talos cluster fails with:

```text
failed to apply updates: failed to sync cluster secrets:
  failed to create Talos client for secret sync:
  failed to create Talos client from saved config:
  failed to create client connection:
  failed to append CA certificate to RootCAs pool
```

This means the CA certificate stored under the current context in `~/.talos/config` is structurally malformed. KSail validates the saved CA before opening a Talos client and surfaces the path, context name, and underlying X.509 parse error.

**Recover automatically:**

```bash
ksail cluster repair
```

The `talosconfig-ca` repair detects a known single-byte BasicConstraints corruption pattern, fixes it in place, and writes a timestamped backup (`~/.talos/config.bak.<timestamp>`) before overwriting. The repair is idempotent and only modifies CA bytes whose corruption it recognizes.

**Verify manually** (optional):

```bash
yq '.contexts[.context].ca' ~/.talos/config | base64 -d | openssl x509 -noout -text
```

If neither the repair nor a backup restore work, regenerate the talosconfig by re-running `ksail cluster create` (note: this requires destroying and recreating the cluster).

## VCluster Issues

### Transient Startup Failures

KSail automatically retries transient VCluster startup failures (up to 5 attempts, 5-second delay), including exit status 22/EINVAL, D-Bus errors, network transients, GHCR pull failures, and node join timeouts (kubelet TLS bootstrap). `Retrying cluster create (attempt 2/5)...` messages are expected — no action required.

If all retries fail, check Docker resource limits. See the [VCluster guide](/distributions/vcluster/#troubleshooting) for details.

### kubectl Commands Fail After VCluster Creation

Wait a few seconds if `kubectl get nodes` returns connection errors immediately after creation — VCluster control planes need time to start. Verify the active context with `kubectl config current-context` and `ksail workload get nodes`.

## Hetzner Cloud Issues

- **HCLOUD_TOKEN not working**: Verify read/write permissions (Hetzner Cloud Console → Security → API Tokens). Test with `hcloud server list` if installed.
- **Talos ISO not found**: The default ISO ID may be outdated. Find the correct ID in [Hetzner Cloud Console](https://console.hetzner.com/) under Images → ISOs.

## Getting More Help

Check [GitHub Issues](https://github.com/devantler-tech/ksail/issues) and [Discussions](https://github.com/devantler-tech/ksail/discussions). Include the KSail version, OS, relevant provider, error and steps to reproduce. Remove private values from logs and configuration before sharing them.
