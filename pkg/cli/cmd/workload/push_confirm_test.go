package workload_test

import (
	"cmp"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projectWithUnknownClusters enters a project whose own cluster is not in the kubeconfig. The selected
// cluster deploys from an external registry. The source folder is empty, so a push fails before it sends.
func projectWithUnknownClusters(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)

	cluster := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{
				"apiVersion": "fluxcd.controlplane.io/v1", "kind": "FluxInstance",
				"spec": {"sync": {"url": "oci://registry.invalid/acme/k8s", "ref": "dev"}}
			}`)
		},
	))
	t.Cleanup(cluster.Close)

	kubeconfig := filepath.Join(dir, "kubeconfig")
	t.Setenv("KUBECONFIG", kubeconfig)
	require.NoError(t, os.Mkdir("k8s", 0o750))

	for name, content := range map[string]string{
		"ksail.yaml": "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nmetadata:\n  name: mine\n",
		"kubeconfig": `{apiVersion: v1, kind: Config, current-context: kind-other, users: [],
			clusters: [{name: other, cluster: {server: "` + cluster.URL + `"}}],
			contexts: [{name: kind-other, context: {cluster: other}},
				{name: kind-third, context: {cluster: other}}]}`,
	} {
		require.NoError(t, os.WriteFile(name, []byte(content), 0o600))
	}

	dockerWith(t, container.Summary{ID: "none", Names: []string{"/none"}})
}

// A push asks before it goes to a cluster that may be somebody else's, and stops when nobody answers.
//
//nolint:paralleltest // Uses t.Setenv and t.Chdir.
func TestPushAsksBeforeItUsesAnUnknownCluster(t *testing.T) {
	for name, test := range map[string]struct {
		terminal, pushes bool
		answer           string
		args             []string
		// target is where the push goes, when it is not the selected cluster's registry.
		target string
	}{
		"no terminal":  {},
		"answered no":  {terminal: true, answer: "no\n"},
		"answered yes": {terminal: true, answer: "yes\n", pushes: true},
		"--registry":   {args: []string{"--registry=registry.invalid/acme/k8s"}, pushes: true},
		"named target": {
			args:   []string{"oci://named.invalid/acme/workloads:v1"},
			target: "named.invalid/acme/workloads:v1",
			pushes: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			projectWithUnknownClusters(t)
			t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return test.terminal }))
			t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(test.answer)))

			output, err := runPush(test.args...)

			// There is nothing to push, so every run fails.
			require.Error(t, err)

			if test.pushes {
				require.NotErrorIs(t, err, registryresolver.ErrSelectedClusterUnconfirmed)
				assert.Contains(
					t,
					output,
					"pushing to "+cmp.Or(test.target, "registry.invalid/acme/k8s"),
				)
			} else {
				require.ErrorIs(t, err, registryresolver.ErrSelectedClusterUnconfirmed)
				assert.NotContains(t, output, "pushing to")
			}

			if test.terminal {
				assert.Contains(t, output, `selected cluster "kind-other"`)
			}
		})
	}
}
