package detector_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
)

var errRunnerRefused = errors.New(`user "system:serviceaccount:ci:runner-500" is refused`)

var (
	// The error client-go returned when a production update was refused over one dropped read.
	errDroppedRead = errors.New(
		"query: failed to query with labels: unexpected error when reading response body. " +
			"Please retry. Original error: stream error: stream ID 89; INTERNAL_ERROR; " +
			"received from peer",
	)
	// What client-go returns when it recognises the same failure as an HTTP/2 stream error.
	errDroppedStream = errors.New(
		"stream error when reading response body, may be caused by closed connection. " +
			"Please retry. Original error: stream error: stream ID 89; INTERNAL_ERROR; " +
			"received from peer",
	)
	// What client-go returns when a proxy answers that its connection to the API server broke.
	errBrokenStream = errors.New(
		`query: failed to query with labels: an error on the server ("stream error: stream ID 12171; ` +
			`PROTOCOL_ERROR; received from peer") has prevented the request from succeeding (get secrets)`,
	)
	// A refusal whose text looks like an HTTP 500 to a check that only reads the message.
	errRefusedRead = fmt.Errorf("query: %w", apierrors.NewForbidden(
		schema.GroupResource{Resource: "secrets"},
		"",
		errRunnerRefused,
	))
)

func TestDetectComponentsRetriesDroppedReleaseList(t *testing.T) {
	t.Parallel()

	helmClient := helm.NewMockInterface(t)
	helmClient.On("ListReleases", mock.Anything).Return(nil, errDroppedRead).Once()
	helmClient.On("ListReleases", mock.Anything).Return([]helm.ReleaseInfo{{
		Name: detector.ReleaseCilium, Namespace: detector.NamespaceCilium, Status: "deployed",
	}}, nil).Once()

	componentDetector := detector.NewComponentDetector(helmClient, fake.NewClientset(), nil).
		WithRetryDelay(time.Millisecond)

	spec, err := componentDetector.DetectComponents(
		t.Context(), v1alpha1.DistributionTalos, v1alpha1.ProviderHetzner,
	)

	require.NoError(t, err)
	assert.Equal(t, v1alpha1.CNICilium, spec.CNI)
}

func TestDetectComponentsRetriesDroppedReleaseLookup(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		lookupErr error
		calls     int
		wantErr   bool
	}{
		"one dropped read":      {lookupErr: errDroppedRead, calls: 1},
		"one dropped stream":    {lookupErr: errDroppedStream, calls: 1},
		"one broken stream":     {lookupErr: errBrokenStream, calls: 1},
		"refused at once":       {lookupErr: errRefusedRead, calls: 1, wantErr: true},
		"every read dropped":    {lookupErr: errDroppedRead, calls: 3, wantErr: true},
		"lasting error at once": {lookupErr: errHelm, calls: 1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			helmClient := helm.NewMockInterface(t)
			// Restricted access: detection falls back to one lookup per release.
			helmClient.On("ListReleases", mock.Anything).Return(nil, errHelm).Once()
			helmClient.On("ReleaseExists", mock.Anything, mock.Anything, mock.Anything).
				Return(false, test.lookupErr).Times(test.calls)

			if !test.wantErr {
				helmClient.On("ReleaseExists", mock.Anything, mock.Anything, mock.Anything).
					Return(false, nil)
			}

			componentDetector := detector.NewComponentDetector(
				helmClient, fake.NewClientset(), nil,
			).WithRetryDelay(time.Millisecond)

			_, err := componentDetector.DetectComponents(
				t.Context(), v1alpha1.DistributionTalos, v1alpha1.ProviderHetzner,
			)
			if test.wantErr {
				require.ErrorIs(t, err, test.lookupErr)

				return
			}

			require.NoError(t, err)
		})
	}
}

// Without its values an autoscaler looks enabled but without node pools, so a dropped read must
// not pass for an answer, whether or not the releases could be listed.
func TestDetectComponentsRetriesDroppedReleaseValues(t *testing.T) {
	t.Parallel()

	for name, listErr := range map[string]error{
		"releases listed":     nil,
		"releases not listed": errHelm,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			helmClient := helm.NewMockInterface(t)
			helmClient.On("ListReleases", mock.Anything).Return([]helm.ReleaseInfo{{
				Name:      detector.ReleaseClusterAutoscaler,
				Namespace: detector.NamespaceClusterAutoscaler,
				Status:    "deployed",
			}}, listErr).Once()

			if listErr != nil {
				helmClient.On(
					"ReleaseExists", mock.Anything,
					detector.ReleaseClusterAutoscaler, detector.NamespaceClusterAutoscaler,
				).Return(true, nil)
				helmClient.On("ReleaseExists", mock.Anything, mock.Anything, mock.Anything).
					Return(false, nil)
			}

			helmClient.On(
				"GetReleaseValues", mock.Anything,
				detector.ReleaseClusterAutoscaler, detector.NamespaceClusterAutoscaler,
			).Return(nil, errDroppedStream).Once()
			helmClient.On(
				"GetReleaseValues", mock.Anything,
				detector.ReleaseClusterAutoscaler, detector.NamespaceClusterAutoscaler,
			).Return(map[string]any{
				"autoscalingGroups": []any{map[string]any{"name": "small"}},
			}, nil).Once()

			spec, err := detector.NewComponentDetector(helmClient, fake.NewClientset(), nil).
				WithRetryDelay(time.Millisecond).
				DetectComponents(
					t.Context(), v1alpha1.DistributionTalos, v1alpha1.ProviderHetzner,
				)

			require.NoError(t, err)
			require.Len(t, spec.Autoscaler.Node.Pools, 1)
			assert.Equal(t, "small", spec.Autoscaler.Node.Pools[0].Name)
		})
	}
}
