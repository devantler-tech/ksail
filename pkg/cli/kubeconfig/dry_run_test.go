package kubeconfig_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

//nolint:paralleltest // directs temporary file creation into t.TempDir
func TestNewDryRunCopyKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)

	execCommand := filepath.Join("plugins", "login")
	saved := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"cluster": {Server: "https://127.0.0.1:6443", CertificateAuthority: "ca.pem"},
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"user": {
				ClientCertificate: "client.pem",
				ClientKey:         "key.pem",
				TokenFile:         "token",
				Exec:              &clientcmdapi.ExecConfig{Command: execCommand},
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"selected": {Cluster: "cluster", AuthInfo: "user", Namespace: "preview"},
		},
		CurrentContext: "selected",
	}
	data, err := clientcmd.Write(saved)
	require.NoError(t, err)

	original := filepath.Join(dir, "kubeconfig")
	before := append([]byte("# original kubeconfig\n"), data...)
	require.NoError(t, os.WriteFile(original, before, 0o600))

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Connection.Kubeconfig = original

	path, cleanup, err := kubeconfig.NewDryRunCopy(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cleanup()) })

	info, err := os.Stat(path)
	require.NoError(t, err)

	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	got, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assertDryRunCopyReferences(t, got, dir, execCommand)

	require.NoError(t, os.WriteFile(path, []byte("refreshed"), 0o600))
	require.NoError(t, cleanup())
	assert.NoDirExists(t, filepath.Dir(path))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	after, err := root.ReadFile("kubeconfig")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func assertDryRunCopyReferences(t *testing.T, got *clientcmdapi.Config, dir, execCommand string) {
	t.Helper()

	assert.Equal(t, "selected", got.CurrentContext)
	require.NotNil(t, got.Contexts["selected"])
	assert.Equal(t, "preview", got.Contexts["selected"].Namespace)

	require.NotNil(t, got.Clusters["cluster"])
	assert.Equal(t, filepath.Join(dir, "ca.pem"), got.Clusters["cluster"].CertificateAuthority)

	user := got.AuthInfos["user"]
	require.NotNil(t, user)
	assert.Equal(t, filepath.Join(dir, "client.pem"), user.ClientCertificate)
	assert.Equal(t, filepath.Join(dir, "key.pem"), user.ClientKey)
	assert.Equal(t, filepath.Join(dir, "token"), user.TokenFile)
	require.NotNil(t, user.Exec)
	assert.Equal(t, filepath.Join(dir, execCommand), user.Exec.Command)
}
