package cluster_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestComputeUpdateDiffWarnsAboutMissingFluxArtifact(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		conditions  string
		wantWarning string
	}{
		{
			name: "missing manifest",
			conditions: `[
				{"type":"Ready","status":"False","observedGeneration":2},
				{"type":"FetchFailed","status":"True","observedGeneration":2,
				 "reason":"OCIArtifactPullFailed","message":"manifest unknown"}
			]`,
			wantWarning: "⚠ Flux cannot find the configured workload artifact (tag \"v1\"). " +
				"Restore it through its publisher, then run 'ksail workload reconcile'.\n",
		},
		{
			name:       "ready artifact",
			conditions: `[{"type":"Ready","status":"True","observedGeneration":2}]`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := newFluxDriftAPIServer(t, testCase.conditions)
			path := writeSwitchKubeconfig(t, map[string]string{"test-context": server.URL})
			cfg := newTestClusterCfg(path)
			cfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
			cfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker
			cfg.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineFlux
			cfg.Spec.Workload.Tag = "v1"
			running := cfg.Spec.Cluster

			var stdout, stderr bytes.Buffer

			cmd := newTestCmd(t)
			cmd.SetContext(t.Context())
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)

			_, diff, err := cluster.ExportComputeUpdateDiff(
				cmd, &localregistry.Context{ClusterCfg: cfg}, "test",
				&updatableUpgraderFake{running: &running},
			)
			require.NoError(t, err)
			assert.Zero(t, diff.TotalChanges(), "the configured tag is already current")
			assert.Equal(t, testCase.wantWarning, stderr.String())
			assert.Empty(t, stdout.String())
		})
	}
}

func newFluxDriftAPIServer(t *testing.T, conditions string) *httptest.Server {
	t.Helper()

	const fluxAPI = "/apis/fluxcd.controlplane.io/v1"

	responses := map[string]string{
		"/api":    `{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`,
		"/api/v1": `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[]}`,
		"/apis": `{
			"kind":"APIGroupList","apiVersion":"v1","groups":[{
				"name":"fluxcd.controlplane.io",
				"versions":[{"groupVersion":"fluxcd.controlplane.io/v1","version":"v1"}],
				"preferredVersion":{"groupVersion":"fluxcd.controlplane.io/v1","version":"v1"}
			}]
		}`,
		fluxAPI: `{
			"kind":"APIResourceList","apiVersion":"v1","groupVersion":"fluxcd.controlplane.io/v1",
			"resources":[{"name":"fluxinstances","kind":"FluxInstance","namespaced":true,"verbs":["get"]}]
		}`,
		fluxAPI + "/namespaces/flux-system/fluxinstances/flux": `{
			"kind":"FluxInstance","apiVersion":"fluxcd.controlplane.io/v1",
			"metadata":{"name":"flux","namespace":"flux-system"},
			"spec":{"sync":{"kind":"OCIRepository","name":"published-workloads",
				"url":"oci://registry.example/workloads","ref":"v1"}}
		}`,
		"/apis/source.toolkit.fluxcd.io/v1/namespaces/flux-system/ocirepositories/published-workloads": `{
			"kind":"OCIRepository","apiVersion":"source.toolkit.fluxcd.io/v1",
			"metadata":{"name":"published-workloads","namespace":"flux-system","generation":2},
			"spec":{"url":"oci://registry.example/workloads","ref":{"tag":"v1"}},
			"status":{"conditions":` + conditions + `}
		}`,
	}

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, ok := responses[request.URL.Path]
		if request.Method != http.MethodGet || !ok {
			http.NotFound(writer, request)

			return
		}

		writer.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(writer, body)
		assert.NoError(t, err)
	})

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return server
}
