# Cluster lifecycle and recovery comparison

<!-- cspell:words Kommodity k0rdent KubeOne Scaleway Corti Kine -->

29 December 2026 · [KSail comparison and trial history][spike]

A workload may keep running while its management plane is unavailable. The comparison below
focuses on what an operator needs to change or recover the cluster after a workstation or
management service is lost. It records public documentation for each selected release.
Only the KSail observations listed below were exercised.

## Management dependencies

| Product and release          | Evaluated mode                    | Cluster API                     | State needed to resume management                  |
|------------------------------|-----------------------------------|---------------------------------|----------------------------------------------------|
| [KSail 7.225.98][ksail]      | Direct CLI, local Docker          | Absent on this path             | Project files, access and provider-specific inputs |
| [Kommodity 0.189.2][kom]     | Talos cluster from its chart      | Packaged with Kommodity         | Kommodity service and its API database             |
| [Windsor 0.10.3][windsor]    | Terraform and Flux blueprint      | No requirement on this path     | The selected context and Terraform backend state   |
| [k0rdent 1.13.0][kcm]        | KCM-managed workload cluster      | Required for provisioning       | Management cluster resources, providers and access |
| [Omni 1.15.2][omni]          | Self-hosted Talos management      | Unspecified by the cited guide  | Omni's persisted etcd and service configuration    |
| [KubeOne 1.15.2][kubeone]    | Static hosts or managed workers   | Used by the managed worker path | Host inventory or Terraform output, plus access    |
| [Rancher Turtles 0.28.1][rt] | Provisioning through Rancher 2.16 | Required for this mode          | Rancher and the Cluster API management resources   |

- **Kommodity** packages Cluster API with Talos providers and documents PostgreSQL as its usual
  API datastore through Kine. Corti describes production use on Scaleway. It gives no deployed
  version or observed result for recovering management after datastore loss. The datastore
  description comes from the release README. [Kommodity release documentation][kom-docs] ·
  [Corti operating case][corti]
- **Windsor** distributes versioned blueprints that compose infrastructure and GitOps. Its
  documented local backend can be moved to remote Terraform storage for shared access. The named
  backend remains an input to resuming the Terraform-managed path. [Blueprints][blueprints] ·
  [Context state][windsor-state]
- **k0rdent** provides reusable cluster and service templates for many clusters. Its management
  plane holds the declarative workload cluster and provider objects. Cluster API documents a
  planned move between equipped management clusters and gives separate limits for disaster
  recovery. [k0rdent architecture][kcm-docs] · [Cluster API move][capi-move]
- **Omni** manages Talos continuously through its service. The self-hosted recovery guide
  explicitly relies on the service's etcd data, certificates and configuration. Production use
  requires the vendor's commercial licence. [Omni overview][omni-docs] · [Omni recovery][omni-state]
- **KubeOne** reads user-supplied hosts or Terraform output to bootstrap the control plane.
  Static workers can use pre-provisioned hosts. Automatically managed workers use in-cluster
  controllers with Cluster API objects. [KubeOne concepts][kubeone-docs]
- **Rancher Turtles** provisions through Cluster API and can register the resulting clusters in
  Rancher for fleet operations. Merely having a cluster imported for fleet management gives
  no evidence that Turtles can recreate its infrastructure. [Rancher integration][rt-docs]

The published licences of Kommodity, k0rdent KCM, KubeOne and Rancher Turtles are Apache-2.0.
Windsor is MPL-2.0. Omni uses Business Source License 1.1 for its server and publishes separate component terms.
KSail is source-available under PolyForm Shield, with separate documentation terms.
[Kommodity][kom-licence] · [Windsor][windsor-licence] · [KCM][kcm-licence] ·
[Omni][omni-licence] · [KubeOne][kubeone-licence] · [Turtles][rt-licence] · [KSail][ksail-licence]

## What KSail can recover

| Scenario                          | Observed outcome                                                | Remaining boundary                         |
|-----------------------------------|-----------------------------------------------------------------|--------------------------------------------|
| Kind kubeconfig lost              | Update restored it from a running Docker cluster                | A stopped cluster could not supply access  |
| Talos on Docker kubeconfig lost   | Update regenerated it with the original Talos access file       | Loss of Talos access was not exercised     |
| Saved KSail state lost            | Kind and Talos on Docker could still be compared and updated    | The kubeconfig and the project were kept   |
| Worker removed on Talos on Docker | Update added a new worker, which became ready                   | Kind cannot add nodes, so KSail only warns |
| Helm release record removed       | Update installed the component again                            | Tried with cert-manager only               |
| Component deleted or scaled to 0  | Update installed it again on Kind and Talos on Docker           | [Not in 7.228.3 or earlier][component]     |
| Interrupted local create          | The partial cluster remained. The CLI now reports a clean retry | Recovery still requires operator cleanup   |
| EKS creation record absent        | Ownership recovery has an accepted design                       | Fresh-host behaviour still needs proof     |
| CLI and operator handoff          | Shared state and writer rules are proposed                      | Neither handoff direction has been tried   |

[Kind follow-up and trial][kind] · [Talos and interruption trials][local-trial] ·
[Trial of changes by hand][drift-trial] · [Trial of a deleted component][component-trial] ·
[Interruption follow-up][interrupt] · [EKS ownership decision][eks] ·
[Shared state proposal][state]

A direct CLI path avoids installing and recovering a separate management cluster when the
target can supply the needed observations and the operator still has the required access.
This is strongest for a local project managed by one person. Talos on Omni still needs the
Omni service, and nested clusters need their host. Fleet tools trade additional management
state for continuous operation, central policy and a provider ecosystem.

[ADR 0013][state] proposes one versioned record shared by the CLI and operator. Keep durable
identity, unrecoverable inputs and the last applied intent. Use files for standalone operation
and Kubernetes objects for the operator. Reference credentials separately. Check live identity
before writing and hand off ownership explicitly so two writers cannot reconcile the same
cluster independently. Crossplane illustrates this distinction by representing desired state
and external identity on Kubernetes resources. [Crossplane managed resources][crossplane]

The next comparison should exercise the same outcomes across modes. Start on a fresh machine,
interrupt one operation, change a managed field externally, and verify a second reconciliation
is a no-op. Include both directions of CLI-to-controller handoff and a refused change when
ownership is uncertain. Time to initial operation and recovery, operating cost, fleet scale and
cloud parity remain unmeasured. Use the existing [shared state delivery work][operator] and
[provider trials][spike] to record those results.

[spike]: https://github.com/devantler-tech/ksail/issues/6359
[ksail]: https://github.com/devantler-tech/ksail/releases/tag/v7.225.98
[kom]: https://github.com/kommodity-io/kommodity/releases/tag/v0.189.2
[windsor]: https://github.com/windsorcli/cli/releases/tag/v0.10.3
[kcm]: https://github.com/k0rdent/kcm/releases/tag/v1.13.0
[omni]: https://github.com/siderolabs/omni/releases/tag/v1.15.2
[kubeone]: https://github.com/kubermatic/kubeone/releases/tag/v1.15.2
[rt]: https://github.com/rancher/turtles/releases/tag/v0.28.1
[kom-docs]: https://github.com/kommodity-io/kommodity/tree/v0.189.2
[corti]: https://corti.ai/blog/building-the-next-generation-of-healthcare-ai-in-france-on-european-infrastructure
[blueprints]: https://www.windsorcli.dev/docs/blueprints/overview/
[windsor-state]: https://www.windsorcli.dev/docs/reference/cli/contexts/
[kcm-docs]: https://docs.k0rdent.io/v1.13.0/admin/
[capi-move]: https://main.cluster-api.sigs.k8s.io/reference/clusterctl/commands/move.html
[omni-docs]: https://docs.siderolabs.com/omni/overview/what-is-omni
[omni-state]: https://docs.siderolabs.com/omni/self-hosted/restore-omni-database
[kubeone-docs]: https://docs.kubermatic.com/kubeone/v1.15/architecture/concepts/
[rt-docs]: https://ranchermanager.docs.rancher.com/v2.16/integrations-in-rancher/cluster-api/overview
[kom-licence]: https://github.com/kommodity-io/kommodity/blob/v0.189.2/LICENSE
[windsor-licence]: https://github.com/windsorcli/cli/blob/v0.10.3/LICENSE
[kcm-licence]: https://github.com/k0rdent/kcm/blob/v1.13.0/LICENSE
[omni-licence]: https://github.com/siderolabs/omni/tree/v1.15.2#licenses
[kubeone-licence]: https://github.com/kubermatic/kubeone/blob/v1.15.2/LICENSE
[rt-licence]: https://github.com/rancher/turtles/blob/v0.28.1/LICENSE
[ksail-licence]: ../LICENSE
[kind]: https://github.com/devantler-tech/ksail/pull/9361
[local-trial]: https://github.com/devantler-tech/ksail/issues/6359#issuecomment-8094910959
[drift-trial]: https://github.com/devantler-tech/ksail/issues/6359#issuecomment-8186533719
[component]: https://github.com/devantler-tech/ksail/pull/9465
[component-trial]: https://github.com/devantler-tech/ksail/actions/runs/52530362411
[interrupt]: https://github.com/devantler-tech/ksail/pull/9359
[eks]: adr/0003-recover-eks-ownership-without-creation-state.md
[state]: adr/0013-shared-cluster-state-contract.md
[operator]: https://github.com/devantler-tech/ksail/issues/6882
[crossplane]: https://docs.crossplane.io/latest/managed-resources/managed-resources/
