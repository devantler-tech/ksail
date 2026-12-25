# 0013: Keep little cluster state, and give it one shape for the CLI and the operator

- Status: Proposed; nothing in this record is implemented by it
- Date: 2026-12-25
- Related: #6359 (this decision), #6882, #8500, #8501, #8502, #9186, ADR 0002, ADR 0003, ADR 0011

## Context

KSail manages a cluster from its configuration and from what is really there. No management cluster
and no Cluster API are needed on the CLI paths. The comparison in #6359 found this to be a real
advantage: the tools built on Cluster API need a management plane and its database to survive.

KSail still keeps some state, and the CLI and the operator keep it differently. This was read at
commit `b56e1b9e6`:

| | CLI | Operator |
|---|---|---|
| What the user wants | `ksail.yaml` and the native configuration files | `Cluster.spec` |
| What was last applied | `~/.ksail/clusters/<name>/spec.json` | The `ksail.io/last-applied-spec` annotation |
| What an update compares with | The live cluster where KSail can read it, plus three saved fields | The annotation only |
| Format version | EKS records have one, `spec.json` has none | None |
| Two writers at once | A lock for EKS, on one machine; nothing for the others | One active operator, chosen by leader election in the Helm chart |
| Record missing | Compare with the live cluster | Record the wanted settings as already applied |
| Record unreadable | Stop with an error | Treat it as missing |

This has three consequences:

- The operator does not see a change made outside KSail (#8502). It also records a change it could
  not apply (#8500).
- Losing or damaging the annotation hides a pending change, because the wanted settings become the
  new baseline.
- The operator accepts any existing cluster that has the expected name. When the `Cluster` resource
  is deleted, it asks the provider to delete that name (#9186). ADR 0002 rules out acting on a name alone.

## Decision

### Keep only what cannot be read back

A value is stored only when it cannot be read from the configuration, the provider or the cluster.

| Kind of state | Why it is needed | Where it has authority | Who may change it |
|---|---|---|---|
| Wanted configuration | It is the user's intent | `ksail.yaml` with native files, or `Cluster.spec` | The user, or their GitOps tool |
| Identity and ownership | A name can be reused | The provider's own identifiers and KSail's ownership labels, plus the EKS ownership record | KSail, at create, bind or adopt |
| Inputs that cannot be read back | The Talos ISO, the local registry, the Kind mirrors directory, the EKS load balancer controller's service account | The state record | KSail, after a successful change |
| Sizes needed to start again | A stopped EKS node group reports zero nodes | The state record | KSail, at stop |
| Expiry time | It belongs to KSail, not to the provider | The state record | KSail, when the user sets it |
| Progress of an operation | A retry must know what was started | The live resources first, then status or the state record | KSail |
| Credentials and private keys | Access | The user's environment, kubeconfig, a Kubernetes Secret or a secret store | Never KSail's state record |
| Last applied settings | Shows which wanted field changed | A cache: helpful, never proof | KSail |

Talos shows that this works for sensitive material too. KSail does not store the cluster's keys. It
reads them from a running control-plane node before it changes a machine, and stops when it cannot.
The limit is that a cluster with no readable control-plane node cannot be repaired this way.

### One record, two places

The CLI and the operator use one versioned record with the same fields and the same meaning. It
holds the identity, the inputs that cannot be read back, the sizes, the expiry time and the last
applied settings with a digest. It never holds credentials.

- **CLI:** one file for each cluster under `~/.ksail`, written atomically.
- **Operator:** the wanted configuration stays in `Cluster.spec`, observations go in
  `Cluster.status`, and the rest of the record is kept on the `Cluster` object.

The key is the cluster's identity: provider, account or project, region and name. The name alone is
not enough.

Every reader follows the same rules:

- **A missing record** is not an error. KSail looks at the live cluster, reports what it could not
  read back, and never claims that a setting was applied.
- **An unreadable record, or one with a newer version,** stops a change with a message that names
  the record. It is never treated as missing.
- **An older version** is read and upgraded at the next successful write. Today's `spec.json`, which
  has no version, counts as version 0.
- **A record is written only after the change succeeded,** and only for the fields that were really
  applied.

### Observe first, then compare

An update compares the wanted configuration with the live cluster. The record only fills in fields
that cannot be read. When a field can neither be read nor found in the record, KSail reports it as
unknown. It does not guess a default and propose to recreate the cluster.

The CLI does this once, when someone runs it. The operator does it on every pass, about once a minute
for a ready cluster. That is the same idea Crossplane uses. Crossplane also stores state: the wanted
settings and the external identity live on its objects. Neither tool is stateless.

### One owner at a time

Either the CLI or the operator manages a cluster. The owner is recorded in the cluster's identity
marker from ADR 0002, next to the name, distribution and provider.

- **CLI to operator:** the user creates a `Cluster` resource and names the existing cluster in an
  explicit adopt request. The operator checks the identity against the provider, copies the record,
  and then becomes the owner. Without an adopt request it refuses a cluster it did not create.
- **Operator to CLI:** the user releases the cluster. The operator writes the record out, stops
  managing the cluster and leaves it running. Deleting the resource without a release still deletes
  the cluster.
- **The CLI on a cluster the operator owns:** it can read everything. A change goes to
  `Cluster.spec`, and the CLI then shows the progress. When the wanted configuration comes from Git,
  the CLI says so and changes nothing.
- **The operator or its cluster is gone:** the CLI can take the cluster over after an explicit
  confirmation and a check with the provider. This is the recovery path, so it must not need the lost
  operator.

The marker shows who claims to be the owner. As ADR 0002 says, it never allows a change or a deletion
on its own. That needs the provider or a trusted record.

### Two changes at the same time

- **On one machine:** the lock that EKS uses today covers every distribution.
- **On two machines:** the CLI has no shared lock. KSail reads the live state again just before it
  changes something and stops when it differs from the plan. A team that needs more should use the
  operator. A shared remote store for the CLI is not added now.
- **In the operator:** Kubernetes rejects a write based on an old version of the object, and only the
  elected operator acts. Leader election stays on by default in the chart.
- **An interrupted operation:** the next run looks for the resources that were already created, using
  the ownership labels, and continues or cleans up. It does not create them again.

## Where the state is stored

| Option | Decision |
|---|---|
| `Cluster` objects | Used by the operator for wanted configuration, status and the record |
| Files | Used by the CLI on its own, one versioned file for each cluster |
| Shared remote store | Not now. It would add a dependency to the direct path, which is the advantage to protect |
| Secret stores and Kubernetes Secrets | Used for credentials and keys only. The record may hold a reference to them, never the value |

**Size and scale.** The two largest `spec.json` files on a development machine were 0.8 KB and
1.6 KB. Kubernetes allows 256 KiB of annotations on one object, so size is not a limit. The record
keeps only the latest state, never a history, so it does not grow.

Speed is the likely limit. The operator uses the default of one worker and creates a cluster inside
that worker, so one slow create delays all other clusters. More workers need a test first, because
some provisioners change process-wide settings such as `DOCKER_HOST`. No fleet has been measured, so
this record promises no number of clusters.

**Access.** CLI files are readable only by their user. In a cluster, Kubernetes access rules protect
the `Cluster` objects, and Secrets have their own rules.

**Backup and restore.** For the CLI, the project in Git is the backup, and the record can be lost at
the cost listed below. For the operator, a backup must hold the `Cluster` objects with their
annotations and their Secrets. A restored `Cluster` object needs the adopt check, because the cluster
it names may have been replaced since.

## What still works without the record

| Path | Without the record |
|---|---|
| Kind and K3d | Update and delete work. A configured registry or mirrors directory can look like a change |
| Talos | Update works. On Hetzner, a chosen ISO can look like a change. Changes to location, network or SSH key are not detected, with or without the record |
| VCluster, KWOK, GKE and AKS | Lifecycle commands work by name. There is no update that compares with the live cluster |
| EKS | `eks-bind` creates the ownership record again (ADR 0003). The size of a stopped node group is lost |
| Operator | The annotation is written again from the wanted settings, which hides a pending change |

Expiry times are lost on every path.

## Consequences

- A fresh machine needs the project, the credentials and access to the provider. The table above is
  the full list of what it loses.
- KSail has to know, for each provider, which fields it can read. That list must be published, and it
  is work that tools built on Cluster API share with others.
- We can say "no mandatory management cluster and no mandatory Cluster API on the direct paths". We
  cannot say "stateless" or "self-healing" until #8500 and #8502 are delivered and tested.
- The optional Cluster API support in #8464 does not change this record. A cluster created that way
  keeps its state in Cluster API's own objects, and KSail stores only a reference and the owner.

## Delivery

| Work | Issue |
|---|---|
| Versioned, atomic CLI record that is removed with the cluster | #8501 |
| Honest status for a change that was not applied | #8500 |
| Comparison with the live cluster in the operator | #8502 |
| Identity read from the marker, and explicit adoption | #7192, #7195 |
| Operator refuses a cluster it did not create | #9186 |
| Handoff between the CLI and the operator | #6882 |

Tests on real clusters are still open in #6359. They cover a change made from outside, an interrupted
create, a missing node, a fresh machine, and a handoff in both directions.

## Rejected alternatives

- **No stored state at all.** Some inputs cannot be read back, and a name is not an identity.
- **A state file as the only truth, as Terraform uses it.** It goes stale when something changes
  outside the tool, and losing it stops the work.
- **A management cluster for everyone.** It removes the advantage on the direct paths.
- **Separate formats for the CLI and the operator.** That is today's situation, and it makes a handoff
  impossible.
- **Labels or the marker as proof of ownership.** Anyone who can write to the cluster can forge them.
