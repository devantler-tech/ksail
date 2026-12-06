package vclusterprovisioner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmaction "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func TestDeleteUsesConfiguredHostWhenAmbientContextPointsElsewhere(t *testing.T) {
	var ambientCalls atomic.Int32

	ambientHost := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			ambientCalls.Add(1)
			http.Error(writer, "wrong host", http.StatusBadRequest)
		}),
	)
	t.Cleanup(ambientHost.Close)

	path, contents := readinessHostKubeconfig(t)
	setNestedTestHost(t, path, contents, ambientHost.URL)
	t.Setenv("KUBECONFIG", path)

	selectedHost, hostLists := emptyNestedVClusterHost(t)
	host := fake.NewClientset()
	provider, err := kubernetesprovider.NewProvider(host, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	provisioner := &KubernetesProvisioner{
		clusterName:    "fixture",
		hostContext:    "host",
		kubeconfigPath: path,
		hostClientset:  host,
		k8sProvider:    provider,
		restConfig:     &rest.Config{Host: selectedHost.URL},
	}

	require.NoError(t, provisioner.Delete(t.Context(), "fixture"))
	assert.GreaterOrEqual(t, hostLists.Load(), int32(2))
	assert.Zero(t, ambientCalls.Load())
}

func setNestedTestHost(t *testing.T, path string, contents []byte, host string) {
	t.Helper()

	config, err := clientcmd.Load(contents)
	require.NoError(t, err)

	config.Clusters["host"].Server = host
	require.NoError(t, clientcmd.WriteToFile(*config, path))
}

func emptyNestedVClusterHost(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var hostLists atomic.Int32

	selectedHost := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			var kind string

			switch request.URL.Path {
			case "/apis/apps/v1/namespaces/vcluster-fixture/statefulsets":
				kind = "StatefulSetList"
			case "/apis/apps/v1/namespaces/vcluster-fixture/deployments":
				kind = "DeploymentList"
			default:
				t.Errorf(
					"unexpected request to selected host: %s %s",
					request.Method,
					request.URL.Path,
				)
				http.Error(writer, "unexpected API request", http.StatusBadRequest)

				return
			}

			hostLists.Add(1)

			_, _ = fmt.Fprintf(writer, `{"apiVersion":"apps/v1","kind":%q,"items":[]}`, kind)
		}),
	)
	t.Cleanup(selectedHost.Close)

	return selectedHost, &hostLists
}

func TestNestedHelmUninstallDeletesReleaseFromConfiguredHost(t *testing.T) {
	const (
		name        = "fixture"
		namespace   = "vcluster-fixture"
		releaseKey  = "sh.helm.release.v1.fixture.v1"
		secretsPath = "/api/v1/namespaces/" + namespace + "/secrets"
	)

	t.Setenv("HELM_DRIVER", "secret")

	records := storedNestedHelmRelease(t, name, namespace, releaseKey)
	record := records.Items[0]

	var deletions atomic.Int32

	host := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			encoder := json.NewEncoder(writer)

			switch request.Method + " " + request.URL.Path {
			case "GET /version":
				_, _ = fmt.Fprint(writer, `{"gitVersion":"v1.35.0"}`)
			case "GET " + secretsPath:
				_ = encoder.Encode(records)
			case "GET " + secretsPath + "/" + releaseKey, "PUT " + secretsPath + "/" + releaseKey:
				_ = encoder.Encode(record)
			case "DELETE " + secretsPath + "/" + releaseKey:
				deletions.Add(1)

				_, _ = fmt.Fprint(writer, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
			default:
				t.Errorf(
					"unexpected Helm request to configured host: %s %s",
					request.Method,
					request.URL.Path,
				)
				http.Error(writer, "unexpected Helm request", http.StatusBadRequest)
			}
		}),
	)
	t.Cleanup(host.Close)

	path, contents := readinessHostKubeconfig(t)
	setNestedTestHost(t, path, contents, host.URL)
	t.Setenv("KUBECONFIG", path)

	config, err := nestedHelmActionConfig(&rest.Config{Host: host.URL}, namespace)
	require.NoError(t, err)

	values, err := helmaction.NewGetValues(config).Run(name)
	require.NoError(t, err)
	assert.Equal(t, "configured-host", values["owner"])

	// Rewrite the same context after Helm has read the release.
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	require.NoError(t, runNestedHelmUninstall(t.Context(), config, name))
	assert.Equal(t, int32(1), deletions.Load())
}

func storedNestedHelmRelease(t *testing.T, name, namespace, key string) *corev1.SecretList {
	t.Helper()

	secrets := fake.NewClientset().CoreV1().Secrets(namespace)
	require.NoError(t, driver.NewSecrets(secrets).Create(key, &release.Release{
		Name:      name,
		Namespace: namespace,
		Version:   1,
		Info:      &release.Info{Status: common.StatusDeployed},
		Chart:     &chart.Chart{Metadata: &chart.Metadata{Name: "vcluster"}},
		Config:    map[string]any{"owner": "configured-host"},
	}))

	records, err := secrets.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)

	return records
}
