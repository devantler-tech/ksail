package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

const testKubeconfigTwoContexts = `apiVersion: v1
kind: Config
current-context: kind-dev
clusters:
- cluster:
    server: https://127.0.0.1:6443
  name: kind-dev
- cluster:
    server: https://127.0.0.1:7443
  name: kind-staging
contexts:
- context:
    cluster: kind-dev
    user: kind-dev
  name: kind-dev
- context:
    cluster: kind-staging
    user: kind-staging
  name: kind-staging
users:
- name: kind-dev
  user: {}
- name: kind-staging
  user: {}
`

const testKubeconfigMultiDistro = `apiVersion: v1
kind: Config
current-context: kind-myapp
clusters:
- cluster:
    server: https://127.0.0.1:6443
  name: kind-myapp
- cluster:
    server: https://127.0.0.1:7443
  name: k3d-myapp
contexts:
- context:
    cluster: kind-myapp
    user: kind-myapp
  name: kind-myapp
- context:
    cluster: k3d-myapp
    user: k3d-myapp
  name: k3d-myapp
users:
- name: kind-myapp
  user: {}
- name: k3d-myapp
  user: {}
`

func newSwitchTestCmd() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{Use: "switch"}

	var buf bytes.Buffer

	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	return cmd, &buf
}

func TestSwitchCmd_HappyPath(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	cmd, buf := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "staging", deps)
	require.NoError(t, err)

	assert.Contains(t, buf.String(),
		"Switched to cluster 'staging' (context: kind-staging)")

	//nolint:gosec // G304: test-controlled path from t.TempDir()
	updatedBytes, err := os.ReadFile(kubeconfigPath)
	require.NoError(t, err)

	config, err := clientcmd.Load(updatedBytes)
	require.NoError(t, err)

	assert.Equal(t, "kind-staging", config.CurrentContext)
}

func TestSwitchCmd_K3sDistribution(t *testing.T) {
	t.Parallel()

	kubeconfig := `apiVersion: v1
kind: Config
current-context: ""
clusters:
- cluster:
    server: https://127.0.0.1:6443
  name: k3d-prod
contexts:
- context:
    cluster: k3d-prod
    user: k3d-prod
  name: k3d-prod
users:
- name: k3d-prod
  user: {}
`

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath, []byte(kubeconfig), 0o600,
	))

	cmd, buf := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "prod", deps)
	require.NoError(t, err)

	assert.Contains(t, buf.String(),
		"context: k3d-prod")

	//nolint:gosec // G304: test-controlled path from t.TempDir()
	updatedBytes, err := os.ReadFile(kubeconfigPath)
	require.NoError(t, err)

	config, err := clientcmd.Load(updatedBytes)
	require.NoError(t, err)

	assert.Equal(t, "k3d-prod", config.CurrentContext)
}

func TestSwitchCmd_TalosDistribution(t *testing.T) {
	t.Parallel()

	kubeconfig := `apiVersion: v1
kind: Config
current-context: ""
clusters:
- cluster:
    server: https://127.0.0.1:6443
  name: talos-cluster
contexts:
- context:
    cluster: talos-cluster
    user: admin@talos-cluster
  name: admin@talos-cluster
users:
- name: admin@talos-cluster
  user: {}
`

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath, []byte(kubeconfig), 0o600,
	))

	cmd, buf := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "talos-cluster", deps)
	require.NoError(t, err)

	assert.Contains(t, buf.String(),
		"context: admin@talos-cluster")

	//nolint:gosec // G304: test-controlled path from t.TempDir()
	updatedBytes, err := os.ReadFile(kubeconfigPath)
	require.NoError(t, err)

	config, err := clientcmd.Load(updatedBytes)
	require.NoError(t, err)

	assert.Equal(t, "admin@talos-cluster", config.CurrentContext)
}

func TestSwitchCmd_ContextNotFound(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	cmd, _ := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "nonexistent", deps)
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrContextNotFound)
	assert.Contains(t, err.Error(), "nonexistent")
	assert.Contains(t, err.Error(), "available contexts")
}

func TestSwitchCmd_AmbiguousCluster(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigMultiDistro),
		0o600,
	))

	cmd, _ := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "myapp", deps)
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrAmbiguousCluster)
	assert.Contains(t, err.Error(), "k3d-myapp")
	assert.Contains(t, err.Error(), "kind-myapp")
}

func TestSwitchCmd_KubeconfigNotFound(t *testing.T) {
	t.Parallel()

	cmd, _ := newSwitchTestCmd()

	deps := cluster.SwitchDeps{
		KubeconfigPath: "/nonexistent/path/kubeconfig",
	}

	err := cluster.HandleSwitchRunE(cmd, "some-cluster", deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read kubeconfig")
}

func TestSwitchCmd_SameContext(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	cmd, buf := newSwitchTestCmd()
	deps := cluster.SwitchDeps{KubeconfigPath: kubeconfigPath}

	err := cluster.HandleSwitchRunE(cmd, "dev", deps)
	require.NoError(t, err)

	assert.Contains(t, buf.String(),
		"Switched to cluster 'dev'")
}

func TestSwitchCmd_InteractivePicker(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	cmd, buf := newSwitchTestCmd()

	deps := cluster.SwitchDeps{
		KubeconfigPath: kubeconfigPath,
		PickCluster: func(_ string, items []string) (string, error) {
			// Simulate user selecting "staging"
			for _, item := range items {
				if item == "staging" {
					return item, nil
				}
			}

			return "", fmt.Errorf("staging not in list: %w", cluster.ErrNoClusters)
		},
	}

	clusterName, err := cluster.ExportPickCluster(cmd, deps)
	require.NoError(t, err)
	assert.Equal(t, "staging", clusterName)

	err = cluster.HandleSwitchRunE(cmd, clusterName, deps)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "Switched to cluster 'staging'")
}

func TestSwitchCmd_InteractivePicker_NoClusters(t *testing.T) {
	t.Parallel()

	// Kubeconfig with no contexts at all: there is nothing to offer.
	kubeconfig := `apiVersion: v1
kind: Config
current-context: ""
clusters: []
contexts: []
users: []
`

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath, []byte(kubeconfig), 0o600,
	))

	cmd, _ := newSwitchTestCmd()

	deps := cluster.SwitchDeps{
		KubeconfigPath: kubeconfigPath,
	}

	_, err := cluster.ExportPickCluster(cmd, deps)
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrNoClusters)
}

// TestSwitchCmd_InteractivePicker_NonTTY verifies the picker fails fast with an
// actionable error when no picker is injected and stdin is not a terminal (the
// go-test environment). This keeps the bubbletea picker from hanging or crashing
// for AI tool clients and CI; clusters exist, so the guard is what trips.
func TestSwitchCmd_InteractivePicker_NonTTY(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath, []byte(testKubeconfigTwoContexts), 0o600,
	))

	cmd, _ := newSwitchTestCmd()

	// No deps.PickCluster injected → default picker path → non-TTY guard.
	// IsTTY is injected false because the go-test stdin may report as a TTY.
	deps := cluster.SwitchDeps{
		KubeconfigPath: kubeconfigPath,
		IsTTY:          func() bool { return false },
	}

	_, err := cluster.ExportPickCluster(cmd, deps)
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrInteractivePickerNoTTY)
}

func TestSwitchCmd_FallbackKubeconfigFromEnv(t *testing.T) {
	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	t.Setenv("KUBECONFIG", kubeconfigPath)

	cmd, buf := newSwitchTestCmd()
	deps := cluster.SwitchDeps{}

	err := cluster.HandleSwitchRunE(cmd, "staging", deps)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "Switched to cluster 'staging'")
}

func TestSwitchCmd_FallbackKubeconfigFromEnv_PickCluster(t *testing.T) {
	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")

	require.NoError(t, os.WriteFile(
		kubeconfigPath,
		[]byte(testKubeconfigTwoContexts),
		0o600,
	))

	t.Setenv("KUBECONFIG", kubeconfigPath)

	cmd, _ := newSwitchTestCmd()
	deps := cluster.SwitchDeps{
		PickCluster: func(_ string, items []string) (string, error) {
			for _, item := range items {
				if item == "staging" {
					return item, nil
				}
			}

			return "", fmt.Errorf("staging not in list: %w", cluster.ErrNoClusters)
		},
	}

	clusterName, err := cluster.ExportPickCluster(cmd, deps)
	require.NoError(t, err)
	assert.Equal(t, "staging", clusterName)
}

// TestSwitchCmd_ProjectKubeconfigWinsOverEnv keeps switch on the file the project names, which is
// the file the other commands read, when a terminal still has another KUBECONFIG.
func TestSwitchCmd_ProjectKubeconfigWinsOverEnv(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	project := filepath.Join(dir, "project-kubeconfig")
	leftover := filepath.Join(dir, "leftover-kubeconfig")

	for _, path := range []string{project, leftover} {
		require.NoError(t, os.WriteFile(path, []byte(testKubeconfigTwoContexts), 0o600))
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(
		"apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n    connection:\n"+
			"      kubeconfig: project-kubeconfig\n"), 0o600))
	t.Setenv("KUBECONFIG", leftover)

	cmd, _ := newSwitchTestCmd()
	require.NoError(t, cluster.HandleSwitchRunE(cmd, "staging", cluster.SwitchDeps{}))

	unchanged, err := os.ReadFile(leftover) //nolint:gosec // The path is in the test's own folder.
	require.NoError(t, err)
	assert.Equal(t, testKubeconfigTwoContexts, string(unchanged))

	switched, err := os.ReadFile(project) //nolint:gosec // The path is in the test's own folder.
	require.NoError(t, err)
	assert.Contains(t, string(switched), "current-context: kind-staging")
}

// TestSwitchCmd_StopsWhenProjectCannotBeLoaded keeps switch from changing the file of KUBECONFIG when
// the project's own choice cannot be read.
func TestSwitchCmd_StopsWhenProjectCannotBeLoaded(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	other := filepath.Join(dir, "other-kubeconfig")
	require.NoError(t, os.WriteFile(other, []byte(testKubeconfigTwoContexts), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "ksail.yaml"), []byte("spec: [not: a: cluster\n"), 0o600,
	))
	t.Setenv("KUBECONFIG", other)

	cmd, _ := newSwitchTestCmd()
	require.ErrorContains(
		t, cluster.HandleSwitchRunE(cmd, "staging", cluster.SwitchDeps{}), "resolve kubeconfig",
	)

	unchanged, err := os.ReadFile(other) //nolint:gosec // The path is in the test's own folder.
	require.NoError(t, err)
	assert.Equal(t, testKubeconfigTwoContexts, string(unchanged))
}

func TestSwitchCmd_FallbackKubeconfigInvalid(t *testing.T) {
	t.Setenv("KUBECONFIG", "/nonexistent/invalid/kubeconfig")

	cmd, _ := newSwitchTestCmd()
	deps := cluster.SwitchDeps{}

	err := cluster.HandleSwitchRunE(cmd, "staging", deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read kubeconfig")
}

func TestSwitchHistory_HandleSwitchRunE_UpdatesHistory(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	var saved []string

	loadFn := func() []string { return saved }
	saveFn := func(name string) {
		seen := map[string]struct{}{name: {}}
		updated := []string{name}

		for _, n := range saved {
			if _, dup := seen[n]; !dup {
				seen[n] = struct{}{}
				updated = append(updated, n)
			}
		}

		saved = updated
	}

	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte(testKubeconfigTwoContexts), 0o600))

	cmd, _ := newSwitchTestCmd()

	// Switch to "dev" then "staging"
	deps := cluster.SwitchDeps{
		KubeconfigPath:      kubeconfigPath,
		LoadSwitchHistory:   loadFn,
		SaveToSwitchHistory: saveFn,
	}

	require.NoError(t, cluster.HandleSwitchRunE(cmd, "dev", deps))
	require.NoError(t, cluster.HandleSwitchRunE(cmd, "staging", deps))

	// "staging" was switched to last, so it should be first.
	require.Len(t, saved, 2)
	assert.Equal(t, "staging", saved[0])
	assert.Equal(t, "dev", saved[1])
}

// errPickerEmptyItems is a sentinel returned by test picker stubs when the
// items list is empty, so regressions produce a clean failure rather than a panic.
var errPickerEmptyItems = errors.New("picker received empty items list")

func TestSwitchHistory_PickerOrdersRecentFirst(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte(testKubeconfigTwoContexts), 0o600))

	cmd, _ := newSwitchTestCmd()

	var pickerItems []string

	deps := cluster.SwitchDeps{
		KubeconfigPath:    kubeconfigPath,
		LoadSwitchHistory: func() []string { return []string{"staging"} },
		PickCluster: func(_ string, items []string) (string, error) {
			pickerItems = items
			if len(items) == 0 {
				return "", errPickerEmptyItems
			}

			return items[0], nil
		},
	}

	_, err := cluster.ExportPickCluster(cmd, deps)
	require.NoError(t, err)

	// "staging" was recently used, so it must appear first.
	require.NotEmpty(t, pickerItems)
	assert.Equal(t, "staging", pickerItems[0])
}

func TestSwitchHistory_RecentNotInKubeconfig(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte(testKubeconfigTwoContexts), 0o600))

	cmd, _ := newSwitchTestCmd()

	// History references a cluster that no longer exists in the kubeconfig.
	var pickerItems []string

	deps := cluster.SwitchDeps{
		KubeconfigPath:    kubeconfigPath,
		LoadSwitchHistory: func() []string { return []string{"deleted-cluster"} },
		PickCluster: func(_ string, items []string) (string, error) {
			pickerItems = items
			if len(items) == 0 {
				return "", errPickerEmptyItems
			}

			return items[0], nil
		},
	}

	_, err := cluster.ExportPickCluster(cmd, deps)
	require.NoError(t, err)

	// "deleted-cluster" must not appear in the picker.
	for _, item := range pickerItems {
		assert.NotEqual(t, "deleted-cluster", item)
	}
}

func TestStripDistributionPrefix_UnknownReturnsEmpty(t *testing.T) {
	t.Parallel()
	assert.Empty(t, cluster.ExportStripDistributionPrefix("unknown-context"))
}

func TestStripDistributionPrefix_EmptyReturnsEmpty(t *testing.T) {
	t.Parallel()
	assert.Empty(t, cluster.ExportStripDistributionPrefix(""))
}

func TestStripDistributionPrefix_K3kReturnsClusterName(t *testing.T) {
	t.Parallel()
	// Nested K3s clusters (k3k operator on the Kubernetes provider) use a "k3k-"
	// context prefix rather than the standalone "k3d-"; they must still be stripped
	// to the bare cluster name so they appear in completion and the picker.
	assert.Equal(t, "nested", cluster.ExportStripDistributionPrefix("k3k-nested"))
}

func TestResolveContextName_K3kNestedK3sResolvesDeterministically(t *testing.T) {
	t.Parallel()

	// Nested K3s clusters (k3k operator on the Kubernetes provider) use a "k3k-"
	// context prefix rather than the standalone "k3d-". The explicit k3k- candidate
	// must win so resolution stays deterministic instead of falling back to substring
	// matching — which would also match the unrelated context below and report the
	// name as ambiguous.
	got, err := cluster.ExportResolveContextName(
		[]string{"k3k-nested", "external-nested-ctx"},
		"nested",
	)

	require.NoError(t, err)
	assert.Equal(t, "k3k-nested", got)
}

// TestSwitchCmd_WarnsAboutIgnoredKeys covers a project whose kubeconfig key is misspelled, so that the
// switch happens in the kubeconfig of KUBECONFIG instead.
func TestSwitchCmd_WarnsAboutIgnoredKeys(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	active := filepath.Join(dir, "active")
	t.Setenv("KUBECONFIG", active)
	require.NoError(t, os.WriteFile(active, []byte(testKubeconfigTwoContexts), 0o600))
	require.NoError(t, os.WriteFile(
		"ksail.yaml", []byte("spec:\n  cluster:\n    connection:\n      kubeconfg: mine\n"), 0o600,
	))

	cmd, buf := newSwitchTestCmd()

	require.NoError(t, cluster.HandleSwitchRunE(cmd, "staging", cluster.SwitchDeps{}))
	assert.Contains(t, buf.String(), "field: spec.cluster.connection.kubeconfg")
	assert.Contains(t, buf.String(), "Switched to cluster 'staging'")
}
