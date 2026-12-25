package hetzner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	hetzner "github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/hetzner"
	hetznerprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

const (
	routesRelease = "hcloud-cloud-controller-manager"
	routesValues  = "networking:\n  enabled: true"
)

var errReadRelease = errors.New("read release")

// newRoutesInstaller returns a cloud controller installer that talks to a fake API server, and a
// function that returns the network the installer wrote to the shared secret.
func newRoutesInstaller(
	t *testing.T,
	client helm.Interface,
	name string,
) (*hetzner.Installer, func() string) {
	t.Helper()

	written := make(chan string, 1)
	server := newSecretServer(t, written)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "`+server.URL+`"}}]
contexts: [{name: test, context: {cluster: c, user: u}}]
users: [{name: u, user: {}}]
current-context: test
`), 0o600))

	installer := hetzner.NewInstaller(client, kubeconfig, "test", time.Minute, hetzner.ChartConfig{
		Name:        name,
		ReleaseName: routesRelease,
		ChartName:   "hcloud/" + routesRelease,
		Version:     "1.0.0",
		ValuesYaml:  routesValues,
		SecretData:  hetzner.BuildNetworkSecretData(testNetworkName),
	})

	return installer, func() string {
		select {
		case network := <-written:
			return network
		default:
			return ""
		}
	}
}

// newSecretServer has no shared secret yet, and reports the network of the one it is given.
func newSecretServer(t *testing.T, written chan<- string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			if request.Method != http.MethodPost {
				writer.WriteHeader(http.StatusNotFound)
				_, _ = writer.Write([]byte(
					`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`,
				))

				return
			}

			// The client sends protobuf, which only the Kubernetes codec reads.
			body, _ := io.ReadAll(request.Body)
			secret := &corev1.Secret{}

			_, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, secret)
			if err != nil {
				writer.WriteHeader(http.StatusBadRequest)

				return
			}

			written <- string(secret.Data["network"])

			secret.APIVersion, secret.Kind = "v1", "Secret"

			writer.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(writer).Encode(secret)
		},
	))
	t.Cleanup(server.Close)

	return server
}

func deployedValues(routes any) map[string]any {
	values := map[string]any{"networking": map[string]any{"enabled": true}}
	if routes != nil {
		values["env"] = map[string]any{
			"HCLOUD_NETWORK_ROUTES_ENABLED": map[string]any{"value": routes},
		}
	}

	return values
}

func expectRelease(client *helm.MockInterface, labels map[string]string, values map[string]any) {
	client.EXPECT().ReleaseExists(mock.Anything, routesRelease, hetzner.Namespace).
		Return(true, nil).Maybe()
	client.EXPECT().GetReleaseStorageLabels(mock.Anything, routesRelease, hetzner.Namespace).
		Return(labels, nil).Maybe()

	if values != nil {
		client.EXPECT().GetReleaseValues(mock.Anything, routesRelease, hetzner.Namespace).
			Return(values, nil).Maybe()
	}
}

// installedValues runs Install and returns the values Helm would store.
func installedValues(
	t *testing.T,
	client *helm.MockInterface,
	installer *hetzner.Installer,
) map[string]any {
	t.Helper()

	var installed *helm.ChartSpec

	client.EXPECT().AddRepository(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().InstallOrUpgradeChart(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, spec *helm.ChartSpec) (*helm.ReleaseInfo, error) {
			installed = spec

			return &helm.ReleaseInfo{}, nil
		})

	require.NoError(t, installer.Install(t.Context()))
	require.NotNil(t, installed)

	values, err := helm.UserSuppliedValues(installed)
	require.NoError(t, err)

	return values
}

// An update of a cluster created from archived assets sees the routes setting as its own, so it
// neither reinstalls the cloud controller nor contacts the public chart repository (#8991).
func TestUpdateDoesNotReinstallAControllerWithoutRoutes(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")
	expectRelease(client, nil, deployedValues("false"))

	drifted, err := installer.ValuesDrifted(t.Context())
	require.NoError(t, err)
	assert.False(t, drifted)
}

// Another changed value is still drift.
func TestUpdateStillSeesOtherChangesWithoutRoutes(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")
	deployed := deployedValues("false")
	deployed["replicaCount"] = float64(2)
	expectRelease(client, nil, deployed)

	drifted, err := installer.ValuesDrifted(t.Context())
	require.NoError(t, err)
	assert.True(t, drifted)
}

// Only the exact value KSail writes for archived assets is kept.
func TestUpdateKeepsReportingOtherRouteSettings(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")
	expectRelease(client, nil, deployedValues("true"))

	drifted, err := installer.ValuesDrifted(t.Context())
	require.NoError(t, err)
	assert.True(t, drifted)
}

//nolint:paralleltest // t.Setenv rules out parallel subtests.
func TestInstallKeepsTheRouteSettingOfTheCluster(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	for name, test := range map[string]struct {
		component string
		deployed  map[string]any
		want      map[string]any
	}{
		"created with routes off": {"hcloud-ccm", deployedValues("false"), deployedValues("false")},
		"created the normal way":  {"hcloud-ccm", deployedValues(nil), deployedValues(nil)},
		"another component":       {"hetzner-csi", deployedValues("false"), deployedValues(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			client := helm.NewMockInterface(t)
			installer, network := newRoutesInstaller(t, client, test.component)
			expectRelease(client, nil, test.deployed)

			assert.Equal(t, test.want, installedValues(t, client, installer))
			assert.Equal(t, testNetworkName, network())
		})
	}
}

// Helm upgrades a release whose last upgrade failed, although ReleaseExists calls it missing.
func TestInstallKeepsTheRouteSettingAfterAFailedUpgrade(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")

	client.EXPECT().ReleaseExists(mock.Anything, routesRelease, hetzner.Namespace).
		Return(false, nil).Maybe()
	client.EXPECT().GetReleaseStorageLabels(mock.Anything, routesRelease, hetzner.Namespace).
		Return(map[string]string{"status": "failed"}, nil)
	client.EXPECT().GetReleaseValues(mock.Anything, routesRelease, hetzner.Namespace).
		Return(deployedValues("false"), nil).Maybe()

	assert.Equal(t, deployedValues("false"), installedValues(t, client, installer))
}

func TestInstallOnANewClusterUsesTheNormalRouteSetting(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")

	client.EXPECT().ReleaseExists(mock.Anything, routesRelease, hetzner.Namespace).
		Return(false, nil).Maybe()
	client.EXPECT().GetReleaseStorageLabels(mock.Anything, routesRelease, hetzner.Namespace).
		Return(nil, helm.ErrNoReleaseStorage).Maybe()

	assert.Equal(t, deployedValues(nil), installedValues(t, client, installer))
}

// Without the deployed setting KSail cannot know whether routes must stay off, so it stops before
// it changes anything.
func TestInstallStopsWhenItCannotReadTheRouteSetting(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	client := helm.NewMockInterface(t)
	installer, network := newRoutesInstaller(t, client, "hcloud-ccm")
	expectRelease(client, nil, nil)
	client.EXPECT().GetReleaseValues(mock.Anything, routesRelease, hetzner.Namespace).
		Return(nil, errReadRelease)

	require.ErrorIs(t, installer.Install(t.Context()), errReadRelease)
	assert.Empty(t, network(), "the shared secret must be untouched")
}

// A release that GitOps manages keeps its own values, so KSail does not read them.
func TestInstallLeavesAGitOpsManagedControllerAlone(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	client := helm.NewMockInterface(t)
	installer, _ := newRoutesInstaller(t, client, "hcloud-ccm")
	expectRelease(client, map[string]string{"helm.toolkit.fluxcd.io/name": routesRelease}, nil)

	require.NoError(t, installer.Install(t.Context()))
}

// Install must write the approved network ID, not only compute it.
func TestInstallWritesThePreparedNetworkID(t *testing.T) {
	t.Setenv(hetzner.TokenEnvVar, "test-token")

	prepared, err := hetznerprovider.WithBootstrapResources(
		t.Context(),
		hetznerprovider.BootstrapResources{
			Schema: 1, NetworkID: 12344, ImageID: 15780, Gateway: "10.77.0.5",
		},
	)
	require.NoError(t, err)

	client := helm.NewMockInterface(t)
	installer, network := newRoutesInstaller(t, client, "hetzner-csi")
	expectRelease(client, map[string]string{"helm.toolkit.fluxcd.io/name": routesRelease}, nil)

	require.NoError(t, installer.Install(prepared))
	assert.Equal(t, "12344", network())
}
