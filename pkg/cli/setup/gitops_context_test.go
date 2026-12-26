package setup_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	fluxinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/flux"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// gitOpsServer has every Deployment ready and refuses all other requests. It counts them all.
func gitOpsServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()

	replicas := int32(1)
	deployment := appsv1.Deployment{
		APIVersion: "apps/v1", Kind: "Deployment",
		Spec: appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{
			Replicas: replicas, UpdatedReplicas: replicas,
			ReadyReplicas: replicas, AvailableReplicas: replicas,
			Conditions: []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
			},
		},
	}

	requests := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			requests.Add(1)

			if !strings.Contains(request.URL.Path, "/deployments/") {
				writer.WriteHeader(http.StatusForbidden)

				return
			}

			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode(deployment)
		},
	))
	t.Cleanup(server.Close)

	return server.URL, requests
}

// TestGitOpsResourcesGoToTheManagedCluster keeps an update from writing resources and the SOPS
// key to another cluster that happens to be selected in the kubeconfig.
//
//nolint:paralleltest // t.Setenv does not work in parallel tests.
func TestGitOpsResourcesGoToTheManagedCluster(t *testing.T) {
	t.Setenv("TEST_GITOPS_CONTEXT_AGE_KEY",
		"AGE-SECRET-KEY-1TESTKEY000000000000000000000000000000000000000000000000")
	t.Setenv("SOPS_AGE_KEY_FILE", filepath.Join(t.TempDir(), "nonexistent.txt"))

	argoCD := func(t *testing.T, path string, cfg *v1alpha1.Cluster) error {
		t.Helper()

		return setup.EnsureArgoCDResources(t.Context(), path, cfg, "managed")
	}
	flux := func(t *testing.T, path string, cfg *v1alpha1.Cluster) error {
		t.Helper()

		return fluxinstaller.SetupInstance(t.Context(), path, cfg, "managed", "")
	}

	for name, test := range map[string]struct {
		apply     func(t *testing.T, path string, cfg *v1alpha1.Cluster) error
		sops      v1alpha1.SOPSEnabled
		wantError string
	}{
		"Argo CD key":       {argoCD, v1alpha1.SOPSEnabledEnabled, "sops-age secret"},
		"Argo CD resources": {argoCD, v1alpha1.SOPSEnabledDisabled, "ensure argocd resources"},
		"Flux key":          {flux, v1alpha1.SOPSEnabledEnabled, "sops-age"},
	} {
		t.Run(name, func(t *testing.T) {
			managed, managedRequests := gitOpsServer(t)
			other, otherRequests := gitOpsServer(t)

			kubeconfig := clientcmdapi.NewConfig()
			kubeconfig.AuthInfos["user"] = &clientcmdapi.AuthInfo{}

			for contextName, server := range map[string]string{
				"admin@managed": managed, "other": other,
			} {
				kubeconfig.Clusters[contextName] = &clientcmdapi.Cluster{Server: server}
				kubeconfig.Contexts[contextName] = &clientcmdapi.Context{
					Cluster: contextName, AuthInfo: "user",
				}
			}

			kubeconfig.CurrentContext = "other"
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, clientcmd.WriteToFile(*kubeconfig, path))

			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
			cfg.Spec.Cluster.Connection.Context = "admin@managed"
			cfg.Spec.Cluster.SOPS.Enabled = test.sops
			cfg.Spec.Cluster.SOPS.Env.Var = "TEST_GITOPS_CONTEXT_AGE_KEY"

			// The cluster refuses the write, so the step fails. Only where it went matters.
			require.ErrorContains(t, test.apply(t, path, cfg), test.wantError)
			assert.Positive(t, managedRequests.Load(), "requests to the managed cluster")
			assert.Zero(t, otherRequests.Load(), "requests to the selected cluster")
		})
	}
}

// TestConfigureFluxWaitsForTheManagedCluster keeps create from waiting for the Flux of another
// cluster that happens to be selected in the kubeconfig (#9311).
func TestConfigureFluxWaitsForTheManagedCluster(t *testing.T) {
	t.Parallel()

	waitedFor := ""
	factories := &setup.InstallerFactories{
		SetupFluxInstance: func(context.Context, string, *v1alpha1.Cluster, string, string) error {
			return nil
		},
		EnsureOCIArtifact: func(
			context.Context, *cobra.Command, *v1alpha1.Cluster, string, io.Writer,
		) (bool, error) {
			return true, nil
		},
		WaitForFluxReady: func(_ context.Context, _, kubeContext string) error {
			waitedFor = kubeContext

			return nil
		},
	}

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Connection.Context = "admin@managed"

	require.NoError(t, setup.ConfigureFlux(
		t.Context(), &cobra.Command{}, factories, "kubeconfig", cfg, "managed", io.Discard,
	))
	assert.Equal(t, "admin@managed", waitedFor)
}
