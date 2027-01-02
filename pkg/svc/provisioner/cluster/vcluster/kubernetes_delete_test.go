package vclusterprovisioner_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
)

func TestDeleteUsesConfiguredHostWhenAmbientContextPointsElsewhere(t *testing.T) {
	path, ambientCalls := unusedAmbientDeletionHost(t)
	t.Setenv("KUBECONFIG", path)

	selectedHost, hostLists := emptyNestedVClusterHost(t)
	provisioner := newDeletionProvisioner(t, path, selectedHost.URL)

	require.NoError(t, provisioner.Delete(t.Context(), "fixture"))
	assert.GreaterOrEqual(t, hostLists.Load(), int32(2))
	assert.Zero(t, ambientCalls.Load())
}

func TestDeleteRejectsMissingConfiguredHostBeforeAnyMutation(t *testing.T) {
	path, ambientCalls := unusedAmbientDeletionHost(t)
	t.Setenv("KUBECONFIG", path)

	selectedHost, hostLists := emptyNestedVClusterHost(t)
	provisioner := newDeletionProvisioner(t, path, selectedHost.URL)
	provisioner.ClearDeletionHostForTest()

	require.ErrorContains(
		t,
		provisioner.Delete(t.Context(), "fixture"),
		"resolve vCluster deletion host",
	)
	assert.Zero(t, hostLists.Load())
	assert.Zero(t, ambientCalls.Load())
}

// A create that fails before the chart is installed leaves only the namespace behind.
func TestDeleteRemovesOnlyItsOwnLeftoverNamespace(t *testing.T) {
	for name, test := range map[string]struct {
		labels map[string]string
		others string
		stays  bool
	}{
		"created by KSail":    {labels: kubernetesprovider.CommonLabels("fixture")},
		"without labels":      {stays: true},
		"for another cluster": {labels: kubernetesprovider.CommonLabels("prod"), stays: true},
		"with another vCluster in it": {
			labels: kubernetesprovider.CommonLabels("fixture"),
			others: otherVClusterController,
			stays:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := unusedAmbientDeletionHost(t)
			t.Setenv("KUBECONFIG", path)

			selectedHost, _ := nestedVClusterHostWith(t, test.others)
			host := fake.NewClientset(&corev1.Namespace{
				Name: deletionFixtureNamespace, Labels: test.labels,
			})
			provisioner := newDeletionProvisionerOn(t, host, path, selectedHost.URL)

			require.NoError(t, provisioner.Delete(t.Context(), "fixture"))

			namespaces, err := host.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Equal(t, test.stays, len(namespaces.Items) == 1)
		})
	}
}

// Without the right to read nodes or leases, a leftover namespace of KSail can still be deleted.
func TestDeleteRemovesLeftoverNamespaceWithoutHostAccess(t *testing.T) {
	path, _ := unusedAmbientDeletionHost(t)
	t.Setenv("KUBECONFIG", path)

	selectedHost, _ := nestedVClusterHostWith(t, "")
	host := fake.NewClientset(&corev1.Namespace{
		Name: deletionFixtureNamespace, UID: "leftover",
		Labels: kubernetesprovider.CommonLabels("fixture"),
	})

	for _, resource := range []string{"nodes", "leases"} {
		host.PrependReactor("*", resource,
			func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(
					schema.GroupResource{Resource: resource}, "", nil,
				)
			})
	}

	provisioner := newDeletionProvisionerOn(t, host, path, selectedHost.URL)
	require.NoError(t, provisioner.Delete(t.Context(), "fixture"))

	namespaces, err := host.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, namespaces.Items)
}

func unusedAmbientDeletionHost(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	// The fixture hosts only serve releases kept in Secrets, whatever the developer's shell says.
	t.Setenv("HELM_DRIVER", "secret")

	var ambientCalls atomic.Int32

	ambientHost := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			ambientCalls.Add(1)
			http.Error(writer, "wrong host", http.StatusBadRequest)
		}),
	)
	t.Cleanup(ambientHost.Close)

	path, contents := vclusterprovisioner.ReadinessHostKubeconfigForTest(t)
	setNestedTestHost(t, path, contents, ambientHost.URL)

	return path, &ambientCalls
}

func newDeletionProvisioner(
	t *testing.T,
	path, hostURL string,
) *vclusterprovisioner.KubernetesProvisioner {
	t.Helper()

	return newDeletionProvisionerOn(t, fake.NewClientset(), path, hostURL)
}

func newDeletionProvisionerOn(
	t *testing.T,
	host kubernetes.Interface,
	path, hostURL string,
) *vclusterprovisioner.KubernetesProvisioner {
	t.Helper()

	provider, err := kubernetesprovider.NewProvider(host, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	provisioner, err := vclusterprovisioner.NewKubernetesProvisioner(
		vclusterprovisioner.KubernetesProvisionerConfig{
			ClusterName:    "fixture",
			HostContext:    "host",
			KubeconfigPath: path,
			HostClientset:  host,
			K8sProvider:    provider,
			RestConfig:     &rest.Config{Host: hostURL},
		},
	)
	require.NoError(t, err)

	return provisioner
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

	return nestedVClusterHostWith(t, "")
}

// nestedVClusterHostWith serves a host without the vCluster. Its namespace holds the given stateful
// sets of others, as JSON.
func nestedVClusterHostWith(t *testing.T, others string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var hostLists atomic.Int32

	selectedHost := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			var kind, items string

			switch request.URL.Path {
			case "/apis/apps/v1/namespaces/vcluster-fixture/statefulsets":
				kind, items = "StatefulSetList", others
			case "/apis/apps/v1/namespaces/vcluster-fixture/deployments":
				kind = "DeploymentList"
			case "/api/v1/namespaces/vcluster-fixture/secrets":
				_, _ = fmt.Fprint(writer, `{"apiVersion":"v1","kind":"SecretList","items":[]}`)

				return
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

			_, _ = fmt.Fprintf(
				writer,
				`{"apiVersion":"apps/v1","kind":%q,"items":[%s]}`,
				kind,
				items,
			)
		}),
	)
	t.Cleanup(selectedHost.Close)

	return selectedHost, &hostLists
}

const (
	deletionFixtureName      = "fixture"
	deletionFixtureNamespace = "vcluster-fixture"
	deletionFixtureKey       = "sh.helm.release.v1.fixture.v1"
	deletionSecretsPath      = "/api/v1/namespaces/" + deletionFixtureNamespace + "/secrets"
	otherVClusterController  = `{"metadata":{"name":"other","labels":{"app":"vcluster","release":"other"}}}`
)

func TestDeleteUninstallsStoredReleaseEvenWithoutControllers(t *testing.T) {
	path, ambientCalls := unusedAmbientDeletionHost(t)
	t.Setenv("KUBECONFIG", path)
	t.Setenv("HELM_DRIVER", "secret")
	provisioner, fixture := provisionerWithStoredRelease(t)
	require.NoError(t, provisioner.Delete(t.Context(), deletionFixtureName))
	assert.Equal(t, int32(2), fixture.releaseWrites.Load())
	assert.Equal(t, int32(1), fixture.namespaceDeletions.Load())
	assert.Zero(t, ambientCalls.Load())
}

func TestDeleteResumesVClusterCleanupAfterHelmUninstall(t *testing.T) {
	t.Setenv("HELM_DRIVER", "secret")
	provisioner, fixture := provisionerWithStoredRelease(t)
	fixture.failPriorityRead.Store(true)
	require.ErrorContains(
		t,
		provisioner.Delete(t.Context(), deletionFixtureName),
		"PriorityClasses",
	)
	assert.Zero(t, fixture.namespaceDeletions.Load())

	fixture.failPriorityRead.Store(false)
	require.NoError(t, provisioner.Delete(t.Context(), deletionFixtureName))
	assert.Equal(t, int32(1), fixture.namespaceDeletions.Load())
	assert.Equal(t, int32(2), fixture.releaseWrites.Load(), "uninstall only on the first attempt")
}

func TestDeleteWithRetainedNamespaceWarnsAboutRemainingResources(t *testing.T) {
	for name, test := range map[string]struct {
		namespaceForbidden bool
		namespaceShared    bool
	}{
		"namespace access forbidden":    {namespaceForbidden: true},
		"namespace has another release": {namespaceShared: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HELM_DRIVER", "secret")
			provisioner, fixture := provisionerWithStoredRelease(t)
			fixture.namespaceForbidden.Store(test.namespaceForbidden)
			fixture.namespaceShared.Store(test.namespaceShared)

			output := captureDeletionStderr(t, func() {
				require.NoError(t, provisioner.Delete(t.Context(), deletionFixtureName))
			})
			assert.Zero(t, fixture.namespaceDeletions.Load())
			assert.Nil(t, fixture.record.Load())
			assert.Contains(t, output, deletionFixtureNamespace)
			assert.Contains(t, output, "Service/apiserver")
			assert.Contains(t, output, "CoreDNS resources")
		})
	}
}

func captureDeletionStderr(t *testing.T, run func()) string {
	t.Helper()

	file, err := os.CreateTemp(t.TempDir(), "stderr-*")
	require.NoError(t, err)

	original := os.Stderr
	os.Stderr = file

	defer func() {
		os.Stderr = original
		_ = file.Close()
	}()

	run()

	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)

	output, err := io.ReadAll(file)
	require.NoError(t, err)

	return string(output)
}

func TestDeleteLeavesNamespaceWhenSameNameReleaseIsRecreated(t *testing.T) {
	t.Setenv("HELM_DRIVER", "secret")
	provisioner, fixture := provisionerWithStoredRelease(t)
	replacement := fixture.record.Load().DeepCopy()
	replacement.UID = "replacement-uid"
	fixture.replaceOnPriorityRead.Store(replacement)

	require.ErrorContains(t, provisioner.Delete(t.Context(), deletionFixtureName), "reappeared")
	assert.Zero(t, fixture.namespaceDeletions.Load())
	assert.Equal(t, replacement.UID, fixture.record.Load().UID)
}

type storedReleaseHost struct {
	record                atomic.Pointer[corev1.Secret]
	replaceOnPriorityRead atomic.Pointer[corev1.Secret]
	failPriorityRead      atomic.Bool
	namespaceForbidden    atomic.Bool
	namespaceShared       atomic.Bool
	namespaceDeletions    atomic.Int32
	releaseWrites         atomic.Int32
}

func provisionerWithStoredRelease(
	t *testing.T,
) (*vclusterprovisioner.KubernetesProvisioner, *storedReleaseHost) {
	t.Helper()

	records := storedNestedHelmRelease(
		t,
		deletionFixtureName,
		deletionFixtureNamespace,
		deletionFixtureKey,
	)
	fixture := new(storedReleaseHost)
	records.Items[0].UID = "fixture-release-uid"
	records.Items[0].ResourceVersion = "1"
	fixture.record.Store(&records.Items[0])

	host := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(host.Close)

	path, _ := vclusterprovisioner.ReadinessHostKubeconfigForTest(t)

	return newDeletionProvisioner(t, path, host.URL), fixture
}

func (f *storedReleaseHost) serve(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "application/json")

	if request.Method == http.MethodGet && f.serveDiscovery(writer, request.URL.Path) {
		return
	}

	switch request.Method + " " + request.URL.Path {
	case "GET " + deletionSecretsPath:
		f.listRecords(writer, request)
	case "GET " + deletionSecretsPath + "/" + deletionFixtureKey:
		writeStoredReleaseJSON(writer, f.record.Load())
	case "PUT " + deletionSecretsPath + "/" + deletionFixtureKey:
		f.writeRecord(writer, request)
	case "DELETE " + deletionSecretsPath + "/" + deletionFixtureKey:
		f.deleteRecord(writer, request)
	case "DELETE /api/v1/namespaces/" + deletionFixtureNamespace:
		f.namespaceDeletions.Add(1)
		f.record.Store(nil)

		_, _ = fmt.Fprint(writer, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
	default:
		http.Error(writer, "unexpected Helm request", http.StatusBadRequest)
	}
}

func (f *storedReleaseHost) listRecords(writer http.ResponseWriter, request *http.Request) {
	records := &corev1.SecretList{}
	records.APIVersion, records.Kind = "v1", "SecretList"

	selector, err := labels.Parse(request.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	if record := f.record.Load(); record != nil && selector.Matches(labels.Set(record.Labels)) {
		records.Items = append(records.Items, *record)
	}

	writeStoredReleaseJSON(writer, records)
}

func (f *storedReleaseHost) writeRecord(writer http.ResponseWriter, request *http.Request) {
	record := new(corev1.Secret)

	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	_, _, err = kubescheme.Codecs.UniversalDeserializer().Decode(body, nil, record)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	record.Namespace = deletionFixtureNamespace
	record.UID = f.record.Load().UID
	record.ResourceVersion = strconv.Itoa(int(f.releaseWrites.Add(1) + 1))
	f.record.Store(record)
	writeStoredReleaseJSON(writer, record)
}

func writeStoredReleaseJSON(writer http.ResponseWriter, body any) {
	err := json.NewEncoder(writer).Encode(body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
	}
}

func (f *storedReleaseHost) deleteRecord(writer http.ResponseWriter, request *http.Request) {
	options := new(metav1.DeleteOptions)

	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	_, _, err = kubescheme.Codecs.UniversalDeserializer().Decode(body, nil, options)
	record := f.record.Load()

	if err != nil || options.Preconditions == nil ||
		options.Preconditions.UID == nil || *options.Preconditions.UID != record.UID ||
		options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != record.ResourceVersion {
		http.Error(
			writer,
			"storage delete requires the recorded UID and resource version",
			http.StatusConflict,
		)

		return
	}

	f.record.Store(nil)

	_, _ = fmt.Fprint(writer, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
}

func (f *storedReleaseHost) serveDiscovery(writer http.ResponseWriter, path string) bool {
	switch path {
	case "/apis/apps/v1/namespaces/" + deletionFixtureNamespace + "/statefulsets":
		var items string

		if f.namespaceShared.Load() {
			items = otherVClusterController
		}

		_, _ = fmt.Fprintf(
			writer,
			`{"apiVersion":"apps/v1","kind":"StatefulSetList","items":[%s]}`,
			items,
		)
	case "/apis/apps/v1/namespaces/" + deletionFixtureNamespace + "/deployments":
		_, _ = fmt.Fprint(writer, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[]}`)
	case "/api/v1/namespaces/" + deletionFixtureNamespace:
		if f.namespaceForbidden.Load() {
			writer.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(
				writer,
				`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`,
			)

			return true
		}

		_, _ = fmt.Fprint(
			writer,
			`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"vcluster-fixture","uid":"fixture-uid"}}`,
		)
	case "/apis/scheduling.k8s.io/v1/priorityclasses":
		f.servePriorityClasses(writer)
	case "/apis/storage.loft.sh/v1/virtualclusterinstances":
		writer.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(
			writer,
			`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`,
		)
	case "/version":
		_, _ = fmt.Fprint(writer, `{"gitVersion":"v1.35.0"}`)
	default:
		return false
	}

	return true
}

func (f *storedReleaseHost) servePriorityClasses(writer http.ResponseWriter) {
	if replacement := f.replaceOnPriorityRead.Swap(nil); replacement != nil {
		f.record.Store(replacement)
	}

	if f.failPriorityRead.Load() {
		http.Error(writer, "fixture read failure", http.StatusInternalServerError)

		return
	}

	_, _ = fmt.Fprint(
		writer,
		`{"apiVersion":"scheduling.k8s.io/v1","kind":"PriorityClassList","items":[]}`,
	)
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
