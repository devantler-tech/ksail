# 0013: Keep little cluster state, and give it one shape for the CLI and the operator

- Status: Proposed; nothing in this record is implemented by it
- Date: 2026-12-25
- Related: #6359 (this decision), #6882, #8500, #8501, #8502, #9186, ADR 0002, ADR 0003, ADR 0011

## Context

KSail manages a cluster from its configuration and from what is really there. No management cluster
and no Cluster API are needed on the CLI paths. The comparison in #6359 found this to be a real
advantage over tools built on Cluster API. Their workload clusters keep running without the
management cluster, but nobody can change them until it is back. Two exceptions exist today: Talos on
Omni needs the Omni service, and a nested cluster needs its host cluster.

KSail still keeps some state, and the CLI and the operator keep it differently. This was read at
commit `b56e1b9e6`:

|                              | CLI                                                                                                     | Operator                                                                                  |
|------------------------------|---------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------|
| What the user wants          | `ksail.yaml` and the native configuration files                                                         | `Cluster.spec`                                                                            |
| What was last applied        | `~/.ksail/clusters/<name>/spec.json`                                                                    | The annotations `ksail.io/last-applied-spec` and `ksail.io/last-applied-components`       |
| What an update compares with | The live cluster where KSail can read it, plus a few saved fields                                       | Mostly the annotations. K3d node counts and the Talos machine configuration are read live |
| Format version               | EKS records have one, except the expiry time. `spec.json` has none                                      | None                                                                                      |
| Two writers at once          | A lock on one machine for EKS delete, start and stop. Nothing for create, update or other distributions | One active operator, chosen by leader election in the Helm chart                          |
| Record missing               | Compare with the live cluster. EKS refuses instead                                                      | Record the wanted settings as already applied                                             |
| Record unreadable            | Stop with an error                                                                                      | Treat it as missing                                                                       |

The local API behind the desktop app and `ksail open web` saves and removes `spec.json` for EKS only.
A cluster of another kind created there has no record. One that the CLI created and the app deleted
leaves an old record behind, and a cluster that the app later creates with the same name inherits it.

This has three consequences:

- The operator misses most changes made outside KSail (#8502). It also records a change it could not
  apply (#8500).
- Losing or damaging the annotation can hide a pending change, because the wanted settings become the
  new baseline.
- The operator accepts an existing cluster that has the expected name. When the `Cluster` resource is
  deleted, it asks the provider to delete that name (#9186). ADR 0002 rules out acting on a name alone.

## Decision

### Keep only what cannot be read back

A value is stored only when it cannot be read from the configuration, the provider or the cluster. The
last applied settings are the one exception, because only they show who made a change.

| Kind of state                   | Why it is needed                                                               | Where it has authority                                                                 | If it is lost                                             |
|---------------------------------|--------------------------------------------------------------------------------|----------------------------------------------------------------------------------------|-----------------------------------------------------------|
| Wanted configuration            | It is the user's intent                                                        | `ksail.yaml` with native files, or `Cluster.spec`                                      | Restore it from Git                                       |
| Identity                        | A name can be reused                                                           | The provider's own permanent identifiers, checked against the record                   | Bind or adopt the cluster again                           |
| Inputs that cannot be read back | An update must know the old value                                              | The state record                                                                       | The change is reported as unknown                         |
| Last applied settings           | They show whether the user or somebody else made a change                      | The state record                                                                       | Every difference is only reported until the user confirms |
| Component ownership             | Only a component KSail installed may be removed                                | The state record                                                                       | KSail leaves the component in place                       |
| Upgrade baseline                | ADR 0011 compares an upgrade with the exact versions and values applied before | The state record                                                                       | An upgrade stops until the user accepts a new baseline    |
| Sizes needed to start again     | A stopped node group reports zero nodes                                        | The state record                                                                       | The user gives the size                                   |
| Expiry time                     | It belongs to KSail, not to the provider                                       | The state record                                                                       | The user sets it again                                    |
| Progress of an operation        | A retry must know what was started                                             | The state record, checked against the live resources                                   | KSail reports what it finds and stops                     |
| Credentials and private keys    | Access                                                                         | The user's environment, kubeconfig, talosconfig, a Kubernetes Secret or a secret store | Restore them from the user's backup                       |

The inputs that cannot be read back today are the Talos ISO, the local registry, the Kind mirrors
directory, and the service account of the EKS load balancer controller. On Hetzner, KSail also does
not read the location, the networks, the SSH key or the firewall setting. Each of these must be read
from the provider or stored.

### One record, two places

The CLI and the operator use one versioned record with the same fields and the same meaning. It holds
everything the table gives to the state record. It never holds a credential or a private key, and
registry passwords are removed from it. The operator's annotation does not do that today.

- **CLI:** files under `~/.ksail`, written atomically. Identity, progress and applied settings stay in
  separate files, as EKS does today, so one damaged file does not lose the rest.
- **Operator:** the wanted configuration stays in `Cluster.spec`. The record goes in
  `Cluster.status`, which has its own access rules, unlike an annotation. Somebody with access can still
  change it, so the check with the provider gives the authority, not the place.

The record is found by provider, account or project, region and name. That only selects the record. What
proves that it is the right cluster is an identifier from outside the cluster:

- **Cloud providers:** the provider's permanent identifier. It is checked before every change and every
  deletion, so a cluster that was deleted and created again under the same name does not match.
- **Local clusters:** an identifier that KSail makes at create and puts on the containers. Where it
  cannot do that, as with Kind, it records the Docker container IDs, at create or when the user confirms
  an older cluster. It updates the list after its own changes and asks again when none of them match.
- **API endpoint and certificate authority:** also in the record, and checked only by operations that
  connect to the cluster. A deletion through the provider does not need them and works when the cluster
  is stopped or broken, as ADR 0002 requires. When one of them changes for a good reason, the user binds
  the cluster again.

The UID of the `kube-system` namespace is an extra check only. The cluster reports it about itself, and
a restored copy has the same one.

#### What is written before and after a change

- **Before the call to the provider:** the owner, an identifier for this attempt, and the sizes that a
  stop is about to remove. KSail also puts the attempt's identifier on the resources it creates. Without
  this, an interrupted create or stop could not be finished.
- **As soon as it is known:** the provider's permanent identifier.
- **After the change succeeded:** the applied settings, and only those that were really applied.

#### How every reader treats the record

The operator reads the record back after it writes it, and calls the provider only when it is there. An
old resource definition would otherwise drop new status fields without an error, and `helm upgrade` does
not update that definition.

- **Missing:** KSail looks at the live cluster, reports what it could not read back, and never claims
  that a setting was applied. Before the first change or deletion, the CLI shows the identifier it
  found and the user confirms it once. The operator only reports until the user confirms.
- **Unreadable:** changes stop, with a message that names the record. The user can then bind or adopt
  the cluster again, which checks the provider and writes a new record.
- **Written by a newer version:** changes stop, with a message that names the version needed.
- **Older:** it is read, and still written in the old format for a stated period of months. The CLI, the
  desktop app and the operator are often updated at different times, and releases can come many times a
  day. Counting releases would therefore not give anyone time to update.
- **From before this record:** today's `spec.json` and the operator's two annotations count as version 0.
  They hold no identity, so they only hint at what was applied last. A `Cluster` that the operator
  already manages is not refused. The operator takes the identity from the provider, reports it, and
  changes nothing until the user confirms it once.

Deleting a `Cluster` whose record is missing or unreadable must not hang without a reason or delete by
name. The operator reports it and waits until the user adopts the cluster again or releases it. When the
record is missing and the provider knows no such cluster, the operator asks before it creates a new,
empty one, unless the `Cluster` is new.

### Observe first, then compare

An update compares three things: the wanted configuration, the live cluster and the last applied
settings.

| Wanted differs from last applied | Live differs from last applied           | Meaning                                      |
|----------------------------------|------------------------------------------|----------------------------------------------|
| Yes                              | No                                       | The user changed the configuration. Apply it |
| No                               | Yes                                      | Somebody changed the cluster. Report it      |
| Yes                              | Yes, and live is not what the user wants | Both changed. Report it and ask              |

For a field that cannot be read, the last applied value stands in for the live one. When it is in neither
place, KSail reports the field as unknown. It does not guess a default and propose to recreate the
cluster.

The CLI does this once, when someone runs it. The operator does it on every pass, about once a minute
for a ready cluster. That is the same idea Crossplane uses. Crossplane also stores state: the wanted
settings and the external identity live on its objects. Neither tool is stateless.

The operator needs three more rules, because nobody is there to answer a question:

- **A change made outside KSail is reported, not corrected,** until the user turns correction on.
- **Replacing nodes or wiping disks needs the user's consent** for that one change. A lasting yes in
  Git would also approve the next one. Today the operator allows both on every update.
- **An incomplete or failed read never leads to a change.** It is reported and tried again.

### One owner at a time

Either the CLI or the operator manages a cluster. The owner is recorded in the state record and shown
in the identity marker from ADR 0002, next to the name, distribution and provider.

- **CLI to operator:** the user creates a `Cluster` resource with an explicit adopt request. The request
  holds the identifier of the cluster, not only its name, and works once. `ksail` fills it in, so nobody
  has to look it up. The operator checks it with the provider and then becomes the owner. Its first pass
  only reports. Without an adopt request it refuses an existing cluster that is not in its record.
- **Adoption is refused when something would be lost.** Native files, such as Talos patches, have no
  place in `Cluster.spec` today. The operator would see them as unwanted and could remove them from the
  nodes. The adopt request therefore lists the native files in use, and a cluster that uses them cannot
  be adopted until `Cluster.spec` can hold them.
- **Operator to CLI:** the user sets the release in `Cluster.spec`, so a restore keeps it. The operator
  stops managing the cluster and leaves it running, also when the record is unreadable. The CLI then
  imports the record. The `Cluster` object stays until the user deletes it, and deleting it no longer
  touches the cluster. The CLI's first update only reports, because its project may lack settings that
  the live cluster has. Deleting the resource without a release still deletes the cluster.
- **The CLI on a cluster the operator owns:** it can read everything. A change goes to
  `Cluster.spec`, and the CLI then shows the progress. When Flux or Argo CD manages that object, the CLI
  says so and changes nothing.
- **The operator or its cluster is gone:** the CLI can take the cluster over after an explicit
  confirmation and a check with the provider. The CLI cannot know whether the operator is gone or only
  unreachable, and it says so. A takeover writes the new owner to the marker, because the CLI cannot
  reach the lost operator's own record. While the cluster cannot be reached, the takeover is not
  complete, and KSail says so. Until then the CLI may only repair, start or delete the cluster, and it
  writes the marker before any other change.
- **A takeover does not stop a call that the operator already sent to the provider.** The rule of one
  owner covers only changes that the operator starts after the marker is written. KSail says this before
  the takeover and asks the user to stop the operator first when they can. The CLI then reads the live
  state again before its own first change.
- **The operator comes back:** before every change and every deletion it reads both its record and the
  marker. When they disagree, or the marker cannot be read, it stops until the user confirms. After a
  restore it only reports, even when its record was restored too.
- **A create is the one exception.** The marker is not needed while the operator creates a cluster, or
  cleans up a create, that its own recorded attempt started, as long as the cluster's API has never
  answered. Nobody can have finished a takeover before that. When the API has answered, or the operator
  was stopped in between and cannot know, it reads the marker first. When it cannot read the marker, it
  asks the user before it cleans anything up.

The marker can be missing, and it cannot be read while the cluster is stopped. The CLI then checks the
identifier from outside the cluster and asks the user to confirm. As ADR 0002 says, the marker never
allows a change or a deletion on its own. It can make the operator stop and ask, but it never keeps the
user from taking a cluster back.

### Two changes at the same time

- **On one machine:** the lock that EKS uses for delete, start and stop will also cover create, update
  and adopt, for every distribution and for the desktop app.
- **On two machines:** the CLI has no shared lock. KSail reads the live state again just before it
  changes something and stops when it differs from the plan. That makes a clash less likely but does
  not rule it out. A team that needs more should use the operator.
- **In the operator:** only the elected operator acts, and leader election stays on by default in the
  chart. Kubernetes rejects a write based on an old version of the object. That protects the record,
  not the cluster, so the attempt is written before the provider is called.
- **An interrupted operation:** ownership labels help the next run find what was already created. It
  continues or cleans up only when the recorded attempt or the provider's identifier matches, and the
  rules for one owner allow it. If not, it reports what it found and stops. Labels alone never allow a
  deletion.

## Where the state is stored

| Option                               | Decision                                                                                     |
|--------------------------------------|----------------------------------------------------------------------------------------------|
| `Cluster` objects                    | Used by the operator for wanted configuration, status and the record                         |
| Files                                | Used by the CLI on its own, in one versioned folder for each cluster                         |
| Shared remote store                  | Not now. It would add a dependency to the direct path, which is the advantage to protect     |
| Secret stores and Kubernetes Secrets | Used for credentials and keys only. The record may hold a reference to them, never the value |

**The cluster that hosts the operator** cannot be created by that operator. The CLI creates and owns
it, and its record is a CLI record.

**Size and scale.** Three `spec.json` files on a development machine were between 0.8 KB and 1.6 KB.
The record keeps only the latest state, never a history, so it does not grow, and size is not expected
to be a limit. Speed is the more likely one. The operator uses the default of one worker and creates a
cluster inside that worker, so one slow create delays all other clusters. More workers need a test
first, because some provisioners change process-wide settings such as `DOCKER_HOST`. Reading every
cluster each minute also uses the provider's request limits. No fleet has been measured, so this
record promises no number of clusters. A first measurement should use ten small clusters, one of them
slow to create, and record the delay of the others.

**Access.** CLI files are readable only by their user. In a cluster, Kubernetes access rules protect
the `Cluster` objects, and Secrets have their own rules. A credential can be replaced without touching
the record, because the record holds only a reference to it.

### Backup and restore

- **CLI:** back up the project in Git and the talosconfig in a safe place. The record can be lost at
  the cost listed below.
- **Operator:** back up the `Cluster` objects with their status, and their Secrets. Many tools restore
  an object without its status. A restored `Cluster` therefore changes and deletes nothing until the
  user confirms, because the cluster it names may also have been replaced since.
- **Talos keys:** KSail does not back them up. It reads them from a running control-plane node before
  it changes a machine, and stops when it cannot. That read needs the talosconfig. Without the
  talosconfig, or without a control-plane node that answers, KSail cannot repair the cluster. The
  operator has no lasting place for the talosconfig today and needs a Secret for it. Omni holds the
  keys of its own clusters.

## What still works without the record

| Path                                                       | Without the record today                                                                                                                                                                                                                                                                                                                                                                                  |
|------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Kind                                                       | Update and delete work. A changed registry is not noticed. With a mirrors directory set, an update asks to recreate the cluster                                                                                                                                                                                                                                                                           |
| K3d                                                        | Update and delete work. A changed registry is not noticed                                                                                                                                                                                                                                                                                                                                                 |
| Talos                                                      | Update works when the talosconfig is there. A changed registry or ISO is not noticed. On Hetzner, a changed location, network, SSH key or firewall setting is not noticed, with or without the record                                                                                                                                                                                                     |
| VCluster, KWOK, GKE and AKS, and K3s or Vanilla on Hetzner | An update compares the components, the Flux version, the workload tag, the registry credentials and the autoscaler settings, but few of the cluster's own settings. A mirrors directory on Vanilla, or a changed pod autoscaler setting, makes every update ask to recreate the cluster. Any difference other than chart values recreates the cluster after the user confirms, with or without the record |
| EKS                                                        | Update, delete, start and stop are refused until `eks-bind` creates the ownership record again (ADR 0003). The size of a stopped node group and the ownership of the load balancer controller are lost                                                                                                                                                                                                    |
| Operator                                                   | The annotations are written again from the wanted settings, which can hide a pending change                                                                                                                                                                                                                                                                                                               |

Expiry times are lost on every path that has them. GKE has a separate gap: a stop does not save the
size, and a start uses the size the node pool was first created with.

## Consequences

- A fresh machine needs the project, the credentials and access to the provider, and the talosconfig
  for Talos.
- KSail has to know, for each provider, which fields it can read. That list must be published, and it
  is work that tools built on Cluster API share with others.
- We can say "no mandatory management cluster and no mandatory Cluster API on the direct paths". We
  cannot say "stateless" or "self-healing" until #8500 and #8502 are delivered and tested.
- The optional Cluster API support in #8464 does not change this record. A cluster created that way
  keeps its state in Cluster API's own objects, and KSail stores only a reference and the owner.

## Delivery

| Work                                                                                     | Issue        |
|------------------------------------------------------------------------------------------|--------------|
| Versioned, atomic CLI record that is removed with the cluster, also from the desktop app | #8501        |
| Honest status for a change that was not applied                                          | #8500        |
| Comparison with the live cluster in the operator, reporting first                        | #8502        |
| Identity read from the marker, and explicit adoption                                     | #7192, #7195 |
| Operator refuses a cluster it did not create                                             | #9186        |
| Handoff between the CLI and the operator, and a lasting talosconfig for the operator     | #6882        |

Tests on real clusters are still open in #6359. They cover a change made from outside, an interrupted
create, a missing node, a fresh machine, and a handoff in both directions. The GKE size and the
Hetzner fields that are not read need issues of their own.

## Rejected alternatives

- **No stored state at all.** Some inputs cannot be read back, and a name is not an identity.
- **A state file that is needed for every change, as Terraform uses it.** Losing it means importing
  every resource again.
- **A management cluster for everyone.** It removes the advantage on the direct paths.
- **Separate formats for the CLI and the operator.** That is today's situation, and it makes a handoff
  impossible.
- **Labels or the marker as proof of ownership.** Anyone who can write to the cluster can forge them.
