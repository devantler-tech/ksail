package cluster_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	nestedK3kGuardName = "ksail-k3k-nested-pod-security"
	admissionV1Path    = "/apis/admissionregistration.k8s.io/v1/"
)

type nestedDeleteTrial struct {
	name   string
	change func(*testing.T, *nestedDeleteHostFixture, string)
	err    string
}

func nestedDeleteTrials() []nestedDeleteTrial {
	return []nestedDeleteTrial{
		{name: "owned child absent"},
		{
			name: "kubeconfig cleanup already finished",
			change: func(t *testing.T, _ *nestedDeleteHostFixture, path string) {
				t.Helper()

				for _, name := range []string{"kind-nested", "oidc@nested"} {
					_, err := k8s.ForgetContext(t.Context(), path, name)
					require.NoError(t, err)
				}
			},
		},
		{
			name: "kubeconfig replaced",
			change: func(t *testing.T, _ *nestedDeleteHostFixture, path string) {
				t.Helper()

				config, err := clientcmd.LoadFromFile(path)
				require.NoError(t, err)

				config.Clusters["kind-nested"].Server = "https://different-child.invalid"
				require.NoError(t, clientcmd.WriteToFile(*config, path))
			},
			err: k8s.ErrKubeconfigChanged.Error(),
		},
		{
			name: "same name on host is unowned",
			change: func(_ *testing.T, host *nestedDeleteHostFixture, _ string) {
				host.unowned.Store(true)
			},
			err: "nested delete receipt does not match",
		},
		{
			name: "host replaced at same URL",
			change: func(_ *testing.T, host *nestedDeleteHostFixture, _ string) {
				host.replaced.Store(true)
			},
			err: "nested delete receipt does not match",
		},
		{
			name: "saved state replaced",
			change: func(t *testing.T, _ *nestedDeleteHostFixture, path string) {
				t.Helper()
				require.NoError(t, state.SaveClusterSpec("nested", &v1alpha1.ClusterSpec{
					Distribution: v1alpha1.DistributionVanilla,
					Provider:     v1alpha1.ProviderDocker,
					Connection:   v1alpha1.Connection{Kubeconfig: path, Context: "kind-nested"},
				}))
			},
			err: "saved state changed since the nested delete began",
		},
	}
}

func TestDelete_RecoversInterruptedNestedDelete(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")

	for _, testCase := range nestedDeleteTrials() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("KSAIL_HOST_CONTEXT", "host")

			path, host := setupNestedDeleteRecovery(t)
			require.ErrorContains(t, runNestedDelete(t, "nested", path), "lost delete reply")
			require.EqualValues(t, 1, host.deletes.Load())

			receipt, err := state.LoadNestedDeleteReceipt("nested")
			require.NoError(t, err)
			require.NotNil(t, receipt, "proof must be persisted before deleting the namespace")

			if testCase.change != nil {
				testCase.change(t, host, path)
			}

			assertNestedDeleteRecovery(t, path, runNestedDelete(t, "nested", path), testCase.err)
			assert.EqualValues(t, 1, host.deletes.Load(), "recovery makes no namespace writes")
		})
	}
}

func assertNestedDeleteRecovery(t *testing.T, path string, err error, wantError string) {
	t.Helper()

	config, readErr := clientcmd.LoadFromFile(path)
	require.NoError(t, readErr)

	_, specErr := state.LoadClusterSpec("nested")
	_, ttlErr := state.LoadClusterTTL("nested")

	if wantError != "" {
		require.ErrorContains(t, err, wantError)
		require.NoError(t, specErr)
		require.NoError(t, ttlErr)
		assert.Contains(t, config.Contexts, "kind-nested")
		assert.Contains(t, config.Contexts, "oidc@nested")
	} else {
		require.NoError(t, err)
		require.ErrorIs(t, specErr, state.ErrStateNotFound)
		require.ErrorIs(t, ttlErr, state.ErrTTLNotSet)
		assert.NotContains(t, config.Contexts, "kind-nested")
		assert.NotContains(t, config.Clusters, "kind-nested")
		assert.NotContains(t, config.AuthInfos, "kind-nested")
		assert.NotContains(t, config.Contexts, "oidc@nested")
		assert.NotContains(t, config.AuthInfos, "oidc-nested")
	}

	assert.Contains(t, config.Contexts, "k3k-nested", "keep other same-name local connections")

	_, err = state.LoadEKSClusterTTL("nested", "us-east-1")
	require.NoError(t, err, "keep region-specific state of another provider")
}

func TestDelete_ContinuesNormalDeleteWithOldNestedReceipt(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecovery(t)
	require.ErrorContains(t, runNestedDelete(t, "nested", path), "lost delete reply")
	host.recreated.Store(true)
	host.deleteSucceeds.Store(true)
	// A new create has saved a different spec. The fresh target still goes through normal deletion.
	spec, err := state.LoadClusterSpec("nested")
	require.NoError(t, err)

	spec.Connection.Timeout.Duration = time.Minute
	require.NoError(t, state.SaveClusterSpec("nested", spec))

	require.NoError(t, runNestedDelete(t, "nested", path))
	assert.EqualValues(t, 2, host.deletes.Load())
}

func TestDelete_NestedKubeconfigWriteFailureKeepsReceipt(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecovery(t)
	host.deleteSucceeds.Store(true)

	lockPath := path + ".lock"
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))

	require.ErrorContains(t, runNestedDelete(t, "nested", path), "lock kubeconfig")

	_, err := state.LoadClusterSpec("nested")
	require.NoError(t, err)
	require.NoError(t, os.Remove(lockPath))

	require.NoError(t, runNestedDelete(t, "nested", path))

	_, err = state.LoadClusterSpec("nested")
	require.ErrorIs(t, err, state.ErrStateNotFound)
	assert.EqualValues(t, 1, host.deletes.Load(), "retry performs only local cleanup")
}

func TestDelete_NestedK3kRecoveryRequiresGuardAbsence(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecoveryFor(
		t, v1alpha1.DistributionK3s, "k3k-nested", "k3k-nested", "kind-nested",
	)
	host.deleteSucceeds.Store(true)
	host.guardPolicyPresent.Store(true)

	require.ErrorContains(
		t,
		runNestedDelete(t, "nested", path),
		"delete k3k privileged pod guard policy",
	)

	receipt, err := state.LoadNestedDeleteReceipt("nested")
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Equal(t, "k3k-nested", receipt.Namespace)
	assert.Contains(t, receipt.Contexts, "k3k-nested")
	assertNestedK3kLocalFiles(t, path, true, false)

	require.ErrorContains(
		t,
		runNestedDelete(t, "nested", path),
		"privileged pod guard still exists",
	)
	host.guardPolicyPresent.Store(false)
	host.guardBindingPresent.Store(true)
	require.ErrorContains(
		t,
		runNestedDelete(t, "nested", path),
		"privileged pod guard still exists",
	)
	host.guardBindingPresent.Store(false)
	host.guardReadStatus.Store(http.StatusForbidden)
	require.ErrorContains(t, runNestedDelete(t, "nested", path), "verify k3k host cleanup")
	host.guardReadStatus.Store(http.StatusNotFound)
	require.ErrorContains(t, runNestedDelete(t, "nested", path), "verify k3k host cleanup")
	host.guardReadStatus.Store(0)

	assertNestedK3kLocalFiles(t, path, true, false)
	require.NoError(t, runNestedDelete(t, "nested", path))
	assertNestedK3kLocalFiles(t, path, false, false)

	receipt, err = state.LoadNestedDeleteReceipt("nested")
	require.NoError(t, err)
	assert.Nil(t, receipt)
	assert.EqualValues(t, 1, host.deletes.Load(), "recovery makes no namespace writes")
	assert.EqualValues(t, 2, host.guardDeletes.Load(), "recovery makes no guard writes")
}

func TestDelete_NestedK3kGuardFailureWaitsForVerifiedAbsence(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecoveryFor(
		t, v1alpha1.DistributionK3s, "k3k-nested", "k3k-nested", "kind-nested",
	)
	host.deleteSucceeds.Store(true)
	host.guardPolicyPresent.Store(true)
	host.ambiguousNamespaceAbsence.Store(true)

	err := runNestedDelete(t, "nested", path)
	require.ErrorContains(t, err, "delete k3k privileged pod guard policy")
	require.ErrorContains(t, err, "verify namespace k3k-nested absence")
	assertNestedK3kLocalFiles(t, path, true, true)

	require.ErrorContains(
		t,
		runNestedDelete(t, "nested", path),
		"verify namespace k3k-nested absence",
	)
	assertNestedK3kLocalFiles(t, path, true, true)
	host.ambiguousNamespaceAbsence.Store(false)
	host.replaced.Store(true)
	require.ErrorContains(
		t, runNestedDelete(t, "nested", path), "nested delete receipt does not match",
	)
	assertNestedK3kLocalFiles(t, path, true, true)

	host.replaced.Store(false)
	require.ErrorContains(
		t,
		runNestedDelete(t, "nested", path),
		"privileged pod guard still exists",
	)
	assertNestedK3kLocalFiles(t, path, true, false)
	assert.EqualValues(t, 1, host.deletes.Load(), "recovery makes no namespace writes")
	assert.EqualValues(t, 2, host.guardDeletes.Load(), "recovery makes no guard writes")
}

func TestDelete_NestedK3kGuardFailureReportsChangedSavedState(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecoveryFor(
		t, v1alpha1.DistributionK3s, "k3k-nested", "k3k-nested", "kind-nested",
	)
	host.deleteSucceeds.Store(true)
	host.guardPolicyPresent.Store(true)
	// Delay verified namespace absence until a new local spec has been saved.
	host.ambiguousNamespaceAbsence.Store(true)
	require.ErrorContains(
		t, runNestedDelete(t, "nested", path), "delete k3k privileged pod guard policy",
	)
	host.ambiguousNamespaceAbsence.Store(false)

	spec, err := state.LoadClusterSpec("nested")
	require.NoError(t, err)

	spec.Connection.Timeout.Duration = time.Minute
	require.NoError(t, state.SaveClusterSpec("nested", spec))

	err = runNestedDelete(t, "nested", path)
	require.ErrorContains(t, err, "privileged pod guard still exists")
	require.ErrorContains(t, err, "saved state changed since the nested delete began")
	assertNestedK3kLocalFiles(t, path, true, true)
}

func assertNestedK3kLocalFiles(t *testing.T, path string, contextsPresent, statePresent bool) {
	t.Helper()

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Contains(t, config.Contexts, "kind-nested")
	assert.Equal(t, contextsPresent, config.Contexts["k3k-nested"] != nil)
	assert.Equal(t, contextsPresent, config.Contexts["oidc@nested"] != nil)

	_, specErr := state.LoadClusterSpec("nested")
	_, ttlErr := state.LoadClusterTTL("nested")

	if statePresent {
		require.NoError(t, specErr)
		require.NoError(t, ttlErr)
	} else {
		require.ErrorIs(t, specErr, state.ErrStateNotFound)
		require.ErrorIs(t, ttlErr, state.ErrTTLNotSet)
	}

	_, err = state.LoadEKSClusterTTL("nested", "us-east-1")
	require.NoError(t, err)
}

func TestDelete_NestedWithoutConnectorSecretStillDeletesManagedNamespace(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecovery(t)
	host.deleteSucceeds.Store(true)
	host.secretUnavailable.Store(true)

	require.NoError(t, runNestedDelete(t, "nested", path))
	assert.EqualValues(t, 1, host.deletes.Load())

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.NotContains(t, config.Contexts, "kind-nested")

	_, err = state.LoadClusterSpec("nested")
	require.ErrorIs(t, err, state.ErrStateNotFound)
	_, err = state.LoadEKSClusterTTL("nested", "us-east-1")
	require.NoError(t, err)
}

func TestDelete_UnknownNestedCluster(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecovery(t)

	require.ErrorIs(t, runNestedDelete(t, "never-created", path), clustererr.ErrClusterNotFound)
	assert.Zero(t, host.deletes.Load())
}

func TestDelete_UnrecordedAbsentNestedClusterKeepsItsLocalState(t *testing.T) {
	t.Setenv("HCLOUD_TOKEN", "")
	t.Setenv("KSAIL_HOST_CONTEXT", "host")

	path, host := setupNestedDeleteRecovery(t)
	host.deletes.Store(1) // Simulate an absent namespace without a receipt.

	require.ErrorIs(t, runNestedDelete(t, "nested", path), cluster.ErrUnmanagedCluster)

	_, err := state.LoadClusterSpec("nested")
	require.NoError(t, err)
	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Contains(t, config.Contexts, "kind-nested")
	assert.EqualValues(t, 1, host.deletes.Load())
}

func runNestedDelete(t *testing.T, name, path string) error {
	t.Helper()

	cmd := cluster.NewDeleteCmd()
	cmd.SetArgs(
		[]string{"--name", name, "--provider", "Kubernetes", "--kubeconfig", path, "--force"},
	)

	err := cmd.ExecuteContext(t.Context())
	if err != nil {
		return fmt.Errorf("delete nested cluster: %w", err)
	}

	return nil
}

type nestedDeleteHostFixture struct {
	namespace                 string
	contextName               string
	deletes                   atomic.Int32
	unowned                   atomic.Bool
	replaced                  atomic.Bool
	recreated                 atomic.Bool
	deleteSucceeds            atomic.Bool
	secretUnavailable         atomic.Bool
	ambiguousNamespaceAbsence atomic.Bool
	guardPolicyPresent        atomic.Bool
	guardBindingPresent       atomic.Bool
	guardReadStatus           atomic.Int32
	guardDeletes              atomic.Int32
}

func setupNestedDeleteRecovery(t *testing.T) (string, *nestedDeleteHostFixture) {
	t.Helper()

	return setupNestedDeleteRecoveryFor(
		t, v1alpha1.DistributionVanilla, "ksail-nested", "kind-nested", "k3k-nested",
	)
}

func setupNestedDeleteRecoveryFor(
	t *testing.T,
	distribution v1alpha1.Distribution,
	namespace, contextName, otherContext string,
) (string, *nestedDeleteHostFixture) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	childPath := filepath.Join(t.TempDir(), "child-config")
	childConfig := clientcmdapi.NewConfig()
	childConfig.Contexts[contextName] = &clientcmdapi.Context{
		Cluster: contextName, AuthInfo: contextName,
	}
	childConfig.Clusters[contextName] = &clientcmdapi.Cluster{
		Server: "https://child.invalid", CertificateAuthorityData: []byte("child-ca"),
	}
	childConfig.AuthInfos[contextName] = &clientcmdapi.AuthInfo{
		ClientCertificateData: []byte("child-credential"),
	}
	childConfig.CurrentContext = contextName
	secretData, err := clientcmd.Write(*childConfig)
	require.NoError(t, err)

	childConfig.Contexts[otherContext] = &clientcmdapi.Context{Cluster: otherContext}
	childConfig.Clusters[otherContext] = &clientcmdapi.Cluster{Server: "https://other.invalid"}
	require.NoError(t, clientcmd.WriteToFile(*childConfig, childPath))

	oidc := v1alpha1.OIDCSpec{IssuerURL: "https://issuer.invalid", ClientID: "test-cli"}
	require.NoError(t, k8s.AddOIDCKubeconfigEntries(&k8s.OIDCExecConfig{
		KubeconfigPath: childPath, DisplayName: "nested", ClusterEntryName: contextName,
		IssuerURL: oidc.IssuerURL, ClientID: oidc.ClientID,
	}, io.Discard))

	fixture := &nestedDeleteHostFixture{namespace: namespace, contextName: contextName}
	host := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			fixture.serve(t, writer, request, secretData)
		}),
	)
	t.Cleanup(host.Close)

	hostPath := filepath.Join(t.TempDir(), "host-config")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"host": {Server: host.URL}},
		Contexts:       map[string]*clientcmdapi.Context{"host": {Cluster: "host"}},
		CurrentContext: "host",
	}, hostPath))
	t.Setenv("KSAIL_HOST_KUBECONFIG", hostPath)

	require.NoError(t, state.SaveClusterSpec("nested", &v1alpha1.ClusterSpec{
		Distribution: distribution,
		Provider:     v1alpha1.ProviderKubernetes,
		Connection:   v1alpha1.Connection{Kubeconfig: childPath, Context: contextName},
		OIDC:         oidc,
	}))
	require.NoError(t, state.SaveClusterTTL("nested", time.Hour))
	require.NoError(t, state.SaveEKSClusterTTL("nested", "us-east-1", time.Hour))

	return childPath, fixture
}

func (host *nestedDeleteHostFixture) serve(
	t *testing.T,
	writer http.ResponseWriter,
	request *http.Request,
	secretData []byte,
) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")

	if writeEmptyHostNodes(t, writer, request) {
		return
	}

	response := host.resourceResponse(writer, request, secretData)

	if response == nil {
		writer.WriteHeader(http.StatusNotFound)

		response = host.notFoundResponse(request.URL.Path)
	}

	assert.NoError(t, json.NewEncoder(writer).Encode(response))
}

func (host *nestedDeleteHostFixture) notFoundResponse(path string) metav1.Status {
	name, isNamespace := strings.CutPrefix(path, "/api/v1/namespaces/")
	if isNamespace && !strings.Contains(name, "/") &&
		(name != host.namespace || !host.ambiguousNamespaceAbsence.Load()) {
		status := apierrors.NewNotFound(corev1.Resource("namespaces"), name).ErrStatus
		status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}

		return status
	}

	return metav1.Status{
		Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound,
	}
}

func (host *nestedDeleteHostFixture) resourceResponse(
	writer http.ResponseWriter,
	request *http.Request,
	secretData []byte,
) any {
	switch request.URL.Path {
	case "/api/v1/namespaces/" + host.namespace:
		return host.childNamespaceResponse(writer, request.Method)
	case "/api/v1/namespaces/vcluster-nested":
		if host.unowned.Load() {
			return corev1.Namespace{Name: "vcluster-nested"}
		}
	case "/api/v1/namespaces/kube-system":
		uid := types.UID("host-uid")
		if host.replaced.Load() {
			uid = "replacement-host-uid"
		}

		return corev1.Namespace{
			Name: "kube-system", UID: uid,
		}
	case "/api/v1/namespaces/" + host.namespace + "/secrets/" + host.contextName + "-kubeconfig":
		if !host.secretUnavailable.Load() {
			return corev1.Secret{Data: map[string][]byte{"kubeconfig.yaml": secretData}}
		}
	case admissionV1Path + "validatingadmissionpolicies/" + nestedK3kGuardName:
		return host.guardResponse(
			writer, request.Method, "validatingadmissionpolicies", host.guardPolicyPresent.Load(),
		)
	case admissionV1Path + "validatingadmissionpolicybindings/" + nestedK3kGuardName:
		return host.guardResponse(
			writer,
			request.Method,
			"validatingadmissionpolicybindings",
			host.guardBindingPresent.Load(),
		)
	}

	return nil
}

func (host *nestedDeleteHostFixture) guardResponse(
	writer http.ResponseWriter,
	method, resource string,
	present bool,
) any {
	statusType := metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}

	if method == http.MethodDelete {
		host.guardDeletes.Add(1)

		if present {
			writer.WriteHeader(http.StatusForbidden)

			return metav1.Status{
				TypeMeta: statusType, Status: metav1.StatusFailure, Code: http.StatusForbidden,
				Reason: metav1.StatusReasonForbidden,
			}
		}

		return metav1.Status{TypeMeta: statusType, Status: metav1.StatusSuccess}
	}

	if code := host.guardReadStatus.Load(); code != 0 {
		writer.WriteHeader(int(code))

		return metav1.Status{TypeMeta: statusType, Status: metav1.StatusFailure, Code: code}
	}

	if present {
		metadata := metav1.ObjectMeta{Name: nestedK3kGuardName}
		if resource == "validatingadmissionpolicies" {
			return admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metadata}
		}

		return admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metadata}
	}

	missing := apierrors.NewNotFound(admissionv1.Resource(resource), nestedK3kGuardName)
	missing.ErrStatus.TypeMeta = statusType

	writer.WriteHeader(http.StatusNotFound)

	return missing.ErrStatus
}

func (host *nestedDeleteHostFixture) childNamespaceResponse(
	writer http.ResponseWriter,
	method string,
) any {
	if method == http.MethodDelete {
		return host.deleteNamespaceResponse(writer)
	}

	namespace := corev1.Namespace{
		Name: host.namespace, Labels: nestedGuardOwnedLabels(),
	}

	deletes := host.deletes.Load()
	switch {
	case deletes == 0:
		namespace.UID = types.UID(host.namespace + "-uid")
		namespace.ResourceVersion = "42"
	case deletes == 1 && host.recreated.Load():
		namespace.UID = "new-child-uid"
	default:
		return nil
	}

	return namespace
}

func (host *nestedDeleteHostFixture) deleteNamespaceResponse(
	writer http.ResponseWriter,
) metav1.Status {
	host.deletes.Add(1)

	if host.deleteSucceeds.Load() {
		return metav1.Status{Status: "Success"}
	}

	writer.WriteHeader(http.StatusInternalServerError)

	return metav1.Status{
		Kind: "Status", APIVersion: "v1",
		Status:  metav1.StatusFailure,
		Reason:  metav1.StatusReasonInternalError,
		Message: "lost delete reply", Code: http.StatusInternalServerError,
	}
}
