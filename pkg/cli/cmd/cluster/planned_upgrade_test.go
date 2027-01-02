package cluster_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localRegistry serves the tags of one image and returns its reference.
func localRegistry(t *testing.T, tags ...string) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if !strings.HasSuffix(request.URL.Path, "/tags/list") {
				return
			}

			writer.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.NewEncoder(writer).Encode(
				map[string]any{"name": "os", "tags": tags},
			))
		},
	))
	t.Cleanup(server.Close)

	return strings.TrimPrefix(server.URL, "http://") + "/os"
}

// runTalosDryRun runs `cluster update --dry-run` for a Talos cluster on provider.
func runTalosDryRun(
	t *testing.T,
	provider v1alpha1.Provider,
	provisioner *updatableUpgraderFake,
	args ...string,
) (string, string) {
	t.Helper()

	stdout, stderr, err := runTalosUpdate(
		t, provider, provisioner, append([]string{"--dry-run"}, args...)...,
	)
	require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
	assert.Empty(t, provisioner.upgrades, "a dry run upgrades nothing")

	return stdout, stderr
}

// runTalosUpdate runs `cluster update` for a Talos cluster on provider.
func runTalosUpdate(
	t *testing.T,
	provider v1alpha1.Provider,
	provisioner *updatableUpgraderFake,
	args ...string,
) (string, string, error) {
	t.Helper()

	provisioner.running = &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionTalos, Provider: provider, ControlPlanes: 1,
	}

	return executeUpdateCommandIn(t, provisioner, func(dir string) {
		writeFile(t, dir, "ksail.yaml", `apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Talos
    distributionConfig: talos
    provider: `+string(provider)+`
    connection:
      kubeconfig: ./kubeconfig
      context: kind-test
`)

		if provider == v1alpha1.ProviderDocker {
			writeReachableUpdateKubeconfig(
				t,
				dir,
				"kind-test",
				provisioner.current.KubernetesVersion,
			)
		}
	}, args...)
}

func talosUpgrader(image string) *updatableUpgraderFake {
	return &updatableUpgraderFake{
		current: clusterupdate.VersionInfo{
			DistributionVersion: "v1.13.10", KubernetesVersion: "v1.36.0",
		},
		distributionImage: image,
	}
}

// decodeDiff reads the one JSON document a run leaves on stdout.
func decodeDiff(t *testing.T, stdout string) cluster.DiffJSONOutput {
	t.Helper()

	var diff cluster.DiffJSONOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &diff), stdout)

	return diff
}

// A dry run that plans an upgrade must not say that nothing changes (ksail#8542).
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsPlannedDistributionUpgrade(t *testing.T) {
	image := localRegistry(t, "v1.13.10", "v1.13.11", "v1.14.6")

	stdout, _ := runTalosDryRun(t, v1alpha1.ProviderHetzner, talosUpgrader(image))
	assert.NotContains(t, stdout, "No changes detected")
	assert.Regexp(t,
		`distribution\.version +v1\.13\.10 +v1\.14\.6 \(2 steps\) +.*reboot-required`, stdout)

	stdout, _ = runTalosDryRun(
		t, v1alpha1.ProviderHetzner, talosUpgrader(image), "--output", "json",
	)
	diff := decodeDiff(t, stdout)
	assert.Equal(t, 1, diff.TotalChanges)
	require.Len(t, diff.RebootRequired, 1)
	assert.Equal(t, "distribution.version", diff.RebootRequired[0].Field)
	assert.Equal(t, "v1.13.10", diff.RebootRequired[0].OldValue)
	assert.Equal(t, "v1.14.6", diff.RebootRequired[0].NewValue)
	assert.Contains(t, stdout, `"steps": 2`)
}

//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsNoChangesAtTheNewestVersion(t *testing.T) {
	image := localRegistry(t, "v1.13.9", "v1.13.10")

	stdout, _ := runTalosDryRun(t, v1alpha1.ProviderHetzner, talosUpgrader(image))
	assert.Contains(t, stdout, "No changes detected")

	stdout, _ = runTalosDryRun(
		t, v1alpha1.ProviderHetzner, talosUpgrader(image), "--output", "json",
	)
	assert.Zero(t, decodeDiff(t, stdout).TotalChanges)
}

// Talos in Docker gets a new version by recreating the cluster, which also decides the
// Kubernetes version.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsPlannedRecreation(t *testing.T) {
	image := localRegistry(t, "v1.13.10", "v1.13.11", "v1.14.6")

	stdout, _ := runTalosDryRun(
		t, v1alpha1.ProviderDocker, talosUpgrader(image), "--output", "json",
	)
	diff := decodeDiff(t, stdout)
	assert.True(t, diff.RequiresConfirmation)
	require.Len(t, diff.RecreateRequired, 2, "Talos, and the Kubernetes version it brings")
	assert.Equal(t, "distribution.version", diff.RecreateRequired[0].Field)
	assert.Equal(t, "v1.14.6", diff.RecreateRequired[0].NewValue)

	for _, change := range diff.RecreateRequired {
		assert.Equal(t, 1, change.Steps, change.Field)
	}
}

//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsPinnedUpgradeOnce(t *testing.T) {
	provisioner := talosUpgrader("")
	provisioner.distributionPin = "v1.14.6"
	provisioner.diff = &clusterupdate.UpdateResult{InPlaceChanges: []clusterupdate.Change{{
		Field: "cluster.talos.version", OldValue: "v1.13.10", NewValue: "v1.14.6",
		Category: clusterupdate.ChangeCategoryInPlace,
	}}}

	stdout, _ := runTalosDryRun(
		t, v1alpha1.ProviderHetzner, provisioner, "--output", "json",
	)
	diff := decodeDiff(t, stdout)
	assert.Equal(t, 1, diff.TotalChanges)
	require.Len(t, diff.RebootRequired, 1)
	assert.Equal(t, "distribution.version", diff.RebootRequired[0].Field)
}

//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsPlannedKubernetesUpgrade(t *testing.T) {
	provisioner := talosUpgrader("")
	provisioner.kubernetesImage = localRegistry(t, "v1.36.0", "v1.36.8", "v1.37.1")

	stdout, _ := runTalosDryRun(
		t, v1alpha1.ProviderHetzner, provisioner, "--output", "json",
	)
	diff := decodeDiff(t, stdout)
	assert.Equal(t, 1, diff.TotalChanges)
	require.Len(t, diff.InPlaceChanges, 1)
	assert.Equal(t, "kubernetes.version", diff.InPlaceChanges[0].Field)
	assert.Equal(t, "v1.37.1", diff.InPlaceChanges[0].NewValue)
}

// A pinned Kubernetes upgrade also changes the images in the servers' settings. That is the same
// change, but a patch in the same run is another one (ksail#9229).
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsPinnedKubernetesUpgradeOnce(t *testing.T) {
	images := []string{"cluster.apiServer.image", "machine.kubelet.image"}

	for _, left := range [][]string{{}, {"machine.sysctls"}} {
		settings := append(slices.Clone(images), left...)
		provisioner := talosUpgrader("")
		provisioner.diff = &clusterupdate.UpdateResult{InPlaceChanges: []clusterupdate.Change{{
			Field: "machine.config", OldValue: "sha256:old", NewValue: "sha256:new",
			Category:                       clusterupdate.ChangeCategoryInPlace,
			ChangedSettings:                &settings,
			SettingsAfterKubernetesUpgrade: &left,
		}}}

		stdout, _ := runTalosDryRun(
			t, v1alpha1.ProviderHetzner, provisioner,
			"--kubernetes-version", "v1.36.8", "--output", "json",
		)
		diff := decodeDiff(t, stdout)
		assert.Equal(t, 1+len(left), diff.TotalChanges, stdout)
		require.Len(t, diff.InPlaceChanges, 1+len(left))
		assert.Equal(t, "kubernetes.version", diff.InPlaceChanges[len(left)].Field)

		if len(left) > 0 {
			assert.Equal(t, "machine.config", diff.InPlaceChanges[0].Field)
			assert.Equal(t, left, *diff.InPlaceChanges[0].ChangedSettings)
		}
	}
}

// A changed boot image reboots the nodes at an unchanged version.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDryRunReportsChangedBootImage(t *testing.T) {
	provisioner := talosUpgrader("")
	provisioner.distributionPin = "v1.13.10"
	provisioner.imageChanged = true

	stdout, _ := runTalosDryRun(
		t, v1alpha1.ProviderHetzner, provisioner, "--output", "json",
	)
	diff := decodeDiff(t, stdout)
	require.Len(t, diff.RebootRequired, 1)
	assert.Equal(t, "distribution.image", diff.RebootRequired[0].Field)
}
