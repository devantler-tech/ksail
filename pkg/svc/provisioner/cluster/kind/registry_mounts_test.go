package kindprovisioner_test

import (
	"testing"

	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// TestRegistryMountsKeepKSailAway checks that KSail does not write into a registry folder that the
// user mounted, whether that is one file, one registry or all of them.
func TestRegistryMountsKeepKSailAway(t *testing.T) {
	t.Parallel()

	specs := []registry.MirrorSpec{
		{Host: "docker.io", Remote: "https://registry-1.docker.io"},
		{Host: "ghcr.io", Remote: "https://ghcr.io"},
	}

	for mounted, expected := range map[string][]string{
		"/data":                             {"docker.io", "ghcr.io"},
		"/etc/containerd/certs.d/docker.io": {"ghcr.io"},
		"/etc/containerd/certs.d/docker.io/hosts.toml": {"ghcr.io"},
		"/etc/containerd/certs.d":                      {},
		"/etc/containerd/certs.d/":                     {},
	} {
		config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{
			{Role: v1alpha4.ControlPlaneRole},
			{Role: v1alpha4.WorkerRole, ExtraMounts: []v1alpha4.Mount{{ContainerPath: mounted}}},
		}}
		assert.Equal(t, expected, kindprovisioner.HostsToConfigureForTest(config, specs), mounted)
	}
}
