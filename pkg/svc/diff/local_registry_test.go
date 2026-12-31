package diff_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The GitOps engine delivers from the registry, so the registry has to be there first.
func TestCheckLocalRegistryComesBeforeTheGitOpsEngine(t *testing.T) {
	t.Parallel()

	engine := specdiff.NewEngine(v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker)
	result := clusterupdate.NewEmptyUpdateResult()
	result.InPlaceChanges = []clusterupdate.Change{{Field: "cluster.gitOpsEngine"}}

	engine.CheckLocalRegistry(true, "localhost:5050", result)

	require.Len(t, result.InPlaceChanges, 2)
	assert.Equal(t, specdiff.LocalRegistryField, result.InPlaceChanges[0].Field)
	assert.Equal(t, "localhost:5050", result.InPlaceChanges[0].NewValue)
	assert.Equal(t, "cluster.gitOpsEngine", result.InPlaceChanges[1].Field)
	assert.Equal(t, 2, result.TotalChanges())
}

func TestCheckLocalRegistryIsQuietWhenItExists(t *testing.T) {
	t.Parallel()

	engine := specdiff.NewEngine(v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker)
	result := clusterupdate.NewEmptyUpdateResult()

	engine.CheckLocalRegistry(false, "localhost:5050", result)

	assert.Zero(t, result.TotalChanges())
}
