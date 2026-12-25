package localregistry_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingService keeps the options of the last registry it was asked to create.
type recordingService struct {
	registry.Service

	created registry.CreateOptions
}

func (s *recordingService) Create(
	_ context.Context,
	opts registry.CreateOptions,
) (v1alpha1.OCIRegistry, error) {
	s.created = opts

	return v1alpha1.NewOCIRegistry(), nil
}

func (s *recordingService) Start(
	context.Context,
	registry.StartOptions,
) (v1alpha1.OCIRegistry, error) {
	return v1alpha1.NewOCIRegistry(), nil
}

// provisionedVolume runs the create stage in dir and returns the volume of the local registry.
func provisionedVolume(t *testing.T, dir string) string {
	t.Helper()
	t.Chdir(dir)

	manager := configmanager.NewConfigManager(io.Discard, "")
	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	service := &recordingService{}
	err = localregistry.ExecuteStage(
		newTestCmd(),
		localregistry.NewContextFromConfigManager(manager),
		stubLifecycleDeps(),
		localregistry.StageProvision,
		localregistry.NewDependencies(
			localregistry.WithServiceFactory(func(registry.Config) (registry.Service, error) {
				return service, nil
			}),
			localregistry.WithDockerInvoker(
				func(_ *cobra.Command, run func(dockerclient.Client) error) error { return run(nil) },
			),
		),
	)
	require.NoError(t, err)

	return service.created.VolumeName
}

// newRegistryProject writes a project that uses the default cluster name.
func newRegistryProject(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(`apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
    localRegistry:
      registry: localhost:5050
`), 0o600),
	)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kind.yaml"), []byte(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: local
`), 0o600))

	return dir
}

// A new cluster must never start with what another project pushed, also when both projects use the
// same cluster name. The same project gets its own images back.
//
//nolint:paralleltest // Uses t.Chdir.
func TestProvisionKeepsProjectsWithTheSameNamesApart(t *testing.T) {
	first, second := newRegistryProject(t), newRegistryProject(t)

	volume := provisionedVolume(t, first)

	assert.NotEqual(t, registry.LocalRegistryBaseName, volume, "the old volume is shared")
	assert.NotEqual(t, volume, provisionedVolume(t, second))
	assert.Equal(t, volume, provisionedVolume(t, first))
}
