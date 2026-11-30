package v1alpha1

import "github.com/devantler-tech/ksail/v7/pkg/envvar"

// ExpandEnvVars expands environment variable placeholders in a fixed set of
// string fields of the cluster configuration: paths, contexts, the registry
// (including its credentials) and a few other user-supplied values. Every
// other field stays literal; envvar_drift_test.go records the skip list and
// checks that the configuration reference documents this set.
//
// Placeholders use the format ${VAR_NAME}. If a referenced environment variable
// is not set, the placeholder is replaced with an empty string.
//
// This method should be called after unmarshaling the configuration, before
// defaults are applied or paths are resolved.
func (c *Cluster) ExpandEnvVars() {
	c.expandSpec()
}

func (c *Cluster) expandSpec() {
	// Expand top-level Spec fields
	c.Spec.Editor = envvar.Expand(c.Spec.Editor)

	// Expand ClusterSpec fields
	c.expandClusterSpec()

	// Expand ProviderSpec fields
	c.expandProviderSpec()

	// Expand WorkloadSpec fields
	c.expandWorkloadSpec()

	// Expand ChatSpec fields
	c.expandChatSpec()
}

func (c *Cluster) expandClusterSpec() {
	cluster := &c.Spec.Cluster

	// Expand cluster-level fields
	cluster.DistributionConfig = envvar.Expand(cluster.DistributionConfig)

	// Expand Connection fields
	cluster.Connection.Kubeconfig = envvar.Expand(cluster.Connection.Kubeconfig)
	cluster.Connection.Context = envvar.Expand(cluster.Connection.Context)

	// Expand entire registry string including credentials and host. When
	// ResolveCredentials() is called later, the envvar.Expand() calls within it
	// become no-ops since expansion has already occurred.
	cluster.LocalRegistry.Registry = envvar.Expand(cluster.LocalRegistry.Registry)

	// Note: SOPS.AgeKeyEnvVar is the name of the env var itself, not a value to expand

	// Expand distribution-specific options
	c.expandVanillaOptions()
	c.expandTalosOptions()
	c.expandEKSOptions()
}

func (c *Cluster) expandVanillaOptions() {
	vanilla := &c.Spec.Cluster.Vanilla
	vanilla.MirrorsDir = envvar.Expand(vanilla.MirrorsDir)
}

func (c *Cluster) expandTalosOptions() {
	talos := &c.Spec.Cluster.Talos
	talos.Config = envvar.Expand(talos.Config)
}

func (c *Cluster) expandEKSOptions() {
	eks := &c.Spec.Cluster.EKS
	eks.AWSLoadBalancerControllerServiceAccount = envvar.Expand(
		eks.AWSLoadBalancerControllerServiceAccount,
	)
}

func (c *Cluster) expandProviderSpec() {
	c.expandHetznerOptions()
}

func (c *Cluster) expandHetznerOptions() {
	hetzner := &c.Spec.Provider.Hetzner
	hetzner.SSHKeyName = envvar.Expand(hetzner.SSHKeyName)
	hetzner.NetworkName = envvar.Expand(hetzner.NetworkName)
	hetzner.PlacementGroup = envvar.Expand(hetzner.PlacementGroup)
	// Note: TokenEnvVar is the name of the env var itself, not a value to expand
	// So we don't expand it here
}

// expandWorkloadSpec expands environment references in workload paths and validation inputs.
func (c *Cluster) expandWorkloadSpec() {
	c.Spec.Workload.SourceDirectory = envvar.Expand(c.Spec.Workload.SourceDirectory)
	c.Spec.Workload.Tag = envvar.Expand(c.Spec.Workload.Tag)
	c.Spec.Workload.KustomizationFile = envvar.Expand(c.Spec.Workload.KustomizationFile)
	c.Spec.Workload.Scan.Exceptions = envvar.Expand(c.Spec.Workload.Scan.Exceptions)
	c.Spec.Workload.Validation.KyvernoAPICallResponses = envvar.Expand(
		c.Spec.Workload.Validation.KyvernoAPICallResponses,
	)
}

func (c *Cluster) expandChatSpec() {
	c.Spec.Chat.Model = envvar.Expand(c.Spec.Chat.Model)
	c.Spec.Chat.BaseURL = envvar.Expand(c.Spec.Chat.BaseURL)
}
