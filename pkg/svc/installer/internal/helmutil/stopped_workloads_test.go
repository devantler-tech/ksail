package helmutil_test

import (
	"context"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/helmutil"
	"github.com/stretchr/testify/require"
)

// workloadClient is a Helm client that also knows which workloads of a release run.
type workloadClient struct {
	*helm.MockInterface

	stopped []string
	err     error
}

func (c *workloadClient) StoppedWorkloads(
	_ context.Context, releaseName, namespace string,
) ([]string, error) {
	if releaseName != driftRelease || namespace != driftNamespace {
		return nil, errValuesProbe
	}

	return c.stopped, c.err
}

func stoppedBase(client helm.Interface) *helmutil.Base {
	spec := driftSpec()
	spec.ReleaseName, spec.Namespace = driftRelease, driftNamespace

	return helmutil.NewBase("drift-component", client, time.Minute, nil, spec)
}

func TestBaseStoppedWorkloads(t *testing.T) {
	t.Parallel()

	stopped := []string{"deployment/server"}

	for name, test := range map[string]struct {
		labels map[string]string
		err    error
		want   []string
	}{
		"KSail's own release": {labels: map[string]string{"owner": "helm"}, want: stopped},
		"a release that Flux manages": {
			labels: map[string]string{"helm.toolkit.fluxcd.io/name": "server"},
		},
		"the workloads cannot be read": {
			labels: map[string]string{"owner": "helm"}, err: errValuesProbe,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &workloadClient{
				MockInterface: helm.NewMockInterface(t), stopped: stopped, err: test.err,
			}
			expectRelease(client.MockInterface, test.labels)

			got, err := stoppedBase(client).StoppedWorkloads(t.Context())
			require.ErrorIs(t, err, test.err)
			require.Equal(t, test.want, got)
		})
	}
}
