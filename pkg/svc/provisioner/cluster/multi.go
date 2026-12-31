package clusterprovisioner

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	kwokprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kwok"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	docker "github.com/docker/docker/client"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// MultiProvisioner wraps multiple distribution provisioners and routes operations
// to the appropriate one based on which cluster exists. It is used when only a
// cluster name and provider are known (without distribution information).
type MultiProvisioner struct {
	clusterName    string
	kubeconfigPath string
}

// NewMultiProvisioner creates a provisioner that tries multiple distributions.
func NewMultiProvisioner(clusterName string) *MultiProvisioner {
	return &MultiProvisioner{clusterName: clusterName}
}

// WithKubeconfig retains the resolved kubeconfig for each distribution's
// lifecycle operations, including post-start readiness checks.
func (m *MultiProvisioner) WithKubeconfig(path string) *MultiProvisioner {
	m.kubeconfigPath = path

	return m
}

// operation is a function that operates on a provisioner with a cluster name.
type operation func(Provisioner, string) error

// supportedDistributions returns all supported distributions in priority order.
func supportedDistributions() []v1alpha1.Distribution {
	return []v1alpha1.Distribution{
		v1alpha1.DistributionVanilla,
		v1alpha1.DistributionK3s,
		v1alpha1.DistributionTalos,
		v1alpha1.DistributionVCluster,
		v1alpha1.DistributionKWOK,
	}
}

// Start starts the cluster by trying each distribution's provisioner.
func (m *MultiProvisioner) Start(ctx context.Context, name string) error {
	return m.delegateToExisting(ctx, name, "start",
		func(p Provisioner, n string) error { return p.Start(ctx, n) },
	)
}

// Stop stops the cluster by trying each distribution's provisioner.
func (m *MultiProvisioner) Stop(ctx context.Context, name string) error {
	return m.delegateToExisting(ctx, name, "stop",
		func(p Provisioner, n string) error { return p.Stop(ctx, n) },
	)
}

// Delete deletes the cluster by trying each distribution's provisioner.
func (m *MultiProvisioner) Delete(ctx context.Context, name string) error {
	return m.delegateToExisting(ctx, name, "delete",
		func(p Provisioner, n string) error { return p.Delete(ctx, n) },
	)
}

// Exists checks if the cluster exists in any distribution.
func (m *MultiProvisioner) Exists(ctx context.Context, name string) (bool, error) {
	found := false
	err := m.forExistingCluster(
		ctx,
		name,
		func(_ Provisioner, _ string) error {
			found = true

			return nil
		},
	)

	// forExistingCluster returns ErrClusterNotFoundInDistributions if not found,
	// which is expected - we just return false in that case
	if err != nil && !errors.Is(err, clustererr.ErrClusterNotFoundInDistributions) {
		return false, err
	}

	return found, nil
}

// List lists all clusters across all distributions.
func (m *MultiProvisioner) List(ctx context.Context) ([]string, error) {
	var allClusters []string

	for _, dist := range supportedDistributions() {
		provisioner, err := CreateMinimalProvisioner(dist, m.clusterName, m.kubeconfigPath, "")
		if err != nil {
			continue
		}

		clusters, err := provisioner.List(ctx)
		if err != nil {
			continue
		}

		allClusters = append(allClusters, clusters...)
	}

	return allClusters, nil
}

// Create is not supported by the multi-distribution provisioner.
func (m *MultiProvisioner) Create(_ context.Context, _ string) error {
	return clustererr.ErrCreateNotSupported
}

// delegateToExisting finds the existing cluster and delegates the operation,
// wrapping any error with a descriptive verb.
func (m *MultiProvisioner) delegateToExisting(
	ctx context.Context,
	name string,
	verb string,
	operation operation,
) error {
	return m.forExistingCluster(
		ctx,
		name,
		func(p Provisioner, n string) error {
			err := operation(p, n)
			if err != nil {
				return fmt.Errorf("failed to %s cluster: %w", verb, err)
			}

			return nil
		},
	)
}

// forExistingCluster finds an existing cluster across all distributions and applies an operation.
// Returns ErrClusterNotFoundInDistributions if the cluster doesn't exist in any distribution.
// When Docker could not be reached, nothing was looked up, so it returns that error instead.
func (m *MultiProvisioner) forExistingCluster(
	ctx context.Context,
	name string,
	operation operation,
) error {
	clusterName := name
	if clusterName == "" {
		clusterName = m.clusterName
	}

	var unreachable error

	for _, dist := range supportedDistributions() {
		provisioner, err := CreateMinimalProvisioner(dist, clusterName, m.kubeconfigPath, "")
		if err != nil {
			continue
		}

		exists, err := provisioner.Exists(ctx, clusterName)
		if err != nil {
			if docker.IsErrConnectionFailed(err) {
				unreachable = err
			}

			continue
		}

		if exists {
			return operation(provisioner, clusterName)
		}
	}

	if unreachable != nil {
		return fmt.Errorf("look up cluster %q: %w", clusterName, unreachable)
	}

	return fmt.Errorf("%w: %s", clustererr.ErrClusterNotFoundInDistributions, clusterName)
}

// CreateMinimalProvisioner creates a minimal provisioner for a specific distribution.
// Minimal provisioners only need enough configuration to identify containers —
// they don't require full cluster configuration.
//
// The kubeconfigPath and providerType parameters allow callers that have
// richer context to pass it through; when empty, defaults
// are used ("" and ProviderDocker respectively).
func CreateMinimalProvisioner(
	dist v1alpha1.Distribution,
	clusterName string,
	kubeconfigPath string,
	providerType v1alpha1.Provider,
) (Provisioner, error) {
	if providerType == "" {
		providerType = v1alpha1.ProviderDocker
	}

	switch dist {
	case v1alpha1.DistributionVanilla:
		return createMinimalKindProvisioner(clusterName, kubeconfigPath)
	case v1alpha1.DistributionK3s:
		return createMinimalK3dProvisioner(clusterName, kubeconfigPath), nil
	case v1alpha1.DistributionTalos:
		return createMinimalTalosProvisioner(clusterName, kubeconfigPath, providerType)
	case v1alpha1.DistributionVCluster:
		return createMinimalVClusterProvisioner(clusterName, kubeconfigPath)
	case v1alpha1.DistributionKWOK:
		return kwokprovisioner.NewProvisioner(clusterName, "", nil).
			WithKubeconfig(kubeconfigPath), nil
	case v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS:
		return nil, fmt.Errorf(
			"%w: managed cloud distributions do not support the multi-provisioner path",
			ErrUnsupportedDistribution,
		)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedDistribution, dist)
	}
}

// kindProvisionerFactory constructs the Kind provisioner for the minimal
// multi-provisioner path. It is an indirected package var (rather than a direct
// call) so tests can substitute a spy and assert the kindConfig and kubeconfig
// arguments it receives, without reflecting over the provisioner's unexported
// fields. Production always uses kindprovisioner.CreateProvisioner.
//
//nolint:gochecknoglobals // injected for testability; see SetKindProvisionerFactory in export_test.go
var kindProvisionerFactory = kindprovisioner.CreateProvisioner

// createMinimalKindProvisioner builds the smallest valid Kind provisioner
// while preserving the caller-owned kubeconfig path.
func createMinimalKindProvisioner(clusterName, kubeconfigPath string) (Provisioner, error) {
	kindConfig := &v1alpha4.Cluster{
		Kind:       "Cluster",
		APIVersion: "kind.x-k8s.io/v1alpha4",
		Name:       clusterName,
	}

	provisioner, err := kindProvisionerFactory(kindConfig, kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kind provisioner: %w", err)
	}

	return provisioner, nil
}

// createMinimalK3dProvisioner builds a K3d provisioner from just a cluster
// name, for lifecycle actions that need no full ksail config.
func createMinimalK3dProvisioner(clusterName, kubeconfigPath string) Provisioner {
	k3dConfig := &k3dv1alpha5.SimpleConfig{
		Name: clusterName,
	}

	return k3dprovisioner.CreateProvisioner(k3dConfig, "").WithKubeconfig(kubeconfigPath)
}

// createMinimalTalosProvisioner builds a Talos provisioner from just a
// cluster name and provider, for lifecycle actions that need no full ksail
// config.
func createMinimalTalosProvisioner(
	clusterName string,
	kubeconfigPath string,
	providerType v1alpha1.Provider,
) (Provisioner, error) {
	talosConfig := &talosconfigmanager.Configs{Name: clusterName}

	provisioner, err := talosprovisioner.CreateProvisioner(
		talosConfig,
		kubeconfigPath,
		"",
		providerType,
		v1alpha1.OptionsTalos{},
		v1alpha1.OptionsHetzner{},
		v1alpha1.OptionsOmni{},
		false,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos provisioner: %w", err)
	}

	return provisioner, nil
}

// createMinimalVClusterProvisioner builds a vCluster provisioner from just a
// cluster name, for lifecycle actions that need no full ksail config.
func createMinimalVClusterProvisioner(clusterName, kubeconfigPath string) (Provisioner, error) {
	provisioner, err := vclusterprovisioner.CreateProvisioner(clusterName, "", false)
	if err != nil {
		return nil, fmt.Errorf("failed to create VCluster provisioner: %w", err)
	}

	return provisioner.WithKubeconfig(kubeconfigPath), nil
}
