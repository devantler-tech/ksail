package image_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/image"
	"github.com/stretchr/testify/assert"
)

func TestHostsDirIsWhereTheNodeKeepsItsMirrors(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/etc/containerd/certs.d",
		image.GetHostsDirForTest(v1alpha1.DistributionVanilla))
	assert.Equal(t, "/var/lib/rancher/k3s/agent/etc/containerd/certs.d",
		image.GetHostsDirForTest(v1alpha1.DistributionK3s))
}
