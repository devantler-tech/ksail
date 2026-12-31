package localpathstorageinstaller_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	localpathstorageinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/localpathstorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newManifestServer serves the checked-in local-path-storage fixture and reports how
// many times it was called, so a test can prove the installer fetched from here and
// not from the upstream host.
func newManifestServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	manifest, err := os.ReadFile(filepath.Join("testdata", "local-path-storage.yaml"))
	require.NoError(t, err, "fixture manifest must be readable")

	var hits atomic.Int64

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			hits.Add(1)

			writer.Header().Set("Content-Type", "text/plain")
			_, _ = writer.Write(manifest)
		}),
	)
	t.Cleanup(server.Close)

	return server, &hits
}

// newFixtureInstallerWithTimeout returns an installer for distribution that reads its
// manifest from a local test server rather than the network.
func newFixtureInstallerWithTimeout(
	t *testing.T,
	distribution v1alpha1.Distribution,
	timeout time.Duration,
) (*localpathstorageinstaller.Installer, *atomic.Int64) {
	t.Helper()

	server, hits := newManifestServer(t)

	installer := localpathstorageinstaller.NewInstaller(
		"/path/to/kubeconfig",
		"test-context",
		timeout,
		distribution,
	)
	localpathstorageinstaller.SetManifestServerForTest(
		installer,
		server.URL,
		server.Client().Transport,
	)

	return installer, hits
}

// newFixtureInstaller returns an installer for distribution that reads its manifest
// from a local test server rather than the network.
func newFixtureInstaller(
	t *testing.T,
	distribution v1alpha1.Distribution,
) (*localpathstorageinstaller.Installer, *atomic.Int64) {
	t.Helper()

	return newFixtureInstallerWithTimeout(t, distribution, 30*time.Second)
}

func TestInstaller_Images_ServesManifestFromFixture(t *testing.T) {
	t.Parallel()

	installer, hits := newFixtureInstaller(t, v1alpha1.DistributionVanilla)

	images, err := installer.Images(context.Background())

	require.NoError(t, err)
	assert.Equal(
		t,
		int64(1),
		hits.Load(),
		"manifest must come from the test server, not the network",
	)
	assert.Contains(t, images, "docker.io/rancher/local-path-provisioner:v0.0.37")
	assert.Contains(t, images, "docker.io/library/busybox:latest")
}

// newFailingManifestServer answers the first requests with status and serves the fixture after that.
func newFailingManifestServer(
	t *testing.T,
	status int,
	failures int64,
) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	manifest, err := os.ReadFile(filepath.Join("testdata", "local-path-storage.yaml"))
	require.NoError(t, err)

	var requests atomic.Int64

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) <= failures {
				writer.WriteHeader(status)

				return
			}

			_, _ = writer.Write(manifest)
		}),
	)
	t.Cleanup(server.Close)

	return server, &requests
}

// A temporary server error is tried again. A permanent one, such as a missing file, is not.
func TestInstaller_Images_RetriesOnlyTemporaryErrors(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name         string
		status       int
		failures     int64
		wantRequests int64
		wantError    bool
	}{
		{"recovers", http.StatusServiceUnavailable, 2, 3, false},
		{"keeps failing", http.StatusServiceUnavailable, 100, 6, true},
		{"missing file", http.StatusNotFound, 100, 1, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server, requests := newFailingManifestServer(t, testCase.status, testCase.failures)

			installer := localpathstorageinstaller.NewInstaller(
				"/path/to/kubeconfig",
				"test-context",
				30*time.Second,
				v1alpha1.DistributionVanilla,
			)
			localpathstorageinstaller.SetManifestServerForTest(
				installer,
				server.URL,
				server.Client().Transport,
			)

			images, err := installer.Images(context.Background())

			assert.Equal(t, testCase.wantRequests, requests.Load())

			if testCase.wantError {
				require.ErrorIs(t, err, localpathstorageinstaller.ErrManifestFetchFailed)
				assert.Empty(t, images)

				return
			}

			require.NoError(t, err)
			assert.NotEmpty(t, images)
		})
	}
}

// Installing tries again like listing the images does. Without a cluster, it then fails at kubectl.
func TestInstaller_Install_RetriesOnlyTemporaryErrors(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		status       int
		failures     int64
		wantRequests int64
		wantError    string
	}{
		{"recovers", http.StatusServiceUnavailable, 2, 3, "kubectl apply failed"},
		{"keeps failing", http.StatusServiceUnavailable, 100, 6, "failed to fetch manifest: status 503"},
		{"missing file", http.StatusNotFound, 100, 1, "failed to fetch manifest: status 404"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			temporary := t.TempDir()
			t.Setenv("TMPDIR", temporary)

			server, requests := newFailingManifestServer(t, testCase.status, testCase.failures)

			installer := localpathstorageinstaller.NewInstaller(
				filepath.Join(temporary, "no-kubeconfig"),
				"test-context",
				30*time.Second,
				v1alpha1.DistributionVanilla,
			)
			localpathstorageinstaller.SetManifestServerForTest(
				installer,
				server.URL,
				server.Client().Transport,
			)

			err := installer.Install(t.Context())

			require.ErrorContains(t, err, testCase.wantError)
			assert.Equal(t, testCase.wantRequests, requests.Load())

			left, err := os.ReadDir(temporary)
			require.NoError(t, err)
			assert.Empty(t, left, "the downloaded manifest must be removed")
		})
	}
}

func TestInstaller_ManifestURLDefaultsToUpstream(t *testing.T) {
	t.Parallel()

	installer := localpathstorageinstaller.NewInstaller(
		"/path/to/kubeconfig",
		"test-context",
		30*time.Second,
		v1alpha1.DistributionVanilla,
	)

	version := localpathstorageinstaller.LocalPathProvisionerVersionForTest()
	require.NotEmpty(t, version, "the Dockerfile pin must resolve to a version")

	assert.Equal(
		t,
		"https://raw.githubusercontent.com/rancher/local-path-provisioner/"+
			version+"/deploy/local-path-storage.yaml",
		localpathstorageinstaller.ManifestURLForTest(installer),
		"the production default must track the version pinned in the embedded Dockerfile",
	)
}

// countingTransport records how many requests went through it.
type countingTransport struct {
	next  http.RoundTripper
	calls atomic.Int64
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)

	return c.next.RoundTrip(req) //nolint:wrapcheck // test double passes the error through.
}

func TestInstaller_Images_UsesInjectedTransport(t *testing.T) {
	t.Parallel()

	server, _ := newManifestServer(t)
	transport := &countingTransport{next: server.Client().Transport}

	installer := localpathstorageinstaller.NewInstaller(
		"/path/to/kubeconfig",
		"test-context",
		30*time.Second,
		v1alpha1.DistributionVanilla,
	)
	localpathstorageinstaller.SetManifestServerForTest(installer, server.URL, transport)

	_, err := installer.Images(context.Background())

	require.NoError(t, err)
	assert.Equal(
		t,
		int64(1),
		transport.calls.Load(),
		"the manifest request must use the injected transport, not http.DefaultTransport",
	)
}

// silentTransport accepts a request and never answers it.
type silentTransport struct {
	calls atomic.Int64
}

func (s *silentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls.Add(1)
	<-req.Context().Done()

	return nil, req.Context().Err() //nolint:wrapcheck // test double passes the error through.
}

// Listing images sets no deadline, so each try needs its own.
func TestInstaller_Images_GivesUpOnASilentServer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		transport := &silentTransport{}
		installer := localpathstorageinstaller.NewInstaller(
			"/path/to/kubeconfig",
			"test-context",
			0,
			v1alpha1.DistributionVanilla,
		)
		localpathstorageinstaller.SetManifestServerForTest(
			installer,
			"http://manifest.invalid",
			transport,
		)

		start := time.Now()
		_, err := installer.Images(t.Context())

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int64(6), transport.calls.Load())
		assert.Less(t, time.Since(start), 4*time.Minute)
	})
}

// unreachableTransport fails the first requests the way a machine without a network does.
type unreachableTransport struct {
	next     http.RoundTripper
	failures int64
	calls    atomic.Int64
}

func (u *unreachableTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if u.calls.Add(1) <= u.failures {
		return nil, syscall.ENETUNREACH
	}

	return u.next.RoundTrip(req) //nolint:wrapcheck // test double passes the error through.
}

func TestInstaller_Images_RetriesWhenTheNetworkIsUnreachable(t *testing.T) {
	t.Parallel()

	server, _ := newManifestServer(t)
	transport := &unreachableTransport{next: server.Client().Transport, failures: 2}

	installer := localpathstorageinstaller.NewInstaller(
		"/path/to/kubeconfig",
		"test-context",
		30*time.Second,
		v1alpha1.DistributionVanilla,
	)
	localpathstorageinstaller.SetManifestServerForTest(installer, server.URL, transport)

	images, err := installer.Images(t.Context())

	require.NoError(t, err)
	assert.NotEmpty(t, images)
	assert.Equal(t, int64(3), transport.calls.Load())
}

// outageTransport answers 503 until the outage is over.
type outageTransport struct {
	end time.Time
}

func (o *outageTransport) RoundTrip(*http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()

	if time.Now().Before(o.end) {
		recorder.WriteHeader(http.StatusServiceUnavailable)
	} else {
		_, _ = recorder.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n  name: p\nspec:\n" +
			"  containers:\n    - name: c\n      image: example.com/c:1\n")
	}

	return recorder.Result(), nil
}

// GitHub sometimes answers 503 for most of a minute. That must not end a cluster creation.
func TestInstaller_Images_OutlastsAShortOutage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		installer := localpathstorageinstaller.NewInstaller(
			"/path/to/kubeconfig",
			"test-context",
			0,
			v1alpha1.DistributionVanilla,
		)
		localpathstorageinstaller.SetManifestTransportForTest(
			installer, &outageTransport{end: time.Now().Add(time.Minute)},
		)

		images, err := installer.Images(t.Context())

		require.NoError(t, err)
		assert.NotEmpty(t, images)
	})
}
