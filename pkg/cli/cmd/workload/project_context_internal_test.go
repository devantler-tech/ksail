package workload

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubectl"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	projectContext  = "kind-kind"
	selectedContext = "kind-other"
	projectConfig   = `apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
    gitOpsEngine: Flux
    connection:
      kubeconfig: ./kubeconfig
`
	projectConfigWithContext = projectConfig + "      context: " + projectContext + "\n"
)

// countingCluster refuses every request, and counts them.
func countingCluster(t *testing.T) (string, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusForbidden)
		}),
	)
	t.Cleanup(server.Close)

	return server.URL, &requests
}

// writeKubeconfig writes a kubeconfig in which selected is the current context.
func writeKubeconfig(t *testing.T, file, selected string, servers map[string]string) {
	t.Helper()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = selected

	for name, server := range servers {
		config.Clusters[name] = &clientcmdapi.Cluster{Server: server}
		config.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: "test"}
		config.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	}

	require.NoError(t, clientcmd.WriteToFile(*config, file))
}

// projectWithTwoClusters enters a new project whose kubeconfig has the project's cluster and another
// one, which is selected. It returns the requests that each of them gets.
func projectWithTwoClusters(t *testing.T, config string) (*atomic.Int32, *atomic.Int32) {
	t.Helper()

	t.Chdir(t.TempDir())
	t.Setenv("KUBECONFIG", "")

	projectURL, project := countingCluster(t)
	selectedURL, selected := countingCluster(t)

	writeKubeconfig(t, "kubeconfig", selectedContext, map[string]string{
		projectContext: projectURL, selectedContext: selectedURL,
	})
	writeKubeconfig(t, "elsewhere", "solo", map[string]string{"solo": selectedURL})

	for name, content := range map[string]string{
		"ksail.yaml":           config,
		"manifests/thing.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: thing\n",
		"chart/Chart.yaml":     "apiVersion: v2\nname: chart\nversion: 0.1.0\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o750))
		require.NoError(t, os.WriteFile(name, []byte(content), 0o600))
	}

	return project, selected
}

func runQuietly(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()

	var output bytes.Buffer

	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)

	// A command that is kubectl itself ends the process when it fails. The others return the error.
	run := cmd.ExecuteContext
	if cmd.Flags().Lookup("kubeconfig") != nil {
		run = func(ctx context.Context) error { return kubectl.ExecuteSafely(ctx, cmd) }
	}

	err := run(t.Context())

	t.Log(output.String())

	return err //nolint:wrapcheck // The test looks at the command's own error.
}

// TestWorkloadCommandsUseTheProjectsCluster keeps a command from changing the cluster that happens to
// be selected in the kubeconfig when ksail.yaml names another one.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestWorkloadCommandsUseTheProjectsCluster(t *testing.T) {
	watchStep := func(run func(cmd *cobra.Command) error) func() *cobra.Command {
		return func() *cobra.Command {
			return &cobra.Command{Use: "watch", RunE: func(cmd *cobra.Command, _ []string) error {
				return run(cmd)
			}}
		}
	}

	for name, test := range map[string]struct {
		create func() *cobra.Command
		args   []string
	}{
		"get":              {NewGetCmd, []string{"pods"}},
		"apply":            {NewApplyCmd, []string{"-f", "manifests"}},
		"delete":           {NewDeleteCmd, []string{"configmap", "thing"}},
		"edit":             {NewEditCmd, []string{"configmap/thing"}},
		"create namespace": {NewCreateCmd, []string{"namespace", "thing"}},
		"create source git": {
			NewCreateCmd,
			[]string{"source", "git", "thing", "--url=https://example.com/thing", "--branch=main"},
		},
		"install":   {NewInstallCmd, []string{"thing", "./chart"}},
		"reconcile": {NewReconcileCmd, []string{"--timeout=5s"}},
		"mirror":    {NewMirrorCmd, []string{"thing", "--port=80"}},
		"intercept": {NewInterceptCmd, []string{"thing", "--local-port=80", "--service-port=80"}},
		"watch, apply": {watchStep(func(cmd *cobra.Command) error {
			return runKubectlApply(cmd.Context(), cmd, "manifests")
		}), nil},
		"watch, reconcile": {watchStep(func(cmd *cobra.Command) error {
			_, err := tryCreateFluxReconciler(cmd).ListKustomizations(cmd.Context())

			return fmt.Errorf("list kustomizations: %w", err)
		}), nil},
	} {
		t.Run(name, func(t *testing.T) {
			project, selected := projectWithTwoClusters(t, projectConfigWithContext)

			// The cluster refuses everything, so the command fails. Only where it went matters.
			require.Error(t, runQuietly(t, test.create(), test.args...))
			assert.Positive(t, project.Load(), "requests to the project's cluster")
			assert.Zero(t, selected.Load(), "requests to the selected cluster")
		})
	}
}

// TestWorkloadCommandContextOrder checks what decides the cluster besides the context in ksail.yaml.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestWorkloadCommandContextOrder(t *testing.T) {
	for name, test := range map[string]struct {
		config string
		args   []string
	}{
		"--context wins":    {projectConfigWithContext, []string{"--context=" + selectedContext}},
		"--kubeconfig wins": {projectConfigWithContext, []string{"--kubeconfig=elsewhere"}},
		"no context in ksail.yaml uses the selected one": {projectConfig, nil},
	} {
		t.Run(name, func(t *testing.T) {
			project, selected := projectWithTwoClusters(t, test.config)

			require.Error(t, runQuietly(t, NewGetCmd(), append(test.args, "pods")...))
			assert.Zero(t, project.Load(), "requests to the project's cluster")
			assert.Positive(t, selected.Load(), "requests to the selected cluster")
		})
	}
}

// TestWorkloadCommandWithUnknownContext checks that a context the kubeconfig does not have stops the
// command, instead of sending it to the selected cluster.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestWorkloadCommandWithUnknownContext(t *testing.T) {
	project, selected := projectWithTwoClusters(t, projectConfig+"      context: kind-gone\n")

	err := runQuietly(t, NewGetCmd(), "pods")
	require.ErrorContains(t, err, "context was not found for specified context: kind-gone")
	assert.Zero(t, project.Load()+selected.Load())
}
