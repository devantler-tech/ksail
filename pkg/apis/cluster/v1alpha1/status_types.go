package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Condition type strings reported in ClusterStatus.Conditions.
const (
	// ConditionReady is True when the cluster exists and matches the desired spec.
	ConditionReady = "Ready"
	// ConditionProgressing is True while the operator is provisioning or updating the cluster.
	ConditionProgressing = "Progressing"
	// ConditionDegraded is True when reconciliation encountered an error.
	ConditionDegraded = "Degraded"
	// ConditionComponentsReady is True when the cluster's components (CNI, CSI, metrics-server,
	// cert-manager, load-balancer, policy-engine, GitOps) are installed and reconciled. It is
	// independent of ConditionReady (which reports that the cluster itself is provisioned).
	ConditionComponentsReady = "ComponentsReady"
	// ConditionOwned is True when the operator created the underlying cluster or was told to adopt it.
	// Without it the operator neither changes nor deletes a cluster that has the expected name. It is
	// the operator's own record: a name alone does not show who a cluster belongs to.
	ConditionOwned = "Owned"
	// ConditionIgnoredFields is True when the Cluster resource sets CLI-only spec fields the operator
	// does not reconcile (e.g. spec.editor, spec.chat, spec.cluster.connection,
	// spec.cluster.distributionConfig, spec.workload.watch.hooks). The Cluster type is shared between
	// the ksail.yaml CLI configuration and the operator CRD, so a kubectl user can set fields that
	// only the CLI honors; this condition surfaces them explicitly (its message lists the fields)
	// rather than silently accepting and ignoring them. It is purely informational and never affects
	// ConditionReady.
	ConditionIgnoredFields = "IgnoredFields"
)

// ClusterStatus describes the observed state of a Cluster as reconciled by the KSail operator.
// It is the operator's source of truth for observed state; the imperative CLI continues to
// persist its own state under ~/.ksail/clusters/<name>/spec.json independently.
type ClusterStatus struct {
	// Phase is a high-level summary of the cluster lifecycle.
	// +kubebuilder:validation:Enum=Pending;Provisioning;Ready;Stopped;Updating;Deleting;Failed
	Phase ClusterPhase `json:"phase,omitempty"`

	// Conditions represent the latest observations of the cluster's state.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the metadata.generation last processed by the operator.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// KubeconfigSecretRef points to the Secret holding the child cluster's kubeconfig.
	KubeconfigSecretRef *SecretReference `json:"kubeconfigSecretRef,omitempty"`

	// OwnedCluster names the kind of cluster that the Owned condition was recorded for: distribution,
	// provider and, for a cloud that lets the resource choose, the variables that name its region or
	// resource group. A spec that describes another cluster is refused until it is set back.
	OwnedCluster string `json:"ownedCluster,omitempty"`

	// OwnedPlace names the settings that lead to the account or host cluster of the owned cluster. A
	// spec with other settings is refused until they are set back.
	OwnedPlace string `json:"ownedPlace,omitempty"`

	// Endpoint is the stable API server URL of the provisioned cluster, when known.
	Endpoint string `json:"endpoint,omitempty"`

	// NodesReady is the number of cluster nodes reporting Ready.
	NodesReady int32 `json:"nodesReady,omitempty"`

	// NodesTotal is the total number of cluster nodes.
	NodesTotal int32 `json:"nodesTotal,omitempty"`

	// ObservedDistribution is the distribution the cluster's own nodes prove it runs, reported for
	// the self-registered host cluster, whose spec is left empty because the operator does not own
	// its lifecycle. Empty when the nodes prove no single distribution. Observed state only: it never
	// makes the cluster provisionable.
	ObservedDistribution Distribution `json:"observedDistribution,omitempty"`

	// ObservedProvider is the infrastructure provider the cluster's own nodes prove it runs on,
	// reported alongside ObservedDistribution. Empty when the nodes prove no single provider.
	ObservedProvider Provider `json:"observedProvider,omitempty"`

	// LastReconcileTime is when the operator last reconciled this cluster.
	LastReconcileTime *metav1.Time `json:"lastReconcileTime,omitempty"`

	// ExpiresAt is when a TTL-bound cluster is scheduled for automatic deletion, when a TTL is set.
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// GitOps reports observed GitOps reconciliation state for monitoring only.
	// It does NOT control the UI read-only lock, which is a deployment-level configuration.
	GitOps *GitOpsStatus `json:"gitOps,omitempty"`

	// Components reports the install outcome of each component declared in the spec (CNI, CSI,
	// metrics-server, cert-manager, load-balancer, policy-engine, GitOps), so a UI can surface
	// per-component health instead of only the aggregate ComponentsReady condition. It is empty when
	// component installation is not supported for the cluster (e.g. the provisioner exposes no
	// operator-reachable kubeconfig).
	// +listType=map
	// +listMapKey=name
	Components []ComponentStatus `json:"components,omitempty"`
}

// ComponentStatus reports the install outcome of a single cluster component. The ComponentState enum
// it carries lives in its own file (componentstate.go), per the one-enum-per-file convention.
type ComponentStatus struct {
	// Name is the component's installer key (e.g. cilium, cert-manager, flux). It is the list-map key,
	// so it is required (the package default is Optional).
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// State is the component's install outcome in the last reconcile. Always set by the operator.
	// +kubebuilder:validation:Required
	State ComponentState `json:"state"`

	// Message is a human-readable detail, set to the failure reason when State is Failed.
	Message string `json:"message,omitempty"`
}

// SecretReference identifies a Secret by name and (optionally) namespace.
type SecretReference struct {
	// Name is the Secret name.
	Name string `json:"name"`
	// Namespace is the Secret namespace. Empty means the Cluster's namespace.
	Namespace string `json:"namespace,omitempty"`
}

// GitOpsStatus summarizes the GitOps engine reconciliation state observed in the child cluster.
// It is derived from the reconcile diagnostics (Flux/ArgoCD) and is observability-only.
type GitOpsStatus struct {
	// Engine is the GitOps engine detected/configured for the cluster.
	Engine GitOpsEngine `json:"engine,omitempty"`
	// Synced is true when all tracked GitOps resources report a healthy/synced state.
	Synced bool `json:"synced,omitempty"`
	// Message is a human-readable summary of the current GitOps sync state.
	Message string `json:"message,omitempty"`
	// LastSyncTime is the most recent successful sync time observed, when known.
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
}
