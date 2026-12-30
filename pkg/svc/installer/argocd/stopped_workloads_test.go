package argocdinstaller_test

import (
	"context"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	argocdinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/argocd"
	"github.com/stretchr/testify/require"
)

// workloadClient is a Helm client that also knows which workloads of a release run.
type workloadClient struct {
	*helm.MockInterface

	releases []string
}

func (c *workloadClient) StoppedWorkloads(
	_ context.Context, releaseName, namespace string,
) ([]string, error) {
	c.releases = append(c.releases, namespace+"/"+releaseName)

	return []string{"deployment/argocd-server"}, nil
}

// A deleted Argo CD must not read as "no changes" (ksail#9462).
func TestStoppedWorkloadsAsksForTheArgoCDRelease(t *testing.T) {
	t.Parallel()

	client := &workloadClient{MockInterface: helm.NewMockInterface(t)}
	expectArgoRelease(client.MockInterface, map[string]string{"owner": "helm"}, nil)

	stopped, err := argocdinstaller.NewInstaller(client, 5*time.Minute, false, false).
		StoppedWorkloads(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"deployment/argocd-server"}, stopped)
	require.Equal(t, []string{argoNamespace + "/" + argoRelease}, client.releases)
}
