package talosprovisioner

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (trip roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return trip(request)
}

func TestControlPlaneRemovalBoundsUnansweredNodeDeletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		clientset, err := kubernetes.NewForConfig(&rest.Config{
			Host: "https://api.example",
			Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-request.Context().Done():
					return nil, request.Context().Err()
				case <-time.After(time.Hour):
					return nil, http.ErrHandlerTimeout
				}
			}),
		})
		require.NoError(t, err)

		removal := &controlPlaneRemoval{
			clientset: clientset,
			state: controlPlaneRemovalState{
				target: replacementTarget{ServerName: "fixture-control-plane-1", NodeUID: "node-1"},
			},
		}
		started := time.Now()

		err = removal.deleteNative(t.Context())
		require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
		require.LessOrEqual(t, time.Since(started), 2*time.Minute)
	})
}

func TestDiffConfigShowsUnfinishedControlPlaneRemoval(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		record string
		want   bool
	}{
		"unfinished":      {record: removalRecordName("fixture", 1), want: true},
		"completed":       {record: removalCompletedName("fixture", 1)},
		"another cluster": {record: removalRecordName("other", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newRemovalFixture(t)
			output := new(bytes.Buffer)
			fixture.provisioner.logWriter = output

			parent := filepath.Dir(fixture.provisioner.options.KubeconfigPath)
			require.NoError(
				t,
				os.WriteFile(
					filepath.Join(parent, test.record),
					[]byte("{}"),
					removalRecordPermissions,
				),
			)

			spec := &v1alpha1.ClusterSpec{ControlPlanes: 3}

			_, err := fixture.provisioner.DiffConfig(t.Context(), "fixture", spec, spec)
			require.NoError(t, err)

			if test.want {
				require.Contains(t, output.String(), "needs recovery review")
			} else {
				require.NotContains(t, output.String(), "needs recovery review")
			}
		})
	}
}
