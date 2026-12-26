package workload

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubectl"
	registryhelpers "github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namedConfig     = "metadata:\n  name: mine\n" + projectConfig
	configWithOther = projectConfig + "      context: " + selectedContext + "\n"
	configNoEngine  = "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n" +
		"    connection:\n      kubeconfig: ./kubeconfig\n"
	renamedContext   = "kind-renamed"
	customContext    = "prod"
	projectOwnNamed  = "kind-mine"
	reconcileTimeout = "--timeout=5s"
)

// A push reaches the project's own cluster through its registry. A reconcile must not go to another
// one, and report success there, only because that one is selected.
//
//nolint:paralleltest,funlen // t.Chdir and t.Setenv do not work in parallel tests; one table.
func TestReconcileStopsWhenAnotherClusterIsSelected(t *testing.T) {
	for name, test := range map[string]struct {
		config   string
		contexts []string
		selected string
		stops    bool
	}{
		"own cluster by its default name": {
			projectConfig, []string{projectContext, selectedContext}, selectedContext, true,
		},
		"own cluster by its name in ksail.yaml": {
			namedConfig, []string{projectOwnNamed, selectedContext}, selectedContext, true,
		},
		"before the engine is detected": {
			configNoEngine, []string{projectContext, selectedContext}, selectedContext, true,
		},
		"another cluster behind a name of the user's choice": {
			projectConfig, []string{projectContext, customContext}, customContext, true,
		},
		"own cluster selected": {
			projectConfig, []string{projectContext, selectedContext}, projectContext, false,
		},
		"other cluster chosen in ksail.yaml": {
			configWithOther, []string{projectContext, selectedContext}, projectContext, false,
		},
		"one context, as in CI": {
			projectConfig, []string{selectedContext}, selectedContext, false,
		},
		"created with --name, next to others": {
			projectConfig, []string{renamedContext, selectedContext}, renamedContext, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			projectWithTwoClusters(t, test.config)

			servers := map[string]string{}
			url, requests := countingCluster(t)

			for _, contextName := range test.contexts {
				servers[contextName] = url + "/" + contextName
			}

			require.NoError(t, os.Remove("kubeconfig"))
			writeKubeconfig(t, "kubeconfig", test.selected, servers)

			output, err := runCapturing(t, NewReconcileCmd(), reconcileTimeout)

			// The cluster refuses everything, so the command always fails.
			require.Error(t, err)

			if test.stops {
				require.ErrorIs(t, err, registryhelpers.ErrAnotherClusterSelected)
				require.ErrorContains(t, err, `connection.context to "`+test.selected+`"`)
				assert.Zero(t, requests.Load(), "requests to a cluster")

				return
			}

			require.NotErrorIs(t, err, registryhelpers.ErrAnotherClusterSelected)
			assert.Positive(t, requests.Load(), "requests to a cluster")

			target := test.selected
			if test.config == configWithOther {
				target = selectedContext
			}

			assert.Contains(t, output, "using cluster "+target)
		})
	}
}

// The clients of the detection, the reconcile and its diagnostics are built one after the other. All of
// them must use the cluster that was checked and named, also when another one is selected meanwhile.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestReconcileStaysOnTheClusterItNamed(t *testing.T) {
	projectWithTwoClusters(t, projectConfig)

	otherURL, otherRequests := countingCluster(t)

	var selectOther sync.Once

	own := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			selectOther.Do(func() { assert.NoError(t, os.Rename("other-selected", "kubeconfig")) })
			writer.WriteHeader(http.StatusForbidden)
		}),
	)
	t.Cleanup(own.Close)

	servers := map[string]string{projectContext: own.URL, selectedContext: otherURL}
	writeKubeconfig(t, "kubeconfig", projectContext, servers)
	writeKubeconfig(t, "other-selected", selectedContext, servers)

	output, err := runCapturing(t, NewReconcileCmd(), reconcileTimeout)
	require.Error(t, err, "the cluster refuses everything")

	assert.Contains(t, output, "using cluster "+projectContext)
	assert.NoFileExists(t, "other-selected", "the selection did not change")
	assert.Zero(t, otherRequests.Load(), "requests to the other cluster")
}

// A failed detection must also say which cluster it asked.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestReconcileNamesTheClusterBeforeTheDetection(t *testing.T) {
	projectWithTwoClusters(t, configNoEngine+"      context: "+projectContext+"\n")

	output, err := runCapturing(t, NewReconcileCmd(), reconcileTimeout)
	require.ErrorContains(t, err, "detect gitops engine")
	assert.Contains(t, output, "using cluster "+projectContext)
}

// apply and delete go to the selected cluster on purpose, so they only say which one that is.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestCommandsNameTheSelectedCluster(t *testing.T) {
	const notice = "using the selected cluster " + selectedContext

	for name, test := range map[string]struct {
		create func() *cobra.Command
		config string
		args   []string
		names  bool
	}{
		"apply":          {NewApplyCmd, projectConfig, []string{"-f", "manifests"}, true},
		"delete":         {NewDeleteCmd, projectConfig, []string{"configmap", "thing"}, true},
		"create":         {NewCreateCmd, projectConfig, []string{"namespace", "thing"}, true},
		"get only reads": {NewGetCmd, projectConfig, []string{"pods"}, false},
		"context in ksail.yaml": {
			NewDeleteCmd, projectConfigWithContext, []string{"configmap", "thing"}, false,
		},
		"--context": {
			NewDeleteCmd, projectConfig,
			[]string{"--context=" + selectedContext, "configmap", "thing"},
			false,
		},
		"one context": {
			NewDeleteCmd, projectConfig,
			[]string{"--kubeconfig=elsewhere", "configmap", "thing"},
			false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			projectWithTwoClusters(t, test.config)

			output, err := runCapturing(t, test.create(), test.args...)
			require.Error(t, err, "the cluster refuses everything")

			if test.names {
				assert.Contains(t, output, notice)
			} else {
				assert.NotContains(t, output, "using the selected cluster")
			}
		})
	}
}

// The command must run on the cluster that the notice names, also when another one is selected between
// the notice and the first request.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestCommandsStayOnTheClusterTheyNamed(t *testing.T) {
	project, selected := projectWithTwoClusters(t, projectConfig)

	cmd := NewDeleteCmd()
	settle := cmd.PersistentPreRunE
	cmd.PersistentPreRunE = func(child *cobra.Command, args []string) error {
		err := settle(child, args)

		config, loadErr := clientcmd.LoadFromFile("kubeconfig")
		require.NoError(t, loadErr)

		config.CurrentContext = projectContext
		require.NoError(t, clientcmd.WriteToFile(*config, "kubeconfig"))

		return err
	}

	output, err := runCapturing(t, cmd, "configmap", "thing")
	require.Error(t, err, "the cluster refuses everything")
	assert.Contains(t, output, "using the selected cluster "+selectedContext)
	assert.Positive(t, selected.Load(), "requests to the named cluster")
	assert.Zero(t, project.Load(), "requests to the one that was selected later")
}

func runCapturing(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()

	var output bytes.Buffer

	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)

	if cmd.Flags().Lookup("kubeconfig") != nil && cmd.Name() != "reconcile" {
		err := kubectl.ExecuteSafely(t.Context(), cmd)

		return output.String(), err
	}

	err := cmd.ExecuteContext(t.Context())

	return output.String(), err
}
