package kubectl_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubectl"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func setGeneratorKubeconfig(t *testing.T) {
	t.Helper()

	// Generators force a client-side dry run. The fixture has no namespace or credentials.
	const kubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: fixture
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: fixture
  context:
    cluster: fixture
    user: fixture
current-context: fixture
users:
- name: fixture
  user: {}
`

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte(kubeconfig), 0o600))
	t.Setenv("KUBECONFIG", path)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
}

//nolint:paralleltest // The kubectl config loader reads the process KUBECONFIG.
func TestResourceGeneratorNamespace(t *testing.T) {
	setGeneratorKubeconfig(t)

	for _, testCase := range []struct {
		name          string
		create        func(*kubectl.Client) (*cobra.Command, error)
		args          []string
		kind          string
		wantNamespace string
	}{
		{
			name:          "deployment with long flag",
			create:        (*kubectl.Client).CreateDeploymentCmd,
			args:          []string{"web", "--image=nginx", "--namespace=shop"},
			kind:          "Deployment",
			wantNamespace: "shop",
		},
		{
			name:          "service clusterip with shorthand",
			create:        (*kubectl.Client).CreateServiceCmd,
			args:          []string{"clusterip", "web", "--tcp=80:80", "-n", "shop"},
			kind:          "Service",
			wantNamespace: "shop",
		},
		{
			name:   "deployment without namespace flag",
			create: (*kubectl.Client).CreateDeploymentCmd,
			args:   []string{"web", "--image=nginx"},
			kind:   "Deployment",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			client, output := newTestClient()
			command, err := testCase.create(client)
			require.NoError(t, err)

			command.SetArgs(testCase.args)
			require.NoError(t, command.ExecuteContext(t.Context()))

			var manifest struct {
				Kind     string         `json:"kind"`
				Metadata map[string]any `json:"metadata"`
			}
			require.NoError(t, yaml.Unmarshal(output.Bytes(), &manifest))
			require.Equal(t, testCase.kind, manifest.Kind)
			require.Equal(t, "web", manifest.Metadata["name"])

			if testCase.wantNamespace == "" {
				require.NotContains(t, manifest.Metadata, "namespace")
			} else {
				require.Equal(t, testCase.wantNamespace, manifest.Metadata["namespace"])
			}
		})
	}
}

func TestClusterScopedGeneratorsOmitNamespaceFlag(t *testing.T) {
	t.Parallel()

	for name, create := range map[string]func(*kubectl.Client) (*cobra.Command, error){
		"namespace":          (*kubectl.Client).CreateNamespaceCmd,
		"clusterrole":        (*kubectl.Client).CreateClusterRoleCmd,
		"clusterrolebinding": (*kubectl.Client).CreateClusterRoleBindingCmd,
		"priorityclass":      (*kubectl.Client).CreatePriorityClassCmd,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, _ := newTestClient()
			command, err := create(client)
			require.NoError(t, err)
			require.Nil(t, command.Flag("namespace"))
			require.Nil(t, command.Flags().ShorthandLookup("n"))
		})
	}
}
