package detector_test

import (
	"errors"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"
)

// The error client-go returned when a production update was refused over one dropped read.
var errDroppedRead = errors.New(
	"query: failed to query with labels: unexpected error when reading response body. " +
		"Please retry. Original error: stream error: stream ID 89; INTERNAL_ERROR; " +
		"received from peer",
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
