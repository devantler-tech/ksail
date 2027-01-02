package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// Nothing is left to ask about when every listed server is gone already, for example because
// the user deleted it.
func TestPlannedServerReplacementWithoutServers(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)
	fixture.set(func() { fixture.servers = []int{3} })

	assert.Empty(t, fixture.planned(t, configs))
	require.NoError(t, fixture.updateAgreedTo(t, configs, nil))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// The command asks before servers are deleted that no setting mentions.
func TestPlannedServerReplacement(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)

	assert.Equal(t, []string{"pool-2", "pool-3"}, fixture.planned(t, configs),
		"an earlier update left a server, and another change would start over")

	fixture.set(func() { fixture.removedPool = []int{2} })
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Empty(t, fixture.planned(t, configs), "servers of a removed pool are left alone")

	fixture.set(func() { fixture.removedPool = nil })
	assert.NotEmpty(t, fixture.planned(t, configs), "the pool is configured again")

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Empty(t, fixture.planned(t, configs), "every server is replaced")
}

// Only the saved template of new servers has another disk encryption. No node differs, so the
// plan has to name the servers itself.
func TestPlannedServerReplacementForTemplateAlone(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)

	assert.Empty(t, fixture.planned(t, patchedConfigs(t, "machine:\n  sysctls:\n    a.b: \"1\"\n")))
	assert.Equal(t, []string{"pool-1", "pool-2"}, fixture.planned(t, encryptedConfigs(t)))
}

// Settings that would replace servers nobody agreed to are refused before they are saved.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestReplacementNobodyAgreedToIsNotSaved(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := encryptedConfigs(t)

	for name, agreed := range map[string][]string{
		"none": nil, "one of two": {"pool-1"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := startedWithServers(t, 1, 2)

			err := fixture.updateAgreedTo(t, configs, inPlaceDiff(), agreed...)
			require.ErrorIs(t, err, talosprovisioner.ErrServerReplacementNotAgreed)
			assert.Empty(t, fixture.deletedServers())
			assert.Empty(t, fixture.mark(t))
			assert.Equal(t, []string{"pool-1", "pool-2"}, fixture.planned(t, configs),
				"the settings were not saved")

			require.NoError(t, fixture.updateAgreedTo(
				t, configs, inPlaceDiff(), fixture.planned(t, configs)...,
			))
			assert.Equal(t, []int{1, 2}, fixture.deletedServers())
		})
	}
}

// The plan that the command shows names the servers in an entry that would mean "replace every
// server" if an update step acted on it. It must not, or a server that joined later is deleted too.
func TestServersNamedInThePlanDoNotAllowOthers(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	shown := clusterupdate.NewEmptyUpdateResult()
	shown.RollingRecreate = append(shown.RollingRecreate, clusterupdate.Change{
		Field:    "autoscaler.servers",
		OldValue: "pool-1",
		Category: clusterupdate.ChangeCategoryRollingRecreate,
	})
	require.True(t, talosprovisioner.AutoscalerRecycleRequiredForTest(shown, false))

	server := fipUpdateTestServerWithServers(t, false, &fipUpdateCalls{},
		fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON)
	provisioner := newFloatingIPTestProvisioner(t, v1alpha1.OptionsHetzner{
		ControlPlaneServerType: "cx22",
		WorkerServerType:       "cx22",
	}).WithInfraProvider(newFipUpdateProvider(server.URL))
	running := provisioner.TalosConfigsForTest()
	provisioner.WithNodeConfigFetcherForTest(
		func(context.Context, string) (talosconfig.Provider, error) {
			return running.ControlPlane(), nil
		},
	)

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}

	diff, err := provisioner.UpdateDiffForTest(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
		clusterupdate.UpdateOptions{AllowRollingRecreate: true, Planned: shown})
	require.NoError(t, err)

	fixture := startedWithServers(t, 1, 2)

	err = fixture.updateAgreedTo(t, encryptedConfigs(t), diff, "pool-1")
	require.ErrorIs(t, err, talosprovisioner.ErrServerReplacementNotAgreed)
	assert.Empty(t, fixture.deletedServers())
}

// Servers an earlier update left, or a restored pool brings back, need an answer as well.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestUnfinishedReplacementNobodyAgreedTo(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)

	for name, annotations := range map[string]map[string]string{
		"every server":  {recyclePendingAnnotation: "all"},
		"listed":        {recyclePendingAnnotation: "2"},
		"restored pool": {recycleRemovedPoolsAnnotation: "2"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRecycleMarkFixture(t)
			require.NoError(t, fixture.update(t, configs, nil))
			fixture.set(func() { fixture.servers = []int{1, 2} })
			fixture.changeSecret(
				t,
				func(secret *corev1.Secret) { secret.Annotations = annotations },
			)

			err := fixture.updateAgreedTo(t, configs, nil, "pool-1")
			require.ErrorIs(t, err, talosprovisioner.ErrServerReplacementNotAgreed)
			assert.Empty(t, fixture.deletedServers(), "not even the server that was agreed to")
			assert.NotEmpty(t, fixture.mark(t), "a later update still has to ask")
		})
	}
}

// Another update marks servers after this one asked. Its answer does not cover them.
func TestReplacementMarkedAfterTheAnswer(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := newRecycleMarkFixture(t)
	configs := loadConfigs(t)
	require.NoError(t, fixture.update(t, configs, nil))
	fixture.set(func() { fixture.servers = []int{1, 2} })

	planned := fixture.planned(t, configs)
	require.Empty(t, planned)

	fixture.changeSecret(t, func(secret *corev1.Secret) {
		secret.Annotations = map[string]string{recyclePendingAnnotation: "all"}
	})

	err := fixture.updateAgreedTo(t, configs, nil, planned...)
	require.ErrorIs(t, err, talosprovisioner.ErrServerReplacementNotAgreed)
	assert.Empty(t, fixture.deletedServers())
}

// Another update saves other settings, such as a pool less, or another list while servers are
// replaced. The servers that are left may no longer be deleted.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestReplacementStopsWhenAnotherUpdateInterferes(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	for name, change := range map[string]func(*corev1.Secret){
		"settings": func(secret *corev1.Secret) { secret.Data["other"] = []byte("settings") },
		"list": func(secret *corev1.Secret) {
			secret.Annotations[recyclePendingAnnotation] = "all"
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := startedWithServers(t, 1, 2)
			fixture.set(func() {
				fixture.onDelete = func(int) { fixture.changeSecret(t, change) }
			})

			err := fixture.update(t, loadConfigs(t), newServersDiff())
			require.ErrorContains(t, err, "changed while its servers were replaced")
			assert.Equal(t, []int{1}, fixture.deletedServers())
		})
	}
}
