package clustererr

import "errors"

// ErrClusterNotFound is returned when a cluster operation is attempted on a non-existent cluster.
// This error is used by all provisioner implementations (Kind, K3d, Talos) when attempting
// to delete, start, or stop a cluster that does not exist.
var ErrClusterNotFound = errors.New("cluster not found")

// ErrProviderNotSet is returned when an infrastructure provider is required but not configured.
var ErrProviderNotSet = errors.New("infrastructure provider not set")

// ErrNoNodesFound is returned when a cluster has no nodes.
var ErrNoNodesFound = errors.New("no nodes found for cluster")

// ErrNotHetznerProvider is returned when an operation requires a Hetzner provider but a different provider is set.
var ErrNotHetznerProvider = errors.New("infrastructure provider is not a Hetzner provider")

// ErrNoControlPlaneNodes is returned when no control-plane nodes are found.
var ErrNoControlPlaneNodes = errors.New("no control-plane nodes found for cluster")

// ErrUnsupportedDistribution is returned when an unsupported distribution is specified.
var ErrUnsupportedDistribution = errors.New("unsupported distribution")

// ErrUnsupportedProvider is returned when an unsupported provider is specified.
var ErrUnsupportedProvider = errors.New("unsupported provider")

// ErrMissingDistributionConfig is returned when no pre-loaded distribution config is provided.
var ErrMissingDistributionConfig = errors.New("missing distribution config")

// ErrRecreationRequired is returned when configuration changes require cluster recreation.
var ErrRecreationRequired = errors.New("cluster recreation required; use delete + create instead")

// ErrConfigNil is returned when a required configuration is nil.
var ErrConfigNil = errors.New("config is nil")

// ErrNoProviderConfigured is returned when no infrastructure provider is configured for an operation.
var ErrNoProviderConfigured = errors.New("no provider configured to get node IPs")

// ErrDockerClientNotConfigured is returned when Docker client is required but not configured.
var ErrDockerClientNotConfigured = errors.New("docker client not configured")

// ErrClusterDoesNotExist is returned when attempting to update a cluster that doesn't exist.
var ErrClusterDoesNotExist = errors.New(
	"cluster does not exist; use 'ksail cluster create' to create a new cluster",
)

// ErrClusterExists is returned when attempting to create a cluster that already exists.
var ErrClusterExists = errors.New(
	"cluster already exists; use 'ksail cluster update' to change it, " +
		"or 'ksail cluster delete' to remove it first " +
		"(do that if creating it was stopped or failed)",
)

// ErrTalosConfigRequired is returned when TalosConfig credentials are required but not available.
// This occurs when attempting to update a Talos cluster without valid PKI credentials.
var ErrTalosConfigRequired = errors.New(
	"TalosConfig required for cluster updates but not available",
)

// ErrClusterNotFoundInDistributions is returned when a cluster was not found in any distribution.
var ErrClusterNotFoundInDistributions = errors.New("cluster not found in any distribution")

// ErrCreateNotSupported is returned when create is called on a multi-distribution provisioner.
var ErrCreateNotSupported = errors.New("create not supported without specifying distribution")

// ErrUpgradeSkipped is returned when an upgrade is skipped because it is managed externally
// (e.g., Omni-managed Talos clusters). The orchestrator should treat this as a no-op with
// an informational message rather than a failure.
var ErrUpgradeSkipped = errors.New("upgrade skipped")

// ErrUpgraderNotSupported is returned when a provisioner does not implement the Upgrader interface.
var ErrUpgraderNotSupported = errors.New("provisioner does not support version upgrades")

// ErrVersionUndetermined is returned when the running version cannot be determined from the cluster state.
var ErrVersionUndetermined = errors.New("cannot determine running version")

// ErrOperationNotSupported is returned when an operation is not supported on a provisioner.
var ErrOperationNotSupported = errors.New("operation not supported")

// ErrKubeconfigNotReady is returned by a Connector when the provisioned cluster's kubeconfig has
// not been published yet, signalling the caller to retry later.
var ErrKubeconfigNotReady = errors.New("provisioned cluster kubeconfig not ready")

// ErrKubeconfigContextMissing is returned when a named context (or the cluster it references) is
// absent from a kubeconfig being minified for publication.
var ErrKubeconfigContextMissing = errors.New("kubeconfig context not found")

// ErrKubeconfigPublishInvalid is returned when a kubeconfig Secret publish is asked to run without a
// host clientset or with empty kubeconfig data.
var ErrKubeconfigPublishInvalid = errors.New("invalid kubeconfig publish request")
