package kubeconfighook_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfighook"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	omniContext  = "admin@talos-default"
	otherContext = "kind-other"
)

// addContext adds a context with a cluster and a user of the same name.
func addContext(cfg *clientcmdapi.Config, name, server, token string) {
	cfg.Clusters[name] = &clientcmdapi.Cluster{Server: server}
	cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: token}
	cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
}

// TestSaveRefreshedKubeconfig_KeepsTheSelectedCluster checks that new Omni credentials do not send
// kubectl to the Omni cluster when the user selected another one (#9236).
func TestSaveRefreshedKubeconfig_KeepsTheSelectedCluster(t *testing.T) {
	t.Parallel()

	fetched := clientcmdapi.NewConfig()
	fetched.CurrentContext = "omni-generated"
	addContext(fetched, "omni-generated", "https://omni.example.test", "new")

	data, err := clientcmd.Write(*fetched)
	require.NoError(t, err)

	for name, test := range map[string]struct{ selected, want string }{
		"another cluster is selected": {selected: otherContext, want: otherContext},
		"nothing is selected":         {want: omniContext},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "kubeconfig")
			existing := clientcmdapi.NewConfig()
			existing.CurrentContext = test.selected
			addContext(existing, otherContext, "https://127.0.0.1:6443", "other")
			require.NoError(t, clientcmd.WriteToFile(*existing, path))

			require.NoError(
				t, kubeconfighook.SaveRefreshedKubeconfigForTest(data, omniContext, path),
			)

			saved, err := clientcmd.LoadFromFile(path)
			require.NoError(t, err)
			assert.Equal(t, test.want, saved.CurrentContext)
			assert.Contains(t, saved.Contexts, otherContext)
			require.Contains(t, saved.Contexts, omniContext)
			assert.Equal(t, "new", saved.AuthInfos[saved.Contexts[omniContext].AuthInfo].Token)
		})
	}
}

// TestMaybeRefreshOmniKubeconfig_ChecksItsOwnCluster checks the credentials of the project's cluster
// when ksail.yaml names no context. A refresh keeps the selection, so checking the selected cluster
// would fetch again before every command once that one's token has expired.
func TestMaybeRefreshOmniKubeconfig_ChecksItsOwnCluster(t *testing.T) {
	valid := makeJWT(t, time.Now().Add(time.Hour).Unix())
	expired := makeJWT(t, time.Now().Add(-time.Hour).Unix())

	// Accepts every token, so only the expiry time and the selection decide.
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(`{"major":"1","minor":"35"}`))
		}),
	)
	t.Cleanup(server.Close)

	for name, test := range map[string]struct {
		omniToken, otherToken string
		selected              string
		withoutOmni           bool
		wantRefresh           bool
	}{
		"only the selected cluster's token expired": {
			selected: otherContext, omniToken: valid, otherToken: expired,
		},
		"only its own token expired": {
			selected: otherContext, omniToken: expired, otherToken: valid, wantRefresh: true,
		},
		"no entry of its own, selected token valid": {
			selected: otherContext, otherToken: valid, withoutOmni: true,
		},
		// The refresh is what selects the project's cluster again.
		"nothing is selected": {omniToken: valid, otherToken: valid, wantRefresh: true},
		"the selected context is gone": {
			selected: "deleted", omniToken: valid, otherToken: valid, wantRefresh: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Without credentials an attempted refresh fails, and the warning shows that it was tried.
			t.Setenv("OMNI_ENDPOINT", "")
			t.Setenv("OMNI_SERVICE_ACCOUNT_KEY", "")

			existing := clientcmdapi.NewConfig()
			existing.CurrentContext = test.selected
			addContext(existing, otherContext, server.URL, test.otherToken)

			if !test.withoutOmni {
				addContext(existing, omniContext, server.URL, test.omniToken)
			}

			out := runHook(t, existing)

			if test.wantRefresh {
				assert.Contains(t, out, "failed to refresh Omni kubeconfig")
			} else {
				assert.Empty(t, out)
			}
		})
	}
}

// runHook runs the hook in a new Omni project with the given kubeconfig and returns its output.
func runHook(t *testing.T, existing *clientcmdapi.Config) string {
	t.Helper()

	dir := t.TempDir()

	hookConfigDiscoveryMu.Lock()
	t.Cleanup(hookConfigDiscoveryMu.Unlock)

	t.Chdir(dir)

	path := filepath.Join(dir, "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*existing, path))

	writeOmniProject(t, dir, path)

	var out bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	kubeconfighook.MaybeRefreshOmniKubeconfig(cmd)

	return out.String()
}

// writeOmniProject writes a project for an Omni cluster that names no context, so its cluster has the
// default name.
func writeOmniProject(t *testing.T, dir, kubeconfigPath string) {
	t.Helper()

	ksailYAML := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Talos\n" +
		"    provider: Omni\n" +
		"    connection:\n" +
		"      kubeconfig: " + kubeconfigPath + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(ksailYAML), 0o600))
}
