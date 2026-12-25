package helm_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmv4action "helm.sh/helm/v4/pkg/action"
	helmv4cli "helm.sh/helm/v4/pkg/cli"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	"helm.sh/helm/v4/pkg/release"
	"helm.sh/helm/v4/pkg/release/common"
	v1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
)

// errDroppedResponse has the text from the production deploy in #9002.
var errDroppedResponse = errors.New("query: failed to query with labels: unexpected error when " +
	"reading response body. Please retry. Original error: stream error: stream ID 11; " +
	"INTERNAL_ERROR; received from peer")

// errBrokenStream has the text from a dry run right after a cluster creation.
var errBrokenStream = errors.New(
	`query: failed to query with labels: an error on the server ("stream error: stream ID 12171; ` +
		`PROTOCOL_ERROR; received from peer") has prevented the request from succeeding (get secrets)`,
)

var errAccessDenied = errors.New("secrets is forbidden")

// failingDriver fails the first failures calls with err, then answers from memory.
type failingDriver struct {
	*driver.Memory

	err      error
	failures int
	calls    int
}

func (d *failingDriver) Get(key string) (release.Releaser, error) {
	err := d.fail()
	if err != nil {
		return nil, err
	}

	return d.Memory.Get(key) //nolint:wrapcheck // test double
}

func (d *failingDriver) List(
	filter func(release.Releaser) bool,
) ([]release.Releaser, error) {
	err := d.fail()
	if err != nil {
		return nil, err
	}

	return d.Memory.List(filter) //nolint:wrapcheck // test double
}

func (d *failingDriver) Query(labels map[string]string) ([]release.Releaser, error) {
	err := d.fail()
	if err != nil {
		return nil, err
	}

	return d.Memory.Query(labels) //nolint:wrapcheck // test double
}

func (d *failingDriver) Create(key string, rls release.Releaser) error {
	err := d.fail()
	if err != nil {
		return err
	}

	return d.Memory.Create(key, rls) //nolint:wrapcheck // test double
}

func (d *failingDriver) fail() error {
	d.calls++
	if d.calls <= d.failures {
		return d.err
	}

	return nil
}

func newFailingDriver(t *testing.T, err error, failures int) *failingDriver {
	t.Helper()

	memory := driver.NewMemory()
	require.NoError(t, storage.Init(memory).Create(&v1.Release{
		Name:      "cluster-autoscaler",
		Namespace: "default",
		Version:   1,
		Info:      &v1.Info{Status: common.StatusDeployed},
	}))

	return &failingDriver{Memory: memory, err: err, failures: failures}
}

func TestReleaseReads_RetryOnlyDroppedResponses(t *testing.T) {
	t.Parallel()

	const key = "sh.helm.release.v1.cluster-autoscaler.v1"

	labels := map[string]string{"name": "cluster-autoscaler", "owner": "helm"}
	reads := map[string]func(driver.Driver) ([]release.Releaser, error){
		"get": func(d driver.Driver) ([]release.Releaser, error) {
			found, err := d.Get(key)

			return []release.Releaser{
				found,
			}, err //nolint:wrapcheck // the test asserts on the identity
		},
		"list": func(d driver.Driver) ([]release.Releaser, error) {
			return d.List(func(release.Releaser) bool { return true })
		},
		"query": func(d driver.Driver) ([]release.Releaser, error) {
			return d.Query(labels)
		},
	}
	outcomes := map[string]struct {
		err       error
		failures  int
		wantCalls int
		wantErr   error
	}{
		"broken once":      {errBrokenStream, 1, 2, nil},
		"dropped once":     {errDroppedResponse, 1, 2, nil},
		"dropped for good": {errDroppedResponse, 100, 3, errDroppedResponse},
		"another failure":  {errAccessDenied, 1, 1, errAccessDenied},
	}

	for readName, read := range reads {
		for outcomeName, outcome := range outcomes {
			t.Run(readName+" "+outcomeName, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					failing := newFailingDriver(t, outcome.err, outcome.failures)

					found, err := read(helm.NewRetryingReleaseReads(failing))

					require.ErrorIs(t, err, outcome.wantErr)
					assert.Equal(t, outcome.wantCalls, failing.calls)

					if outcome.wantErr == nil {
						require.Len(t, found, 1)

						rls, ok := found[0].(*v1.Release)
						require.True(t, ok)
						assert.Equal(t, "cluster-autoscaler", rls.Name)
					}
				})
			})
		}
	}
}

func TestReleaseReads_NeverRepeatAWrite(t *testing.T) {
	t.Parallel()

	failing := newFailingDriver(t, errDroppedResponse, 1)

	err := helm.NewRetryingReleaseReads(failing).Create("key", &v1.Release{Name: "other"})

	require.ErrorIs(t, err, errDroppedResponse)
	assert.Equal(t, 1, failing.calls, "nobody knows whether the dropped write was stored")
}

func TestInstallOrUpgradeChart_InstallsOnlyWhenTheReleaseIsNotFound(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		releaseName string
		err         error
		wantStopped bool
		wantCalls   int
	}{
		"failed lookup stops":      {"cluster-autoscaler", errAccessDenied, true, 1},
		"missing release installs": {"not-installed", nil, false, 1},
		"found release upgrades":   {"cluster-autoscaler", nil, false, 2},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			failures := 0
			if testCase.err != nil {
				failures = 100
			}

			cfg := helmv4action.NewConfiguration()
			cfg.KubeClient = &kubefake.PrintingKubeClient{Out: io.Discard}
			failing := newFailingDriver(t, testCase.err, failures)
			cfg.Releases = storage.Init(failing)

			_, err := helm.NewClientFromParts(cfg, helmv4cli.New()).InstallOrUpgradeChart(
				t.Context(),
				&helm.ChartSpec{
					ReleaseName: testCase.releaseName,
					ChartName:   filepath.Join(t.TempDir(), "no-such-chart"),
				},
			)

			require.Error(t, err)
			// Only an upgrade reads the release again, for its last apply method.
			assert.Equal(t, testCase.wantCalls, failing.calls)

			if testCase.wantStopped {
				require.ErrorIs(t, err, errAccessDenied)
				require.ErrorContains(t, err, `look up release "cluster-autoscaler"`)

				return
			}

			// Reaching the missing chart proves that the lookup let the operation go on.
			require.ErrorContains(t, err, "no-such-chart")
		})
	}
}

// TestClientReleaseReads_SurviveADroppedResponse breaks a real response, so it also checks
// that the retry recognizes the text client-go reports.
func TestClientReleaseReads_SurviveADroppedResponse(t *testing.T) {
	t.Setenv("HELM_DRIVER", "")

	stored, err := json.Marshal(&v1.Release{
		Name:        "cluster-autoscaler",
		Namespace:   "default",
		Version:     1,
		Info:        &v1.Info{Status: common.StatusDeployed},
		ApplyMethod: "ssa",
	})
	require.NoError(t, err)

	body, err := json.Marshal(&corev1.SecretList{
		Kind: "SecretList", APIVersion: "v1",
		Items: []corev1.Secret{{
			Name: "sh.helm.release.v1.cluster-autoscaler.v1",
			Data: map[string][]byte{
				"release": []byte(base64.StdEncoding.EncodeToString(stored)),
			},
		}},
	})
	require.NoError(t, err)

	var lists atomic.Int32

	kubeconfigPath := newTestHelmKubeconfigWithHandler(t, func(
		resp http.ResponseWriter, req *http.Request,
	) {
		if req.URL.Path != "/api/v1/namespaces/default/secrets" {
			http.NotFound(resp, req)

			return
		}

		resp.Header().Set("Content-Type", "application/json")

		if lists.Add(1) == 1 {
			// Promise more than is sent; the server then closes the connection.
			resp.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
		}

		_, _ = resp.Write(body)
	})

	client, err := helm.NewClient(kubeconfigPath, "fake")
	require.NoError(t, err)

	method, err := client.LastReleaseApplyMethod("cluster-autoscaler")

	require.NoError(t, err)
	assert.Equal(t, "ssa", method)
	assert.Equal(t, int32(2), lists.Load(), "the dropped read is repeated once")
}
