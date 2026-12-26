package diff_test

import (
	"testing"

	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
)

func TestMergeProvisionerDiffKeepsNotices(t *testing.T) {
	t.Parallel()

	main, provisioner := clusterupdate.NewEmptyUpdateResult(), clusterupdate.NewEmptyUpdateResult()
	provisioner.Notices = []string{"the cluster has other nodes"}

	specdiff.MergeProvisionerDiff(main, provisioner)

	assert.Equal(t, provisioner.Notices, main.Notices)
	assert.Zero(t, main.TotalChanges())
}
