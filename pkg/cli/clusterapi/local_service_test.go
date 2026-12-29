package clusterapi_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/testutil/rootcheck"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/clusterapi"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/scaffolder"
	"github.com/devantler-tech/ksail/v7/pkg/svc/clusterdiscovery"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/svc/eksidentity"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/devantler-tech/ksail/v7/pkg/webui/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// eventuallyTimeout only bounds waits for something that is expected to happen, so a passing
	// test never spends it. It is generous because the coverage job runs every package at once on
	// a shared runner, where background work can wait a long time for its turn.
	eventuallyTimeout = 30 * time.Second
	eventuallyTick    = 10 * time.Millisecond

	// devClusterName is the discovered-cluster name shared by the List tests.
	devClusterName = "dev"

	// testEKSRegion is the region the EKS capacity-snapshot tests save and load under.
	testEKSRegion = "eu-north-1"
)

// Static sentinel errors used to drive provisioner failures in tests (err113 forbids inline
// errors.New at the call site).
var (
	errSimulatedCreateFailure = errors.New("simulated create failure")
	errSimulatedDeleteFailure = errors.New("docker refused to remove container")
)

// TestGuardedLifecycleBoundsDetachedLockWait verifies background jobs leave contention promptly.
func TestGuardedLifecycleBoundsDetachedLockWait(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	service := newTestService(nil)
	service.SetEKSLifecycleLockTimeoutForTest(25 * time.Millisecond)

	result := make(chan error, 1)
	finished := make(chan struct{})

	require.NoError(t, state.WithEKSLifecycleLock(t.Context(), "demo", func() error {
		t.Cleanup(func() { <-finished })

		go func() {
			defer close(finished)

			result <- service.RunGuardedProvisionerForTest(context.WithoutCancel(t.Context()), "demo",
				v1alpha1.Spec{Cluster: v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionEKS}},
				func(context.Context, clusterprovisioner.Provisioner) error { return nil })
		}()

		select {
		case err := <-result:
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(time.Second):
			t.Error("detached lifecycle did not bound lock acquisition")
		}

		return nil
	}))
}

// TestGuardedLifecycleKeepsOperationContext verifies acquisition deadlines do not cancel cloud work.
func TestGuardedLifecycleKeepsOperationContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	service := newTestService(nil)
	service.SetEKSLifecycleLockTimeoutForTest(100 * time.Millisecond)

	ctx := context.WithoutCancel(t.Context())
	err := service.RunGuardedProvisionerForTest(ctx, "demo",
		v1alpha1.Spec{Cluster: v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionEKS}},
		func(actionCtx context.Context, _ clusterprovisioner.Provisioner) error {
			_, hasDeadline := actionCtx.Deadline()
			assert.False(t, hasDeadline, "the action must keep the detached lifecycle context")
			time.Sleep(150 * time.Millisecond)

			return actionCtx.Err()
		})
	require.NoError(t, err)
}

//nolint:paralleltest // subtests share the parent's temporary HOME.
func TestGuardedLifecycleWaitsForEKSStateOwnership(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	service := newTestService(nil)

	for _, distribution := range []v1alpha1.Distribution{v1alpha1.DistributionEKS, v1alpha1.DistributionVanilla} {
		t.Run(string(distribution), func(t *testing.T) {
			called := false

			err := state.WithEKSLifecycleLock(t.Context(), "demo", func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()

				return service.RunGuardedProvisionerForTest(ctx, "demo", v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{Distribution: distribution},
				}, func(context.Context, clusterprovisioner.Provisioner) error {
					called = true

					return nil
				})
			})
			if distribution == v1alpha1.DistributionEKS {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.False(t, called, "the local API must join the CLI's state lock")
			} else {
				require.NoError(t, err)
				assert.True(t, called, "non-EKS lifecycles do not share the EKS lock")
			}
		})
	}
}

// fakeProvisioner is an in-memory clusterprovisioner.Provisioner. Its List reflects the clusters it
// has created and not yet deleted, so the Service's live enumeration behaves like a real provider.
// Optional gates let tests hold Create/Delete in-flight to observe intermediate phases.
type fakeProvisioner struct {
	mu         sync.Mutex
	clusters   []string
	createGate chan struct{}
	deleteGate chan struct{}
	startGate  chan struct{}
	stopGate   chan struct{}
	createErr  error
	deleteErr  error
	startErr   error
	stopErr    error
	created    []string
	deleted    []string
	started    []string
	stopped    []string
	listErr    error
}

func (f *fakeProvisioner) Create(_ context.Context, name string) error {
	if f.createGate != nil {
		<-f.createGate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, name)

	if f.createErr != nil {
		return f.createErr
	}

	f.clusters = append(f.clusters, name)

	return nil
}

func (f *fakeProvisioner) Delete(_ context.Context, name string) error {
	if f.deleteGate != nil {
		<-f.deleteGate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.deleted = append(f.deleted, name)

	if f.deleteErr != nil {
		return f.deleteErr
	}

	// Mirror the real provisioners (e.g. Kind): deleting a cluster that does not exist returns
	// ErrClusterNotFound rather than silently succeeding.
	if !slices.Contains(f.clusters, name) {
		return clustererr.ErrClusterNotFound
	}

	f.clusters = slices.DeleteFunc(f.clusters, func(existing string) bool {
		return existing == name
	})

	return nil
}

func (f *fakeProvisioner) List(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.clusters), f.listErr
}

func (f *fakeProvisioner) Start(_ context.Context, name string) error {
	if f.startGate != nil {
		<-f.startGate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.started = append(f.started, name)

	return f.startErr
}

func (f *fakeProvisioner) Stop(_ context.Context, name string) error {
	if f.stopGate != nil {
		<-f.stopGate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.stopped = append(f.stopped, name)

	return f.stopErr
}

func (f *fakeProvisioner) Exists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Contains(f.clusters, name), nil
}

func (f *fakeProvisioner) startedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.started)
}

func (f *fakeProvisioner) stoppedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.stopped)
}

func (f *fakeProvisioner) createdNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.created)
}

func (f *fakeProvisioner) deletedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.deleted)
}

type fakeFactory struct {
	provisioner clusterprovisioner.Provisioner
}

func (f fakeFactory) Create(
	_ context.Context,
	_ *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return f.provisioner, nil, nil
}

// WithEKSMutationGuard satisfies the guard-carrying interface an EKS mutation requires. The fake
// ignores the guard because it never reaches AWS; refusing to carry one would fail the mutation.
func (f fakeFactory) WithEKSMutationGuard(
	_ *credentials.AWSResolution,
	_ eksidentity.Verifier,
) clusterprovisioner.Factory {
	return f
}

// newTestService wires a Service whose factory routes each distribution to a supplied provisioner.
// Distributions without an entry get a shared empty provisioner.
func newTestService(byDistribution map[v1alpha1.Distribution]*fakeProvisioner) *clusterapi.Service {
	empty := &fakeProvisioner{}

	return clusterapi.NewTestService(func(
		cluster *v1alpha1.Cluster,
	) (clusterprovisioner.Factory, error) {
		distribution := cluster.Spec.Cluster.Distribution

		provisioner, ok := byDistribution[distribution]
		if !ok {
			provisioner = empty
		}

		return fakeFactory{provisioner: provisioner}, nil
	})
}

func clusterFor(name string, distribution v1alpha1.Distribution) *v1alpha1.Cluster {
	cluster := &v1alpha1.Cluster{}
	cluster.Name = name
	cluster.Spec.Cluster.Distribution = distribution

	return cluster
}

func phaseOf(list *v1alpha1.ClusterList, name string) (v1alpha1.ClusterPhase, bool) {
	for i := range list.Items {
		if list.Items[i].Name == name {
			return list.Items[i].Status.Phase, true
		}
	}

	return "", false
}

// requireEventuallyPhase waits for a cluster to reach a phase. Create and Delete are asynchronous, so
// a test that stops at the call has not observed the operation — and, because the service writes
// state under HOME, one that returns while a goroutine is still running lets that write land after
// t.Setenv and t.TempDir have unwound, i.e. under the real home directory.
func requireEventuallyPhase(
	t *testing.T,
	service *clusterapi.Service,
	name string,
	want v1alpha1.ClusterPhase,
) {
	t.Helper()

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, name)

		return ok && phase == want
	}, eventuallyTimeout, eventuallyTick)
}

func TestListMapsExistingClusters(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	got := list.Items[0]
	assert.Equal(t, devClusterName, got.Name)
	assert.Equal(t, "default", got.Namespace)
	assert.Equal(t, v1alpha1.DistributionVanilla, got.Spec.Cluster.Distribution)
	assert.Equal(t, v1alpha1.ProviderDocker, got.Spec.Cluster.Provider)
	assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
}

// TestListReportsStoppedClusterAsNotReady guards 5.7: a discovered Docker cluster whose run-state is
// Stopped reports the ClusterPhaseStopped phase (so the web UI renders it distinctly, not green) and
// also carries the backward-compatible Ready=False/reason=Stopped condition for consumers predating
// the Stopped phase value.
func TestListReportsStoppedClusterAsNotReady(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})
	service.SetDockerStatusForTest(func(
		context.Context, v1alpha1.Distribution, string,
	) clusterdiscovery.RunState {
		return clusterdiscovery.RunStateStopped
	})

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	got := list.Items[0]
	assert.Equal(t, v1alpha1.ClusterPhaseStopped, got.Status.Phase,
		"a stopped cluster reports the Stopped phase, not Ready")

	conditions := conditionsOf(list, devClusterName)
	require.Len(t, conditions, 1)
	assert.Equal(t, "Ready", conditions[0].Type)
	assert.Equal(t, metav1.ConditionFalse, conditions[0].Status)
	assert.Equal(t, "Stopped", conditions[0].Reason)
}

// TestListReportsRunningClusterAsReady pins that an explicitly-running run-state keeps the cluster
// Ready with no synthetic condition (the common case must be unchanged by the stopped handling).
func TestListReportsRunningClusterAsReady(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})
	service.SetDockerStatusForTest(func(
		context.Context, v1alpha1.Distribution, string,
	) clusterdiscovery.RunState {
		return clusterdiscovery.RunStateRunning
	})

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	assert.Equal(t, v1alpha1.ClusterPhaseReady, list.Items[0].Status.Phase)
	assert.Empty(t, conditionsOf(list, devClusterName))
}

// TestListReportsEndpointFromKubeconfig guards the local status enrichment: a discovered cluster
// whose kubeconfig context is detectable by name must report that context's API server URL as
// status.endpoint, so the web UI's Status card shows a real endpoint on the local surface.
func TestListReportsEndpointFromKubeconfig(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: kind-dev
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: kind-dev
  context:
    cluster: kind-dev
    user: kind-dev
users:
- name: kind-dev
  user: {}
`), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.Equal(t, "https://127.0.0.1:6443", list.Items[0].Status.Endpoint)
}

// TestListWithoutKubeconfigLeavesEndpointEmpty covers the best-effort path: no kubeconfig means no
// endpoint, never an error.
func TestListWithoutKubeconfigLeavesEndpointEmpty(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.Empty(t, list.Items[0].Status.Endpoint)
}

func TestListEmptyReturnsNonNilItems(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	list, err := service.List(context.Background())
	require.NoError(t, err)
	assert.NotNil(t, list.Items)
	assert.Empty(t, list.Items)
}

func TestCreateIsAsyncAndTransitionsToReady(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	provisioner := &fakeProvisioner{createGate: gate}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: provisioner,
	})

	created, err := service.Create(
		context.Background(),
		clusterFor("new", v1alpha1.DistributionVCluster),
	)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.ClusterPhaseProvisioning, created.Status.Phase)

	// While the create goroutine is gated, the cluster reports Provisioning.
	list, err := service.List(context.Background())
	require.NoError(t, err)

	phase, ok := phaseOf(list, "new")
	require.True(t, ok)
	assert.Equal(t, v1alpha1.ClusterPhaseProvisioning, phase)

	close(gate)

	require.Eventually(t, func() bool {
		current, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		readyPhase, found := phaseOf(current, "new")

		return found && readyPhase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	assert.Equal(t, []string{"new"}, provisioner.createdNames())
}

func TestDeleteIsAsyncAndRemovesCluster(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	provisioner := &fakeProvisioner{clusters: []string{"old"}, deleteGate: gate}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: provisioner,
	})

	require.NoError(t, service.Delete(context.Background(), "default", "old"))

	// While the delete goroutine is gated, the cluster reports Deleting.
	list, err := service.List(context.Background())
	require.NoError(t, err)

	phase, ok := phaseOf(list, "old")
	require.True(t, ok)
	assert.Equal(t, v1alpha1.ClusterPhaseDeleting, phase)

	close(gate)

	require.Eventually(t, func() bool {
		current, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		_, present := phaseOf(current, "old")

		return !present
	}, eventuallyTimeout, eventuallyTick)

	assert.Equal(t, []string{"old"}, provisioner.deletedNames())
}

func TestDeleteEKSClearsPersistedOwnershipAndCapacityState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "old-eks"

	provisioner := &fakeProvisioner{}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	require.NoError(t, state.SaveClusterSpec(clusterName, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))
	saveEKSCapacitySnapshot(t, clusterName)

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		_, specErr := state.LoadClusterSpec(clusterName)
		_, capacityErr := state.LoadEKSNodegroupState(clusterName, testEKSRegion)

		return errors.Is(specErr, state.ErrStateNotFound) &&
			errors.Is(capacityErr, state.ErrEKSNodegroupStateNotFound)
	}, eventuallyTimeout, eventuallyTick)
}

func TestDeleteEKSRejectsOverlappingCreate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "creating-eks"

	createGate := make(chan struct{})
	provisioner := &fakeProvisioner{createGate: createGate}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)

	err = service.Delete(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrAlreadyExists)
	assert.Empty(t, provisioner.deletedNames())

	close(createGate)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	persisted, loadErr := state.LoadClusterSpec(clusterName)
	require.NoError(t, loadErr)
	assert.Equal(t, v1alpha1.DistributionEKS, persisted.Distribution)
	assert.Equal(t, v1alpha1.ProviderAWS, persisted.Provider)
}

func TestLifecycleRejectsOverlappingOperation(t *testing.T) {
	t.Parallel()

	const clusterName = "busy"

	stopGate := make(chan struct{})
	provisioner := &fakeProvisioner{clusters: []string{clusterName}, stopGate: stopGate}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: provisioner,
	})

	require.NoError(t, service.Stop(context.Background(), "default", clusterName))
	err := service.Start(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrAlreadyExists)
	assert.Empty(t, provisioner.startedNames())

	close(stopGate)
	require.Eventually(t, func() bool {
		return slices.Equal(provisioner.stoppedNames(), []string{clusterName})
	}, eventuallyTimeout, eventuallyTick)
}

func TestDeleteEKSFailurePreservesPersistedOwnershipAndCapacityState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "stuck-eks"

	provisioner := &fakeProvisioner{deleteErr: errSimulatedDeleteFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)
	saveEKSCapacitySnapshot(t, clusterName)

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	_, specErr := state.LoadClusterSpec(clusterName)
	require.NoError(t, specErr)

	_, capacityErr := state.LoadEKSNodegroupState(clusterName, testEKSRegion)
	require.NoError(t, capacityErr)
}

// saveEKSCapacitySnapshot writes a stop-time capacity snapshot for the cluster in the region the
// EKS delete tests use, so a test can assert whether deletion cleaned it up.
func saveEKSCapacitySnapshot(t *testing.T, clusterName string) {
	t.Helper()

	require.NoError(t, state.SaveEKSNodegroupState(clusterName, testEKSRegion,
		&state.EKSNodegroupState{
			Version:     state.EKSNodegroupStateVersion,
			ClusterName: clusterName,
			Region:      testEKSRegion,
			Nodegroups: []state.EKSNodegroupCapacity{
				{Name: "workers", DesiredCapacity: 2, MinSize: 1, MaxSize: 3},
			},
		}))
}

// TestDeleteEKSClearsJobWhenOnlyLocalStateCleanupFails covers the split between the cloud
// operation and local bookkeeping: once the EKS cluster is actually gone, a failure to remove the
// local state directory (read-only home, permissions) must not pin the job Failed. That would leave
// an undismissable row in the web UI for a cluster that no longer exists — the very trap the
// idempotent-delete behaviour exists to avoid. The cleanup failure is a warning, not a job failure.
func TestDeleteEKSClearsJobWhenOnlyLocalStateCleanupFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	const clusterName = "cleanup-fails"

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: {},
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	// Force local state cleanup to fail deterministically while leaving the state itself readable:
	// dropping write permission on the parent directory keeps the ownership state loadable (delete
	// binds its target from it) but makes removing the cluster's state directory fail. Blanking HOME
	// would instead make the state unreadable, which the EKS mutation guard rejects up front — a
	// different failure than the cleanup-only one this test pins.
	if rootcheck.IsRootUser() {
		t.Skip("root bypasses directory permissions, so cleanup cannot be made to fail")
	}

	clustersDir := filepath.Join(home, ".ksail", "clusters")
	//nolint:gosec // 0500 is a directory mode: it keeps the state readable while removing write.
	require.NoError(t, os.Chmod(clustersDir, 0o500))

	t.Cleanup(func() {
		//nolint:gosec // 0700 is a directory mode: restores write so TempDir cleanup can remove it.
		_ = os.Chmod(clustersDir, 0o700)
	})

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		_, found := phaseOf(list, clusterName)

		return !found
	}, eventuallyTimeout, eventuallyTick)
}

// TestDeleteClearsFailedClusterWithNoUnderlyingCluster reproduces the bug where a cluster left in
// the Failed phase by a failed create could never be removed from the web UI: deleting it called
// the provisioner's Delete, which returned ErrClusterNotFound (there is no cluster to delete), and
// the entry was pinned Failed forever. Deleting must instead be idempotent and clear the entry.
func TestDeleteClearsFailedClusterWithNoUnderlyingCluster(t *testing.T) {
	t.Parallel()

	// createErr makes the background create fail, leaving "broken" tracked as Failed with no live
	// cluster behind it (List/Exists report it absent, exactly like a half-finished Kind create).
	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor("broken", v1alpha1.DistributionVanilla),
	)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, "broken")

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	// Deleting the Failed cluster must clear it from the list, not re-pin it as Failed.
	require.NoError(t, service.Delete(context.Background(), "default", "broken"))

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		_, present := phaseOf(list, "broken")

		return !present
	}, eventuallyTimeout, eventuallyTick)
}

// TestDeleteKeepsClusterFailedWhenDeletionErrors ensures a genuine deletion failure (the cluster
// exists but Delete errors) still surfaces as Failed, so real problems are not hidden by the
// idempotent "already gone" handling above.
func TestDeleteKeepsClusterFailedWhenDeletionErrors(t *testing.T) {
	t.Parallel()

	provisioner := &fakeProvisioner{
		clusters:  []string{"stuck"},
		deleteErr: errSimulatedDeleteFailure,
	}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	require.NoError(t, service.Delete(context.Background(), "default", "stuck"))

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, "stuck")

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)
}

// savedStateCase is one delete from the app with a saved state under the cluster's name.
type savedStateCase struct {
	name      string
	saved     v1alpha1.Distribution
	provider  v1alpha1.Provider
	deleteErr error
	kept      bool
}

func savedStateCases() []savedStateCase {
	return []savedStateCase{
		{name: "deleted", saved: v1alpha1.DistributionVanilla},
		{
			name:      "already-gone",
			saved:     v1alpha1.DistributionVanilla,
			deleteErr: clustererr.ErrClusterNotFound,
		},
		{
			name:      "delete-failed",
			saved:     v1alpha1.DistributionVanilla,
			deleteErr: errSimulatedDeleteFailure,
			kept:      true,
		},
		{name: "saved-for-another", saved: v1alpha1.DistributionK3s, kept: true},
		{
			name:     "saved-for-another-provider",
			saved:    v1alpha1.DistributionVanilla,
			provider: v1alpha1.ProviderHetzner,
			kept:     true,
		},
	}
}

// TestDeleteRemovesTheSavedState checks that a delete from the app leaves nothing behind that a new
// cluster with the same name would be compared with, whether the cluster was still there or not.
func TestDeleteRemovesTheSavedState(t *testing.T) {
	t.Parallel()

	for _, testCase := range savedStateCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			name := "saved-state-" + testCase.name

			t.Cleanup(func() { _ = state.DeleteClusterState(name) })
			require.NoError(t, state.SaveClusterSpec(
				name,
				&v1alpha1.ClusterSpec{Distribution: testCase.saved, Provider: testCase.provider},
			))

			service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
				v1alpha1.DistributionVanilla: {
					clusters:  []string{name},
					deleteErr: testCase.deleteErr,
				},
			})
			require.NoError(t, service.Delete(t.Context(), "default", name))
			require.Eventually(t, func() bool {
				list, err := service.List(t.Context())
				require.NoError(t, err)

				phase, _ := phaseOf(list, name)

				return phase != v1alpha1.ClusterPhaseDeleting
			}, eventuallyTimeout, eventuallyTick)

			_, err := state.LoadClusterSpec(name)
			if testCase.kept {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, state.ErrStateNotFound)
			}
		})
	}
}

// conditionsOf returns the status conditions of the named cluster in a list, or nil if absent.
func conditionsOf(list *v1alpha1.ClusterList, name string) []metav1.Condition {
	for i := range list.Items {
		if list.Items[i].Name == name {
			return list.Items[i].Status.Conditions
		}
	}

	return nil
}

func TestCreateFailureSurfacesReasonInCondition(t *testing.T) {
	t.Parallel()

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor("boom", v1alpha1.DistributionVCluster),
	)
	require.NoError(t, err)

	var conditions []metav1.Condition

	// A failed create must surface its reason on the cluster's conditions so the UI can show why,
	// rather than a bare "Failed" with no detail.
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, "boom")
		if !ok || phase != v1alpha1.ClusterPhaseFailed {
			return false
		}

		conditions = conditionsOf(list, "boom")

		return len(conditions) > 0
	}, eventuallyTimeout, eventuallyTick)

	require.Len(t, conditions, 1)
	assert.Equal(t, "Error", conditions[0].Reason)
	assert.Contains(t, conditions[0].Message, errSimulatedCreateFailure.Error())
}

func TestProvisioningSurfacesProgressCondition(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	provisioner := &fakeProvisioner{createGate: gate}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: provisioner,
	})

	t.Cleanup(func() {
		close(gate)
		requireEventuallyPhase(t, service, "wip", v1alpha1.ClusterPhaseReady)
	})

	_, err := service.Create(
		context.Background(),
		clusterFor("wip", v1alpha1.DistributionVCluster),
	)
	require.NoError(t, err)

	// While the create goroutine is gated, the cluster carries a Provisioning condition.
	list, err := service.List(context.Background())
	require.NoError(t, err)

	conditions := conditionsOf(list, "wip")
	require.Len(t, conditions, 1)
	assert.Equal(t, "Provisioning", conditions[0].Reason)
}

func TestCreateValidatesInput(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	_, err := service.Create(context.Background(), clusterFor("", v1alpha1.DistributionVCluster))
	require.ErrorIs(t, err, api.ErrInvalid)

	// A name that is a safe path component but not DNS-1123 (uppercase, underscore) is rejected at the
	// trust boundary, matching `ksail project init` and blocking path-traversal-shaped names.
	_, err = service.Create(
		context.Background(),
		clusterFor("Invalid_Name", v1alpha1.DistributionVCluster),
	)
	require.ErrorIs(t, err, api.ErrInvalid)

	_, err = service.Create(context.Background(), clusterFor("no-dist", ""))
	require.ErrorIs(t, err, api.ErrInvalid)

	// An unknown distribution cannot be provisioned locally.
	_, err = service.Create(
		context.Background(),
		clusterFor("bogus", v1alpha1.Distribution("Bogus")),
	)
	require.ErrorIs(t, err, api.ErrNotSupported)

	// An invalid (distribution, provider) combination is rejected before any work is enqueued, so the
	// provisioner can never silently provision a backend that disagrees with the requested provider.
	eksOnDocker := clusterFor("eks-on-docker", v1alpha1.DistributionEKS)
	eksOnDocker.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	_, err = service.Create(context.Background(), eksOnDocker)
	require.ErrorIs(t, err, api.ErrInvalid)
}

func TestCreateRejectsExistingCluster(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVCluster: {clusters: []string{"dup"}},
	})

	_, err := service.Create(context.Background(), clusterFor("dup", v1alpha1.DistributionVCluster))
	require.ErrorIs(t, err, api.ErrAlreadyExists)
}

// TestLocalServiceDoesNotImplementClusterUpdater documents that the local backend deliberately does
// NOT implement api.ClusterUpdater: a local cluster's configuration is managed via the CLI/files, not
// the API. The server derives capabilities.clusterUpdate=false from this and returns 501 for a PUT
// (asserted at the HTTP layer in the api package), so the SPA hides the edit affordance.
func TestLocalServiceDoesNotImplementClusterUpdater(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	_, ok := any(service).(api.ClusterUpdater)
	assert.False(t, ok, "the local backend must not advertise in-place cluster update")
}

// TestLocalServiceReportsComponentsInstallFalse documents 4.4a: the local backend implements
// api.ComponentInstaller but reports false (it does not yet run the component pipeline), so the
// server advertises componentsInstall=false and the SPA hides the create form's component selectors
// rather than offering options this backend drops.
func TestLocalServiceReportsComponentsInstallFalse(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	installer, ok := any(service).(api.ComponentInstaller)
	require.True(t, ok, "the local backend must advertise the ComponentInstaller capability marker")
	assert.False(t, installer.InstallsComponents(),
		"the local backend does not install components yet, so it must report false")
}

// TestStartIsAsyncAndInvokesProvisioner covers 4.4c's start endpoint: Start marks the cluster
// Updating, runs the provisioner's Start in the background, and clears the job on success.
func TestStartIsAsyncAndInvokesProvisioner(t *testing.T) {
	t.Parallel()

	provisioner := &fakeProvisioner{clusters: []string{"stopped"}}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	require.NoError(t, service.Start(context.Background(), "default", "stopped"))

	require.Eventually(t, func() bool {
		return len(provisioner.startedNames()) == 1
	}, eventuallyTimeout, eventuallyTick)

	assert.Equal(t, []string{"stopped"}, provisioner.startedNames())
}

// TestStopIsAsyncAndInvokesProvisioner covers 4.4c's stop endpoint: Stop runs the provisioner's Stop
// for the targeted cluster.
func TestStopIsAsyncAndInvokesProvisioner(t *testing.T) {
	t.Parallel()

	provisioner := &fakeProvisioner{clusters: []string{"running"}}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	require.NoError(t, service.Stop(context.Background(), "default", "running"))

	require.Eventually(t, func() bool {
		return len(provisioner.stoppedNames()) == 1
	}, eventuallyTimeout, eventuallyTick)

	assert.Equal(t, []string{"running"}, provisioner.stoppedNames())
}

// TestStartUnknownClusterReturnsNotFound pins that start/stop of a cluster the backend cannot resolve
// is a not-found error, never a silent no-op.
func TestStartUnknownClusterReturnsNotFound(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	require.ErrorIs(t,
		service.Start(context.Background(), "default", "ghost"), api.ErrNotFound)
	require.ErrorIs(t,
		service.Stop(context.Background(), "default", "ghost"), api.ErrNotFound)
}

// TestStopFailureSurfacesReasonInCondition pins that a failed stop pins the cluster Failed and
// surfaces the provisioner's error on the condition, like create/delete failures do.
func TestStopFailureSurfacesReasonInCondition(t *testing.T) {
	t.Parallel()

	provisioner := &fakeProvisioner{
		clusters: []string{"jammed"},
		stopErr:  errSimulatedDeleteFailure,
	}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	require.NoError(t, service.Stop(context.Background(), "default", "jammed"))

	var conditions []metav1.Condition

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, "jammed")
		if !ok || phase != v1alpha1.ClusterPhaseFailed {
			return false
		}

		conditions = conditionsOf(list, "jammed")

		return len(conditions) > 0
	}, eventuallyTimeout, eventuallyTick)

	require.Len(t, conditions, 1)
	assert.Equal(t, "Error", conditions[0].Reason)
	assert.Contains(t, conditions[0].Message, errSimulatedDeleteFailure.Error())
}

func TestGetIgnoresNamespaceAndReturnsNotFound(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionK3s: {clusters: []string{"only"}},
	})

	got, err := service.Get(context.Background(), "anything", "only")
	require.NoError(t, err)
	assert.Equal(t, "only", got.Name)
	assert.Equal(t, "default", got.Namespace)

	_, err = service.Get(context.Background(), "default", "missing")
	require.ErrorIs(t, err, api.ErrNotFound)
}

func TestDeleteUnknownClusterReturnsNotFound(t *testing.T) {
	t.Parallel()

	service := newTestService(nil)

	err := service.Delete(context.Background(), "default", "ghost")
	require.ErrorIs(t, err, api.ErrNotFound)
}

func TestCreatableDistributions(t *testing.T) {
	t.Parallel()

	assert.Equal(t,
		[]string{"Vanilla", "K3s", "Talos", "VCluster", "KWOK", "EKS"},
		clusterapi.CreatableDistributions(),
	)
}

// recordingFactory captures the cluster the provisioner factory is asked to build, but only for the
// create call (which sets a non-empty provider) — discovery's enumerate calls leave it empty.
type recordingFactory struct {
	sink chan<- *v1alpha1.Cluster
}

func (f recordingFactory) Create(
	_ context.Context,
	cluster *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	if cluster.Spec.Cluster.Provider != "" {
		select {
		case f.sink <- cluster.DeepCopy():
		default:
		}
	}

	return &fakeProvisioner{}, nil, nil
}

// TestEKSConfigForCreate writes a region-stamped eks.yaml under ~/.ksail so the EKS provisioner has
// the on-disk config it requires. The region comes from AWS_REGION (which Settings/overlay set).
func TestEKSConfigForCreate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-central-1")

	configPath, region, err := clusterapi.ExportEKSConfigForCreate("prod")
	require.NoError(t, err)
	assert.Equal(t, "eu-central-1", region)
	assert.FileExists(t, configPath)

	data, err := os.ReadFile(configPath) //nolint:gosec // test-controlled path under a temp HOME.
	require.NoError(t, err)
	assert.Contains(t, string(data), "name: prod")
	assert.Contains(t, string(data), "region: eu-central-1")
}

// TestEKSConfigRejectsNonSegmentName guards the path-traversal hardening: the cluster name becomes a
// single directory under ~/.ksail/clusters, so names containing separators or the "."/".." specials
// must be rejected rather than redirecting the write into an unintended directory.
func TestEKSConfigRejectsNonSegmentName(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"foo/bar", ".", "..", "../escape", "/abs"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := clusterapi.ExportEKSConfigForCreate(name)
			require.ErrorIs(t, err, api.ErrInvalid)
			assert.NotContains(t, err.Error(), "no AWS region is selected",
				"the name must be what is rejected, not the ambient region")
		})
	}
}

// TestEKSCreateBindsTheRegionItWrites is the invariant the removed refusal was reaching for, stated
// directly. The hazard was never the empty environment variable: it was the bound region and
// metadata.region disagreeing, because boundEKSConfig compares them and rejects the file
// permanently once persisted state exists — a cluster that can never be deleted, started or
// stopped through KSail.
//
// Refusing the create only avoided that by removing a supported path. Resolving one value and
// using it on both sides prevents the disagreement outright, so this asserts the agreement in both
// environments rather than the refusal in one.
func TestEKSCreateBindsTheRegionItWrites(t *testing.T) {
	for _, env := range []struct{ name, region string }{
		{"region set", "eu-central-1"},
		{"region unset", ""},
	} {
		t.Run(env.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("AWS_REGION", env.region)

			const clusterName = "bound-region-eks"

			configPath, bound, err := clusterapi.ExportEKSConfigForCreate(clusterName)
			require.NoError(t, err)
			require.NotEmpty(t, bound, "a bound region must never be empty")

			//nolint:gosec // test-controlled path under a temp HOME.
			data, readErr := os.ReadFile(configPath)
			require.NoError(t, readErr)
			assert.Contains(t, string(data), "region: "+bound,
				"metadata.region must equal the region bound into persisted state")
		})
	}
}

// TestEKSConfigReportsNameErrorAheadOfMissingRegion pins the precedence between the two create-time
// preconditions. Both are api.ErrInvalid, so without this the region check could silently take over
// every rejection in TestEKSConfigRejectsNonSegmentName and make that guard vacuous whenever the
// environment happens to carry no region.
func TestEKSConfigReportsNameErrorAheadOfMissingRegion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "")

	// "." is the discriminating case: unlike "foo/bar" it survives the state store's own name
	// validation, so the segment check added ahead of the region check is what must reject it.
	_, _, err := clusterapi.ExportEKSConfigForCreate(".")
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Contains(t, err.Error(), "single path segment")
	assert.NotContains(t, err.Error(), "no AWS region is selected")
}

// TestCreatePassesProviderToFactory is the Phase 4 regression guard: the create path must route the
// requested provider (and distribution) to the factory, so a Talos/Hetzner request provisions on
// Hetzner rather than silently falling back to local Docker.
func TestCreatePassesProviderToFactory(t *testing.T) {
	t.Parallel()

	captured := make(chan *v1alpha1.Cluster, 1)
	service := clusterapi.NewTestService(
		func(_ *v1alpha1.Cluster) (clusterprovisioner.Factory, error) {
			return recordingFactory{sink: captured}, nil
		},
	)

	cluster := clusterFor("prod", v1alpha1.DistributionTalos)
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderHetzner

	_, err := service.Create(context.Background(), cluster)
	require.NoError(t, err)

	select {
	case built := <-captured:
		assert.Equal(t, v1alpha1.DistributionTalos, built.Spec.Cluster.Distribution)
		assert.Equal(t, v1alpha1.ProviderHetzner, built.Spec.Cluster.Provider)
	case <-time.After(eventuallyTimeout):
		t.Fatal("factory was never asked to build the requested Talos/Hetzner cluster")
	}
}

// hetznerDistributionLister is a Hetzner discovery lister that also reports distributions.
type hetznerDistributionLister struct {
	infos []hetzner.ClusterInfo
}

func (l hetznerDistributionLister) ListAllClusters(context.Context) ([]string, error) {
	return nil, nil
}

func (l hetznerDistributionLister) ListAllClustersWithDistribution(
	context.Context,
) ([]hetzner.ClusterInfo, error) {
	return l.infos, nil
}

// TestDeleteHetznerClusterUsesItsDistribution checks which provisioner deletes a Hetzner cluster:
// its own, or for a cluster of unknown distribution the one K3s and Vanilla have in common.
func TestDeleteHetznerClusterUsesItsDistribution(t *testing.T) {
	t.Parallel()

	for listed, want := range map[v1alpha1.Distribution]v1alpha1.Distribution{
		v1alpha1.DistributionK3s:   v1alpha1.DistributionK3s,
		v1alpha1.DistributionTalos: v1alpha1.DistributionTalos,
		"":                         v1alpha1.DistributionVanilla,
	} {
		t.Run("listed as "+string(listed), func(t *testing.T) {
			t.Parallel()

			captured := make(chan *v1alpha1.Cluster, 1)
			service := clusterapi.NewTestService(
				func(_ *v1alpha1.Cluster) (clusterprovisioner.Factory, error) {
					return recordingFactory{sink: captured}, nil
				},
			)
			service.AddHetznerDiscoveryForTest(hetznerDistributionLister{
				infos: []hetzner.ClusterInfo{{Name: "prod", Distribution: listed}},
			})

			shown, err := service.Get(context.Background(), "default", "prod")
			require.NoError(t, err)
			assert.Equal(t, listed, shown.Spec.Cluster.Distribution)

			require.NoError(t, service.Delete(context.Background(), "default", "prod"))

			select {
			case built := <-captured:
				assert.Equal(t, want, built.Spec.Cluster.Distribution)
				assert.Equal(t, v1alpha1.ProviderHetzner, built.Spec.Cluster.Provider)
			case <-time.After(eventuallyTimeout):
				t.Fatal("factory was never asked to build a provisioner for the delete")
			}
		})
	}
}

// TestCreateDefaultsEKSProviderToAWS guards the provider-defaulting fix: an EKS create request with
// no explicit provider must default to AWS (not the global Docker default), so the returned cluster
// is labelled AWS and the factory is asked to provision the AWS backend.
func TestCreateDefaultsEKSProviderToAWS(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-central-1")

	captured := make(chan *v1alpha1.Cluster, 1)
	service := clusterapi.NewTestService(
		func(_ *v1alpha1.Cluster) (clusterprovisioner.Factory, error) {
			return recordingFactory{sink: captured}, nil
		},
	)

	// Provider intentionally left empty — Create must default it to AWS for EKS.
	created, err := service.Create(
		context.Background(),
		clusterFor("prod-eks", v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.ProviderAWS, created.Spec.Cluster.Provider,
		"an EKS request without a provider must default to AWS")

	select {
	case built := <-captured:
		assert.Equal(t, v1alpha1.ProviderAWS, built.Spec.Cluster.Provider)
	case <-time.After(eventuallyTimeout):
		t.Fatal("factory was never asked to build the EKS cluster with a defaulted AWS provider")
	}

	var persisted *v1alpha1.ClusterSpec

	require.Eventually(t, func() bool {
		var loadErr error

		persisted, loadErr = state.LoadClusterSpec("prod-eks")

		return loadErr == nil
	}, eventuallyTimeout, eventuallyTick)
	require.NotNil(t, persisted)
	assert.Equal(t, v1alpha1.DistributionEKS, persisted.Distribution)
	assert.Equal(t, v1alpha1.ProviderAWS, persisted.Provider)
}

func TestCreateEKSFailureDoesNotPersistOwnershipState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "failed-eks"

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	_, loadErr := state.LoadClusterSpec(clusterName)
	require.ErrorIs(t, loadErr, state.ErrStateNotFound)
}

func TestCreateEKSOwnershipPersistenceFailureMarksJobFailed(t *testing.T) {
	homeFile := filepath.Join(t.TempDir(), "home-file")
	require.NoError(t, os.WriteFile(homeFile, []byte("not a directory"), 0o600))
	t.Setenv("HOME", homeFile)

	const clusterName = "untracked-eks"

	provisioner := &fakeProvisioner{}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		cluster := clusterNamed(list, clusterName)

		return cluster != nil && cluster.Status.Phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	list, listErr := service.List(context.Background())
	require.NoError(t, listErr)

	conditions := conditionsOf(list, clusterName)
	require.Len(t, conditions, 1)
	assert.Contains(t, conditions[0].Message, "persist local EKS cluster ownership state")
}

// clusterNamed returns a pointer to the cluster with the given name in the list, or nil if absent.
func clusterNamed(list *v1alpha1.ClusterList, name string) *v1alpha1.Cluster {
	for i := range list.Items {
		if list.Items[i].Name == name {
			return &list.Items[i]
		}
	}

	return nil
}

// TestListSurfacesUnmanagedKubeconfigContexts checks that List surfaces a kubeconfig context ksail did
// not provision as an unmanaged cluster (marked, with its endpoint), while a context that maps to a
// discovered cluster is listed once and never re-surfaced as unmanaged.
func TestListSurfacesUnmanagedKubeconfigContexts(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: kind-dev
  cluster:
    server: https://127.0.0.1:6443
- name: colleague
  cluster:
    server: https://cluster.example.com:6443
contexts:
- name: kind-dev
  context:
    cluster: kind-dev
    user: kind-dev
- name: colleague-cluster
  context:
    cluster: colleague
    user: colleague
users:
- name: kind-dev
  user: {}
- name: colleague
  user: {}
`), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)

	list, err := service.List(context.Background())
	require.NoError(t, err)

	// The managed cluster (context kind-dev detects to the discovered "dev") is listed once and is not
	// re-surfaced as unmanaged.
	managed := clusterNamed(list, devClusterName)
	require.NotNil(t, managed, "the discovered cluster must still be listed")
	assert.False(t, managed.IsUnmanaged(), "a discovered cluster must not be flagged unmanaged")

	// The kubeconfig-only context is surfaced, clearly marked unmanaged, with its endpoint.
	unmanaged := clusterNamed(list, "colleague-cluster")
	require.NotNil(t, unmanaged, "an unmanaged kubeconfig context must be surfaced")
	assert.True(t, unmanaged.IsUnmanaged())
	assert.Equal(t, "true", unmanaged.Annotations[v1alpha1.UnmanagedAnnotation])
	assert.Equal(t, "https://cluster.example.com:6443", unmanaged.Status.Endpoint)
	assert.Empty(t, unmanaged.Spec.Cluster.Distribution,
		"an unmanaged cluster has no ksail-known distribution")

	require.Len(t, unmanaged.Status.Conditions, 1)
	condition := unmanaged.Status.Conditions[0]
	assert.Equal(t, "Ready", condition.Type)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "Unmanaged", condition.Reason)
}

// TestListSortsManagedAndUnmanagedGlobally checks that the merged managed+unmanaged list is sorted by
// name as a whole, not just within each block — an unmanaged kubeconfig context alphabetically before
// the managed cluster appears before it, and one after appears after it. Without the global sort the
// unmanaged block is simply appended after the managed block, so an earlier-sorting unmanaged cluster
// would wrongly trail a later-sorting managed one.
func TestListSortsManagedAndUnmanagedGlobally(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	// The managed cluster is "dev"; add unmanaged contexts on either alphabetical side of it.
	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: kind-dev
  cluster:
    server: https://127.0.0.1:6443
- name: aaa
  cluster:
    server: https://aaa.example.com:6443
- name: zzz
  cluster:
    server: https://zzz.example.com:6443
contexts:
- name: kind-dev
  context:
    cluster: kind-dev
    user: kind-dev
- name: aaa-cluster
  context:
    cluster: aaa
    user: aaa
- name: zzz-cluster
  context:
    cluster: zzz
    user: zzz
users:
- name: kind-dev
  user: {}
- name: aaa
  user: {}
- name: zzz
  user: {}
`), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)

	list, err := service.List(context.Background())
	require.NoError(t, err)

	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.Name)
	}

	// "aaa-cluster" (unmanaged) < "dev" (managed) < "zzz-cluster" (unmanaged): the combined list is
	// globally alphabetical, not the managed block followed by the unmanaged block.
	assert.Equal(t, []string{"aaa-cluster", devClusterName, "zzz-cluster"}, names)
}

// TestListWithoutKubeconfigSurfacesNoUnmanaged checks that when no kubeconfig is readable, List
// synthesizes no unmanaged clusters (newTestService points the kubeconfig at nowhere).
func TestListWithoutKubeconfigSurfacesNoUnmanaged(t *testing.T) {
	t.Parallel()

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	list, err := service.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.False(t, list.Items[0].IsUnmanaged())
}

// TestEKSConfigResolutionAfterCreateBindsToCreationRegion pins the resolution half of #6203: once a
// cluster exists, resolving its EKS config yields the region that created it rather than the one
// selected now. TestDeleteEKSReachesProvisionerBoundToCreationRegion covers the lifecycle half —
// that a successful action actually runs against that resolved region.
func TestEKSConfigResolutionAfterCreateBindsToCreationRegion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const clusterName = "bound-eks"

	createPath, createRegion, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.NoError(t, err)
	require.Equal(t, "eu-north-1", createRegion)

	// Persisted cluster state is what marks the create as complete, turning every later resolution
	// into a mutation of an existing remote cluster.
	require.NoError(t, state.SaveClusterSpec(clusterName, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))

	// The operator now picks a different region in Settings.
	t.Setenv("AWS_REGION", "us-east-1")

	mutatePath, mutateRegion, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", mutateRegion,
		"a post-create action must target the region the cluster was created in")
	assert.Equal(t, createPath, mutatePath)

	// The binding is also the only local evidence of the original target, so it must survive rather
	// than be rewritten with the newly selected region.
	data, err := os.ReadFile(createPath) //nolint:gosec // test-controlled path under a temp HOME.
	require.NoError(t, err)
	assert.Contains(t, string(data), "region: eu-north-1")
	assert.NotContains(t, string(data), "us-east-1")
}

// TestEKSConfigFollowsCurrentRegionUntilCreateCompletes pins the other side of the discriminator: a
// first create — and a retry after a failed one, which leaves no persisted state — must honour the
// region selected now, so a corrected region is not ignored.
func TestEKSConfigFollowsCurrentRegionUntilCreateCompletes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const clusterName = "retried-eks"

	_, region, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.NoError(t, err)
	require.Equal(t, "eu-north-1", region)

	t.Setenv("AWS_REGION", "us-east-1")

	_, retryRegion, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.NoError(t, err)
	assert.Equal(t, "us-east-1", retryRegion,
		"with no completed create, the region selected now must still apply")
}

// TestEKSConfigRefusesWhenBindingEvidenceIsMissing covers the fail-closed path: the cluster
// completed creation but its region evidence is gone, so the target cannot be confirmed. Falling
// back to the ambient region here is exactly the redirect this change prevents.
func TestEKSConfigRefusesWhenBindingEvidenceIsMissing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const clusterName = "evidence-gone"

	require.NoError(t, state.SaveClusterSpec(clusterName, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))

	_, _, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
}

// regionRecorder collects the region each named EKS factory build resolved, in order.
type regionRecorder struct {
	mu      sync.Mutex
	regions []string
}

func (r *regionRecorder) record(region string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.regions = append(r.regions, region)
}

// since returns the regions recorded at or after index n, so a test can assert about one phase
// without the earlier phase's resolutions bleeding into it.
func (r *regionRecorder) since(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.regions[min(n, len(r.regions)):])
}

func (r *regionRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.regions)
}

// newRegionRecordingEKSService wires a Service whose factory resolves the EKS distribution config
// exactly as the production defaultFactory does — from the cluster name alone — and records the
// region that resolution produced. That is what makes the region observable in a test: the region
// never travels in the action's Spec, it is read back from the on-disk eks.yaml when the provisioner
// is built.
func newRegionRecordingEKSService(
	t *testing.T,
	provisioner *fakeProvisioner,
	recorder *regionRecorder,
) *clusterapi.Service {
	t.Helper()

	// Only EKS gets the cluster-bearing provisioner. Handing the same one to every distribution
	// would let discovery find the cluster under Vanilla first, so the action would resolve as a
	// Vanilla cluster and never take the EKS path this test exists to exercise.
	empty := &fakeProvisioner{}

	return clusterapi.NewTestService(func(
		cluster *v1alpha1.Cluster,
	) (clusterprovisioner.Factory, error) {
		distribution := cluster.Spec.Cluster.Distribution
		name := cluster.Name

		if distribution != v1alpha1.DistributionEKS {
			return fakeFactory{provisioner: empty}, nil
		}

		// Discovery builds a factory with no cluster name; only a named build resolves a config.
		if name != "" {
			_, region, err := clusterapi.ExportEKSConfigForCreate(name)
			if err != nil {
				return nil, fmt.Errorf("resolve EKS config for %q: %w", name, err)
			}

			recorder.record(region)
		}

		return fakeFactory{provisioner: provisioner}, nil
	})
}

// TestDeleteEKSReachesProvisionerBoundToCreationRegion is the lifecycle guard #6203 needs: a
// *successful* delete must reach the provisioner, and the config resolved to build that provisioner
// must carry the creation region even though a different one is selected now. The refusal tests
// below only prove that unconfirmed targets are blocked; without this one, a regression that bound
// the happy path to the current region would pass the whole suite.
func TestDeleteEKSReachesProvisionerBoundToCreationRegion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const clusterName = "lifecycle-eks"

	recorder := &regionRecorder{}
	provisioner := &fakeProvisioner{}
	service := newRegionRecordingEKSService(t, provisioner, recorder)

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	require.Equal(t, []string{"eu-north-1"}, recorder.since(0),
		"create must bind to the region selected at create time")

	// The operator selects a different region before deleting.
	beforeDelete := recorder.count()

	t.Setenv("AWS_REGION", "us-east-1")

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		return slices.Equal(provisioner.deletedNames(), []string{clusterName})
	}, eventuallyTimeout, eventuallyTick)

	deleteRegions := recorder.since(beforeDelete)
	require.NotEmpty(t, deleteRegions, "the delete must have built a provisioner for this cluster")

	for _, region := range deleteRegions {
		assert.Equal(t, "eu-north-1", region,
			"a successful delete must run against the creation region, not the one selected now")
	}
}

// TestDeleteEKSRetainsSameNamedStateInOtherRegions pins ksail#6224 on the web UI delete path. An EKS
// cluster name is unique only within a region, so the per-cluster state directory can also hold
// region-scoped state for a same-named cluster elsewhere. Deleting one cluster must remove its own
// state and leave the other region's intact, exactly as `ksail cluster delete` already does.
func TestDeleteEKSRetainsSameNamedStateInOtherRegions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const (
		clusterName = "same-name-eks"
		otherRegion = "us-east-1"
	)

	provisioner := &fakeProvisioner{}
	service := newRegionRecordingEKSService(t, provisioner, &regionRecorder{})

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	// A stopped same-named cluster in another region keeps its capacity snapshot here.
	require.NoError(
		t,
		state.SaveEKSNodegroupState(clusterName, otherRegion, &state.EKSNodegroupState{
			Version:     state.EKSNodegroupStateVersion,
			ClusterName: clusterName,
			Region:      otherRegion,
			Nodegroups: []state.EKSNodegroupCapacity{
				{Name: "workers", DesiredCapacity: 2, MaxSize: 3},
			},
		}),
	)

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		_, found := phaseOf(list, clusterName)

		return !found && slices.Equal(provisioner.deletedNames(), []string{clusterName})
	}, eventuallyTimeout, eventuallyTick)

	_, err = state.LoadEKSNodegroupState(clusterName, otherRegion)
	require.NoError(t, err, "deleting one region's cluster must keep another region's state")

	_, err = state.LoadClusterSpec(clusterName)
	require.ErrorIs(t, err, state.ErrStateNotFound,
		"the deleted cluster's create-time state must be removed so the name can be reused")
}

// TestDeleteEKSRefusesWithoutPersistedOwnershipState guards the destructive path directly: with no
// ownership state the backend cannot confirm which remote cluster it would delete, so it must
// refuse rather than proceed against an ambient target.
func TestDeleteEKSRefusesWithoutPersistedOwnershipState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "unbound-eks"

	provisioner := &fakeProvisioner{}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	require.NoError(t, state.DeleteClusterState(clusterName))

	err = service.Delete(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Empty(t, provisioner.deletedNames(),
		"an unconfirmed target must never reach the provisioner")
}

// TestDeleteEKSRefusesWhenPersistedOwnershipStateDisagrees covers the inconsistent case: state that
// records a different backend than the cluster resolved as cannot describe this target.
func TestDeleteEKSRefusesWhenPersistedOwnershipStateDisagrees(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "mismatched-eks"

	provisioner := &fakeProvisioner{}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	require.NoError(t, state.SaveClusterSpec(clusterName, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderDocker,
	}))

	err = service.Delete(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Empty(t, provisioner.deletedNames())
}

// newReadyUnboundEKSService creates an EKS cluster, waits for it to settle, then removes the
// ownership state — the state an operator is in when KSail can no longer identify the remote target.
func newReadyUnboundEKSService(
	t *testing.T,
	clusterName string,
) (*clusterapi.Service, *fakeProvisioner) {
	t.Helper()

	provisioner := &fakeProvisioner{}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, found := phaseOf(list, clusterName)

		return found && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	require.NoError(t, state.DeleteClusterState(clusterName))

	return service, provisioner
}

// TestUnconfirmedEKSMutationGuidanceOffersRecovery ensures every refused mutation points to the
// same read-only recovery command, with explicit target, region, feature gate and confirmation.
func TestUnconfirmedEKSMutationGuidanceOffersRecovery(t *testing.T) {
	for _, action := range []string{"delete", "start", "stop"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			name := "unbound-eks-" + action
			service, provisioner := newReadyUnboundEKSService(t, name)
			invoke, _ := recoveredEKSAction(service, provisioner, action)

			err := invoke(t.Context(), "default", name)
			require.ErrorIs(t, err, api.ErrInvalid)

			for _, part := range []string{
				"AWS_REGION=<region>", "ksail cluster eks-bind",
				"--experimental", "--name " + name, "--provider AWS", "--yes",
			} {
				assert.Contains(t, err.Error(), part)
			}

			assert.NotContains(t, err.Error(), "eksctl delete")
			assert.Empty(t, provisioner.deletedNames())
			assert.Empty(t, provisioner.startedNames())
			assert.Empty(t, provisioner.stoppedNames())
		})
	}
}

// TestEKSCreateFallsBackToTheScaffolderDefaultRegion is the regression Codex found: refusing the
// create when AWS_REGION is unset broke the supported default-region path, on a premise that does
// not hold. writeEKSConfig renders through scaffolder.DefaultEKSConfigParams, which substitutes its
// own default for an empty region — so an empty AWS_REGION was never going to reach metadata.region,
// and there was no region-less binding to protect against.
//
// What DOES matter for this PR is that the region bound into persisted state is the same one the
// file carries. Resolving the fallback at the call site is what guarantees that: both sides now read
// one value instead of deriving it independently.
func TestEKSCreateFallsBackToTheScaffolderDefaultRegion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "")

	const clusterName = "default-region-eks"

	configPath, region, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.NoError(t, err, "an unset AWS_REGION must not refuse the create")

	expected := scaffolder.DefaultEKSConfigParams(clusterName, "").Region
	require.NotEmpty(t, expected, "the scaffolder default must be a real region")
	assert.Equal(t, expected, region, "the bound region must be the scaffolder default")

	//nolint:gosec // test-controlled path under a temp HOME.
	data, readErr := os.ReadFile(configPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "region: "+expected,
		"the written metadata.region must equal the region bound into persisted state")
}

// TestEKSCreateRejectsStateBelongingToAnotherDistribution covers the second finding on this PR:
// LoadClusterSpec persists state for EVERY distribution, so treating the mere existence of
// spec.json as proof that an EKS create completed misreads a Kind or Talos cluster of the same
// name. The bound path then looks for an eks.yaml that was never written, and the user sees a
// confusing read error instead of the name collision they actually have.
//
// A name collision is reported rather than silently treated as a fresh create: two clusters would
// otherwise share one state directory, and the second create would overwrite the first's record.
func TestEKSCreateRejectsStateBelongingToAnotherDistribution(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-central-1")

	const clusterName = "not-an-eks-cluster"

	require.NoError(t, state.SaveClusterSpec(clusterName, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionVanilla,
	}))

	_, _, err := clusterapi.ExportEKSConfigForCreate(clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Contains(t, err.Error(), "Vanilla",
		"the error must name the distribution that actually owns the state")
	assert.NotContains(t, err.Error(), "read the eks config",
		"a name collision must not surface as a missing-eks.yaml read error")
}

// TestDeleteEKSClearsFailedCreateWithoutOwnershipState is the EKS analogue of
// TestDeleteClearsFailedClusterWithNoUnderlyingCluster: a create that failed before persisting
// ownership state must still be clearable. runCreate only writes spec.json once the provisioner
// succeeded, so a failed EKS create leaves the job Failed with no state — and because Create rejects
// any existing jobs entry, refusing the delete as well would strand the operator with a cluster they
// can neither clear nor retry until the server restarts.
//
// Clearing is local only: KSail never confirmed which remote cluster this was, so it must not aim a
// delete at AWS on the strength of a name. That is exactly why the caller must not be answered with
// success. runCreate marks the job Failed when the state write fails *after* the provisioner
// returned, so a billable cluster can exist behind a Failed row; answering Delete with 204 tells the
// operator the cluster is gone when KSail has established no such thing.
//
// The two halves are asserted together on purpose. Clearing without reporting hides the remote
// resources, and reporting without clearing strands the retry — so this test fails if either is
// dropped, and the negative controls below fail if the report is widened into a refusal.
func TestDeleteEKSClearsFailedCreateWithoutOwnershipState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "failed-eks"

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	requireEventuallyPhase(t, service, clusterName, v1alpha1.ClusterPhaseFailed)

	// Precondition: the failed create left no ownership state behind.
	_, loadErr := state.LoadClusterSpec(clusterName)
	require.ErrorIs(t, loadErr, state.ErrStateNotFound)

	err = service.Delete(context.Background(), "default", clusterName)

	// Reported, not silently succeeded: the create may have left resources in AWS that KSail cannot
	// see, and the caller is the only party who can go and look.
	require.ErrorIs(t, err, clusterapi.ErrEKSCreateClearedLocally)
	assert.Contains(t, err.Error(), clusterName,
		"the operator has to know which cluster name to search the account for")

	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		_, present := phaseOf(list, clusterName)

		return !present
	}, eventuallyTimeout, eventuallyTick)

	// The remote cluster was never confirmed, so no AWS mutation may have been attempted.
	assert.Empty(t, provisioner.deletedNames())

	// The report must not have cost the operator the retry. Create rejects any existing jobs entry,
	// so this only succeeds if the failed job was genuinely dropped — which is what distinguishes
	// this path from the refusals below, and what a fix that merely returned an error would break.
	provisioner.createErr = nil

	_, retryErr := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, retryErr,
		"clearing the job is what makes the create retryable; reporting must not undo it")

	// The retry must be allowed to finish inside the test — see requireEventuallyPhase.
	requireEventuallyPhase(t, service, clusterName, v1alpha1.ClusterPhaseReady)
}

// TestDeleteEKSRefusesLiveClusterWithoutOwnershipState is the negative control for the clearing path
// above: the exemption is scoped to a *failed create*, not to "ownership state is missing". A live
// EKS cluster whose state KSail cannot find is exactly the unconfirmed target the guard exists to
// protect, so it must still be refused.
func TestDeleteEKSRefusesLiveClusterWithoutOwnershipState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "live-eks"

	service, provisioner := newReadyUnboundEKSService(t, clusterName)

	err := service.Delete(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Empty(t, provisioner.deletedNames())
}

// TestDeleteEKSRefusesFailedLifecycleJobWithoutOwnershipState is the second negative control, and it
// covers the case the first one cannot see. TestDeleteEKSRefusesLiveClusterWithoutOwnershipState has
// no tracked job at all, so it never reaches the clearing path; this one arrives there with a job in
// exactly the state that path inspects.
//
// Create, delete and start/stop all converge on Failed, so "failed EKS job with no ownership state"
// does not mean "failed create". A stop that fails leaves the remote cluster running — the stop is
// precisely the operation that did not take — and if its ownership state is then removed out of band,
// a clearing path keyed only on phase and distribution would drop the row and answer Delete with
// success while the AWS cluster is still there. That is worse than the refusal it replaced: the
// operator is told the cluster is gone.
//
// The distinguishing fact is the job's `origin`, which is fixed at registration and never changes.
func TestDeleteEKSRefusesFailedLifecycleJobWithoutOwnershipState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "stop-failed-eks"

	provisioner := &fakeProvisioner{stopErr: errSimulatedDeleteFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})

	// A create that SUCCEEDS, so ownership state is persisted and the cluster is confirmed KSail's.
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, clusterName)

		return ok && phase == v1alpha1.ClusterPhaseReady
	}, eventuallyTimeout, eventuallyTick)

	// A stop that fails. The job now sits in Failed — the same phase a failed create reaches, which
	// is what makes phase alone insufficient to tell them apart.
	require.NoError(t, service.Stop(context.Background(), "default", clusterName))
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, clusterName)

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	// The ownership state disappears underneath the failed job — removed out of band, or by a
	// delete run from the CLI while the server holds this job in memory. Only now do the two cases
	// look alike to a phase-and-distribution test.
	require.NoError(t, state.DeleteClusterState(clusterName))

	_, loadErr := state.LoadClusterSpec(clusterName)
	require.ErrorIs(t, loadErr, state.ErrStateNotFound)

	// Delete must still be refused: this was never a create, so KSail cannot claim no cluster was
	// left behind, and it must not aim a delete at AWS on the strength of a name either.
	err = service.Delete(context.Background(), "default", clusterName)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Empty(t, provisioner.deletedNames(),
		"a refused delete must not have reached the provisioner")

	// The failed job must survive the refusal. Clearing it would destroy the only record of why the
	// stop did not take, which is the operator's route back to a working cluster.
	list, listErr := service.List(context.Background())
	require.NoError(t, listErr)

	phase, present := phaseOf(list, clusterName)
	assert.True(t, present, "the refused delete must not have cleared the failed job")
	assert.Equal(t, v1alpha1.ClusterPhaseFailed, phase,
		"the job must still report why the stop failed")
}

// TestDeleteEKSRefusesJobReplacedDuringOwnershipRead is the third negative control, and it covers a
// window the other two cannot reach. clearedFailedEKSCreate releases the lock to read ownership state
// from disk, so the entry it validated before that read is not necessarily the entry it removes after
// it: the job can be replaced in between — ownership state restored out of band, then a start/stop
// registered and failed.
//
// Re-checking only the phase on the way out is therefore not enough. Create, delete and start/stop all
// converge on Failed, so a replacement failed *stop* satisfies a phase-only re-check while describing
// a cluster that may still be running in AWS. That is precisely the confusion `origin` was introduced
// to prevent, and TestDeleteEKSRefusesFailedLifecycleJobWithoutOwnershipState pins it for the
// steady-state case; this pins it across the unlocked window, where the check has to be repeated in
// full rather than assumed to still hold.
//
// The replacement is driven through the ownership-read seam rather than a competing goroutine, so the
// interleaving is exact and the test cannot flake.
func TestDeleteEKSRefusesJobReplacedDuringOwnershipRead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "replaced-during-read"

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})

	// A create that fails, so the job really is a failed create: the pre-read check passes and the
	// clearing path proceeds into the unlocked ownership read.
	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, clusterName)

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	// Act inside the unlocked window: replace the failed create with a failed stop, then answer the
	// read exactly as the real loader would for a cluster with no persisted state.
	reads := 0

	service.SetLoadClusterSpecForTest(func(name string) (*v1alpha1.ClusterSpec, error) {
		reads++

		service.ReplaceJobWithFailedStopForTest(name)

		return nil, state.ErrStateNotFound
	})

	err = service.Delete(context.Background(), "default", clusterName)

	// Without the read actually happening the test would pass vacuously — it would be asserting the
	// steady-state refusal, not the windowed one.
	require.Equal(t, 1, reads,
		"the unlocked ownership read must have run, or the window under test was never entered")
	require.ErrorIs(t, err, api.ErrInvalid,
		"a job that became a failed stop during the read must not be cleared as a failed create")
	assert.Empty(t, provisioner.deletedNames(),
		"a refused delete must not have reached the provisioner")
	assert.True(t, service.JobPresentForTest(clusterName),
		"the replacement failed stop must survive: it is the only record of a cluster"+
			" that may still be running")
}

// TestDeleteFailedLocalCreateStillReachesTheProvisioner pins the distribution scope of the
// failed-create clearing path. Clearing the job locally is right for EKS, where the ownership guard
// stands between KSail and a remote account it cannot identify. It would be wrong for a local
// distribution: a half-finished Kind or vCluster create leaves containers behind, and the
// provisioner's Delete is what removes them. Local distributions must therefore still go through the
// provisioner rather than having their job quietly dropped.
func TestDeleteFailedLocalCreateStillReachesTheProvisioner(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "half-made"

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionVanilla),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, clusterName)

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	require.NoError(t, service.Delete(context.Background(), "default", clusterName))

	require.Eventually(t, func() bool {
		return slices.Contains(provisioner.deletedNames(), clusterName)
	}, eventuallyTimeout, eventuallyTick)
}

// TestDeleteEKSRefusesADifferentFailedCreateInTheSameWindow is the sharper half of the windowed race,
// and the one a full re-check of the predicate does NOT catch. A replacement that is itself a failed
// EKS create matches phase, origin and distribution exactly, so every field-based test passes while
// the entry is a different operation's failure.
//
// Clearing it would report success for a delete that never inspected this create, and silently
// discard the record of why the second create failed. Only the job's identity separates "the entry I
// approved" from "an entry just like it".
func TestDeleteEKSRefusesADifferentFailedCreateInTheSameWindow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "replaced-by-a-twin"

	provisioner := &fakeProvisioner{createErr: errSimulatedCreateFailure}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: provisioner,
	})

	_, err := service.Create(
		context.Background(),
		clusterFor(clusterName, v1alpha1.DistributionEKS),
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		list, listErr := service.List(context.Background())
		require.NoError(t, listErr)

		phase, ok := phaseOf(list, clusterName)

		return ok && phase == v1alpha1.ClusterPhaseFailed
	}, eventuallyTimeout, eventuallyTick)

	reads := 0

	service.SetLoadClusterSpecForTest(func(name string) (*v1alpha1.ClusterSpec, error) {
		reads++

		service.ReplaceJobWithAnotherFailedEKSCreateForTest(name)

		return nil, state.ErrStateNotFound
	})

	err = service.Delete(context.Background(), "default", clusterName)

	require.Equal(t, 1, reads,
		"the unlocked ownership read must have run, or the window under test was never entered")
	require.ErrorIs(t, err, api.ErrInvalid,
		"a delete must not clear a failed create it never approved, however alike the two look")
	assert.True(t, service.JobPresentForTest(clusterName),
		"the replacement create's failure must survive: clearing it discards the only record of it")
}

// ownershipRecordFor is the immutable identity AWS confirmed at create time, which is what binds a
// cluster to a region once its create completed.
func ownershipRecordFor(name, region string) *state.EKSOwnershipState {
	return &state.EKSOwnershipState{
		Version:     state.EKSOwnershipStateVersion,
		ClusterName: name,
		Region:      region,
		AccountID:   "123456789012",
		ClusterARN:  "arn:aws:eks:" + region + ":123456789012:cluster/" + name,
		CreatedAt:   time.Date(2026, 7, 29, 8, 0, 0, 0, time.UTC),
		AWSOptions: v1alpha1.OptionsAWS{ //nolint:gosec // G101: env-var NAMES, never credential values.
			ProfileEnvVar:         "AWS_PROFILE",
			RegionEnvVar:          "AWS_REGION",
			AccessKeyIDEnvVar:     "AWS_ACCESS_KEY_ID",
			SecretAccessKeyEnvVar: "AWS_SECRET_ACCESS_KEY",
			SessionTokenEnvVar:    "AWS_SESSION_TOKEN",
		},
	}
}

// TestBoundEKSConfigBindsFromOwnershipWhenTheStateConfigIsAbsent covers clusters created the NORMAL
// way. `ksail cluster create` writes persisted cluster state (which marks the create complete) but
// scaffolds eks.yaml into the PROJECT directory, while only the local API backend writes one under
// ~/.ksail/clusters/<name>. The bound path therefore entered on state it trusted and then failed
// reading a file nothing had put there — breaking every start, stop and delete for exactly the
// clusters created the ordinary way. The ownership record is the authoritative binding for both.
func TestBoundEKSConfigBindsFromOwnershipWhenTheStateConfigIsAbsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// A region that is NOT the recorded one: binding must come from the record, never the ambient
	// environment, or this test would pass while the redirect it guards was still possible.
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "cli-created"

	require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))
	require.NoError(
		t,
		state.SaveEKSOwnershipState(name, "eu-north-1", ownershipRecordFor(name, "eu-north-1")),
	)

	configPath, region, err := clusterapi.ExportEKSConfigForCreate(name)
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", region, "the creation region must come from the ownership record")
	assert.FileExists(t, configPath, "the provisioner still needs the config on disk")

	// Assert the region inside the FILE, not just the returned one. eksctl reads the file, so a
	// config written from the ambient region while the returned value carried the bound one would
	// aim the action at us-west-2 and still satisfy every assertion above.
	data, err := os.ReadFile(configPath) //nolint:gosec // test-controlled path under a temp HOME.
	require.NoError(t, err)
	assert.Contains(t, string(data), "region: eu-north-1",
		"the generated eks.yaml must carry the bound region, not the ambient one")
	assert.NotContains(t, string(data), "us-west-2",
		"the ambient region must not reach the file the provisioner reads")
}

// TestBoundEKSConfigRefusesAmbiguousOwnership is the destructive-path guard on that binding. Two
// ownership records mean two same-named clusters in different AWS regions, and nothing on disk says
// which one an operator meant. Choosing either would aim a delete at a cluster nobody named, so the
// only safe answer is to refuse and say what it found.
func TestBoundEKSConfigRefusesAmbiguousOwnership(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const name = "two-regions"

	require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))

	for _, region := range []string{"eu-north-1", "us-east-1"} {
		require.NoError(
			t,
			state.SaveEKSOwnershipState(name, region, ownershipRecordFor(name, region)),
		)
	}

	_, _, err := clusterapi.ExportEKSConfigForCreate(name)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Contains(t, err.Error(), "more than one region")
	assert.Contains(t, err.Error(), "eu-north-1")
	assert.Contains(t, err.Error(), "us-east-1")
}

// TestDeleteResolvesAPersistedEKSTargetOutsideTheSelectedRegion covers the other half of the same
// binding. Live enumeration lists only the region selected NOW, so an EKS cluster created in another
// region — or one the UI has simply been repointed away from since, which is reproducible by
// restarting it with a different AWS_REGION — vanished from the listing, and start/stop/delete
// reported "not found" before the ownership check could run. The cluster is not missing; the ambient
// region is just pointed elsewhere, and the persisted record says so.
//
// The assertion is deliberately about which ANSWER is reached, not about the mutation succeeding:
// resolving must hand the request to confirmEKSOwnership rather than short-circuit it, so a target
// KSail cannot account for is still refused — just never as an absence.
func TestDeleteResolvesAPersistedEKSTargetOutsideTheSelectedRegion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const clusterName = "other-region"

	// No provisioner lists this cluster: discovery in the currently-selected region cannot see it.
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: {},
	})

	// The control: with no record either, "not found" is the correct and expected answer.
	require.ErrorIs(t,
		service.Delete(context.Background(), "default", clusterName),
		api.ErrNotFound,
		"a cluster with no live listing and no ownership record really is unknown")

	require.NoError(t, state.SaveEKSOwnershipState(
		clusterName, "ap-southeast-2", ownershipRecordFor(clusterName, "ap-southeast-2"),
	))

	err := service.Delete(context.Background(), "default", clusterName)
	require.NotErrorIs(t, err, api.ErrNotFound,
		"a cluster KSail holds an ownership record for is not missing; the selected region is")

	if err == nil {
		// An accepted delete must finish before this test restores HOME or removes its state.
		require.Eventually(t, func() bool {
			_, getErr := service.Get(context.Background(), "default", clusterName)

			return errors.Is(getErr, api.ErrNotFound)
		}, eventuallyTimeout, eventuallyTick)
	}
}

// TestLifecycleReportsAnUnreadableOwnershipRecordInsteadOfNotFound covers a cluster reachable only
// through its ownership record when that record cannot be read. The mutation must still be refused,
// but as the unreadable record — naming the file — rather than as a cluster that does not exist,
// which would hide both the cause and its fix.
func TestLifecycleReportsAnUnreadableOwnershipRecordInsteadOfNotFound(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	const clusterName = "unreadable-other-region"

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: {},
	})

	recordDir := filepath.Join(home, ".ksail", "clusters", clusterName)
	require.NoError(t, os.MkdirAll(recordDir, 0o750))

	recordPath := filepath.Join(recordDir, "eks-ownership-ap-southeast-2.json")
	require.NoError(t, os.WriteFile(recordPath, []byte(`{"version":1,"region":"ap-so`), 0o600))

	ctx := context.Background()

	for action, run := range map[string]func() error{
		"delete": func() error { return service.Delete(ctx, "default", clusterName) },
		"start":  func() error { return service.Start(ctx, "default", clusterName) },
		"stop":   func() error { return service.Stop(ctx, "default", clusterName) },
	} {
		err := run()
		require.ErrorIs(t, err, state.ErrEKSOwnershipStateUnreadable, action)
		require.ErrorIs(t, err, api.ErrInvalid, action)
		require.NotErrorIs(t, err, api.ErrNotFound, action)
		assert.Contains(t, err.Error(), recordPath, action)
		assert.Contains(t, err.Error(), "ksail cluster eks-bind", action)
	}
}

// writeStateEKSConfig puts an eks.yaml under ~/.ksail/clusters/<name> carrying region, standing in
// for a file an earlier KSail wrote from whatever region happened to be selected at the time.
func writeStateEKSConfig(t *testing.T, name, region string) {
	t.Helper()

	dir := filepath.Join(os.Getenv("HOME"), ".ksail", "clusters", name)
	//nolint:gosec // G703: test-controlled path under the temp HOME set by t.Setenv.
	require.NoError(t, os.MkdirAll(dir, 0o750))

	path := filepath.Join(dir, "eks.yaml")
	//nolint:gosec // G703: test-controlled path under the temp HOME set by t.Setenv.
	require.NoError(t, os.WriteFile(path, []byte(
		"apiVersion: eksctl.io/v1alpha5\nkind: ClusterConfig\nmetadata:\n  name: "+name+
			"\n  region: "+region+"\n"), 0o600))
}

func saveEKSClusterSpec(t *testing.T, name string) {
	t.Helper()

	require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}))
}

// TestBoundEKSConfigRefusesAStaleConfigTheOwnershipRecordContradicts is a destructive-path guard.
//
// eks.yaml is a RENDERED file: before this binding existed, every delete/start/stop re-rendered it
// from the ambient AWS_REGION, so a file left by that behaviour can name a region the cluster was
// never created in. Reading it without consulting the immutable ownership record left exactly the
// redirect this binding exists to prevent — a delete aimed at a same-named cluster in the file's
// region — for any cluster whose config predates the record.
func TestBoundEKSConfigRefusesAStaleConfigTheOwnershipRecordContradicts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "stale-config"

	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "us-west-2")
	require.NoError(
		t,
		state.SaveEKSOwnershipState(name, "eu-north-1", ownershipRecordFor(name, "eu-north-1")),
	)

	_, _, err := clusterapi.ExportEKSConfigForCreate(name)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Contains(t, err.Error(), "eu-north-1", "the error must name the recorded region")
	assert.Contains(t, err.Error(), "us-west-2", "the error must name the config's region")
}

// TestBoundEKSConfigRefusesAmbiguousOwnershipWithAConfigPresent closes the same hole for the
// multi-region case. Reading the config first meant a materialised eks.yaml silently answered a
// question that has no answer: two records mean two same-named clusters, and the file's region is
// not evidence of which one an operator meant.
func TestBoundEKSConfigRefusesAmbiguousOwnershipWithAConfigPresent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const name = "two-regions-with-config"

	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "eu-north-1")

	for _, region := range []string{"eu-north-1", "us-east-1"} {
		require.NoError(
			t,
			state.SaveEKSOwnershipState(name, region, ownershipRecordFor(name, region)),
		)
	}

	_, _, err := clusterapi.ExportEKSConfigForCreate(name)
	require.ErrorIs(t, err, api.ErrInvalid)
	assert.Contains(t, err.Error(), "more than one region")
}

// TestBoundEKSConfigAcceptsAConfigTheOwnershipRecordAgreesWith is the over-tightening control for
// both tests above: the ordinary case, where the record and the file say the same thing, must stay
// silent. A guard that failed the normal path would be routed around rather than fixed.
func TestBoundEKSConfigAcceptsAConfigTheOwnershipRecordAgreesWith(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "agreeing-config"

	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "eu-north-1")
	require.NoError(
		t,
		state.SaveEKSOwnershipState(name, "eu-north-1", ownershipRecordFor(name, "eu-north-1")),
	)

	_, region, err := clusterapi.ExportEKSConfigForCreate(name)
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", region, "an agreeing config still binds to the creation region")
}

// TestBoundEKSConfigAcceptsAConfigWithNoOwnershipRecord is the second over-tightening control.
// Clusters created before ownership records existed have only the config, and it remains their one
// piece of binding evidence — requiring a record would break every one of them.
func TestBoundEKSConfigAcceptsAConfigWithNoOwnershipRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "legacy-config-only"

	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "eu-north-1")

	_, region, err := clusterapi.ExportEKSConfigForCreate(name)
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", region, "the config alone still binds when no record exists")
}

// TestBoundEKSConfigRefusesAConfigBesideATruncatedOwnershipRecord closes the corruption route to the
// stale-config redirect. A record that exists but does not parse used to read as "no record", so the
// config-only path above accepted a rendered file the record might contradict. It must refuse and
// name the damaged file instead.
func TestBoundEKSConfigRefusesAConfigBesideATruncatedOwnershipRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "truncated-record"

	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "us-west-2")

	recordPath := filepath.Join(home, ".ksail", "clusters", name, "eks-ownership-eu-north-1.json")
	require.NoError(t, os.WriteFile(recordPath, []byte(`{"version":1,"region":"eu-no`), 0o600))

	_, _, err := clusterapi.ExportEKSConfigForCreate(name)
	require.ErrorIs(t, err, api.ErrInvalid)
	require.ErrorIs(t, err, state.ErrEKSOwnershipStateUnreadable)
	assert.Contains(t, err.Error(), recordPath, "the error must name the file that cannot be read")
}

// TestBoundEKSConfigRefusesToBindFromAnUnreadableOwnershipRecord covers the no-config path: with no
// eks.yaml, binding comes from the record alone, so an unreadable one must say so rather than report
// that no record exists.
func TestBoundEKSConfigRefusesToBindFromAnUnreadableOwnershipRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_REGION", "us-west-2")

	const name = "unreadable-record-no-config"

	saveEKSClusterSpec(t, name)

	recordPath := filepath.Join(home, ".ksail", "clusters", name, "eks-ownership-eu-north-1.json")
	require.NoError(t, os.WriteFile(recordPath, []byte("{"), 0o600))

	_, _, err := clusterapi.ExportEKSConfigForCreate(name)
	require.ErrorIs(t, err, api.ErrInvalid)
	require.ErrorIs(t, err, state.ErrEKSOwnershipStateUnreadable)
	assert.Contains(t, err.Error(), "cannot read")
}

// TestCreateRefusesANameWhoseEKSCreateStateRemains covers the CREATE half of the region binding.
//
// The binding that makes delete/start/stop follow the creation region must never steer a create.
// A cluster removed out of band leaves spec.json and eks.yaml behind while discovery stops
// reporting it, so Create accepts the name again — and resolving the stale binding there would
// provision NEW cloud resources into the old region while the operator believes they selected a
// different one.
//
// Refusing is the fail-closed answer rather than rendering a fresh config: per-provider discovery
// failures are logged and skipped, so a name missing from the live set is not proof the remote
// cluster is gone. Re-rendering would overwrite the only local evidence binding a cluster that may
// still be running, leaving it unreachable by KSail in its real region.
func TestCreateRefusesANameWhoseEKSCreateStateRemains(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "eu-north-1")

	const name = "recreated-eks"

	// A completed create: state plus the config and record binding it to eu-north-1.
	saveEKSClusterSpec(t, name)
	writeStateEKSConfig(t, name, "eu-north-1")
	require.NoError(
		t,
		state.SaveEKSOwnershipState(name, "eu-north-1", ownershipRecordFor(name, "eu-north-1")),
	)

	// The cluster is then removed out of band and the operator selects a different region.
	t.Setenv("AWS_REGION", "us-west-2")

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionEKS: {},
	})

	_, err := service.Create(context.Background(), clusterFor(name, v1alpha1.DistributionEKS))
	require.ErrorIs(t, err, api.ErrAlreadyExists,
		"a create for a name that still carries a completed EKS create's state must be refused")
	assert.Contains(
		t,
		err.Error(),
		"cluster delete",
		"the refusal must name the command that clears the stale state, or it just moves the surprise",
	)
	assert.Contains(
		t,
		err.Error(),
		"cannot be verified",
		"delete only clears state for a cluster AWS confirms is gone; the refusal must not promise"+
			" recovery for an unverifiable one",
	)

	// Deterministic discriminator: Create registers the job synchronously before spawning the
	// background provisioner, so an unrefused create leaves a tracked job behind.
	assert.False(t, service.JobPresentForTest(name),
		"the refusal must happen before a job is registered, so nothing is provisioned")

	// Control: the refusal must leave the binding evidence intact, not consume it.
	_, region, err := clusterapi.ExportEKSConfigForCreate(name)
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", region,
		"a refused create must preserve the original region binding")
}

// TestLifecycleRefusesUnmanagedClusterInsteadOfNotFound checks that delete/start/stop on a
// kubeconfig context List surfaces as unmanaged is refused as unmanaged, not reported as a cluster
// that does not exist, and starts no job. A name in neither set is still "not found", and the
// managed cluster in the same kubeconfig stays operable.
func TestLifecycleRefusesUnmanagedClusterInsteadOfNotFound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	provisioner := &fakeProvisioner{clusters: []string{devClusterName}}
	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: provisioner,
	})

	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(managedAndUnmanagedKubeconfig), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)

	ctx := context.Background()

	for action, run := range map[string]func(name string) error{
		"delete": func(name string) error { return service.Delete(ctx, "default", name) },
		"start":  func(name string) error { return service.Start(ctx, "default", name) },
		"stop":   func(name string) error { return service.Stop(ctx, "default", name) },
	} {
		err := run("colleague-cluster")
		require.ErrorIs(t, err, api.ErrUnmanagedCluster, action)
		require.NotErrorIs(t, err, api.ErrNotFound, action)
		assert.Contains(t, err.Error(), `"colleague-cluster"`, action)

		require.ErrorIs(t, run("ghost"), api.ErrNotFound, action)
		require.NotErrorIs(t, run("ghost"), api.ErrUnmanagedCluster, action)
	}

	list, err := service.List(ctx)
	require.NoError(t, err)

	unmanaged := clusterNamed(list, "colleague-cluster")
	require.NotNil(t, unmanaged)
	assert.True(
		t,
		unmanaged.IsUnmanaged(),
		"a refused action must leave the cluster listed as unmanaged",
	)
	assert.Empty(t, unmanaged.Status.Phase, "a refused action must not start a job")

	require.NoError(t, service.Start(ctx, "default", devClusterName),
		"the managed cluster in the same kubeconfig must stay operable")
	require.Eventually(t, func() bool {
		return len(provisioner.startedNames()) == 1
	}, eventuallyTimeout, eventuallyTick)
	assert.Equal(t, []string{devClusterName}, provisioner.startedNames(),
		"only the managed cluster may reach the provisioner")
}

// managedAndUnmanagedKubeconfig holds one context ksail provisioned (kind-dev) and one it did not
// (colleague-cluster), which List surfaces as unmanaged.
const managedAndUnmanagedKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: kind-dev
  cluster:
    server: https://127.0.0.1:6443
- name: colleague
  cluster:
    server: https://cluster.example.com:6443
contexts:
- name: kind-dev
  context:
    cluster: kind-dev
    user: kind-dev
- name: colleague-cluster
  context:
    cluster: colleague
    user: colleague
users:
- name: kind-dev
  user: {}
- name: colleague
  user: {}
`

// countingLister is a discovery lister that returns a fixed result and counts its calls.
type countingLister struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (l *countingLister) ListAllClusters(context.Context) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.calls++

	return nil, l.err
}

func (l *countingLister) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.calls
}

// unmanagedTestService returns a service whose kubeconfig holds one managed and one unmanaged
// context, with Hetzner discovery backed by lister.
func unmanagedTestService(t *testing.T, lister *countingLister) *clusterapi.Service {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {clusters: []string{devClusterName}},
	})

	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(managedAndUnmanagedKubeconfig), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)
	service.AddHetznerDiscoveryForTest(lister)

	return service
}

// TestLifecycleRefusesUnmanagedRowBeforeEKSOwnershipFallback checks that an unmanaged row whose name
// also has persisted EKS ownership is refused as unmanaged. Resolving it through the ownership
// fallback instead would let the row the UI calls unmanaged act on a separately owned EKS cluster.
//
//nolint:paralleltest // t.Setenv
func TestLifecycleRefusesUnmanagedRowBeforeEKSOwnershipFallback(t *testing.T) {
	service := unmanagedTestService(t, &countingLister{})
	require.NoError(t, state.SaveEKSOwnershipState(
		unmanagedContextName, "eu-north-1", ownershipRecordFor(unmanagedContextName, "eu-north-1")))

	err := service.Delete(context.Background(), "default", unmanagedContextName)
	require.ErrorIs(t, err, api.ErrUnmanagedCluster)
}

// TestLifecycleDoesNotCallAContextUnmanagedWhenDiscoveryFailed checks that a failed provider listing
// never turns a kubeconfig context into an "unmanaged" refusal: the failed provider may hold the
// cluster that was not found, so the answer stays "not found".
//
//nolint:paralleltest // t.Setenv
func TestLifecycleDoesNotCallAContextUnmanagedWhenDiscoveryFailed(t *testing.T) {
	service := unmanagedTestService(t, &countingLister{err: errTestDiscovery})

	err := service.Delete(context.Background(), "default", unmanagedContextName)
	require.ErrorIs(t, err, api.ErrNotFound)
	require.NotErrorIs(t, err, api.ErrUnmanagedCluster)
}

// TestLifecycleDoesNotCallAContextUnmanagedWhenDockerListingFailed checks that a failed Docker listing
// counts as incomplete discovery: Docker may hold the KSail cluster behind the context, so the answer
// stays "not found" rather than an "unmanaged" refusal.
func TestLifecycleDoesNotCallAContextUnmanagedWhenDockerListingFailed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	service := newTestService(map[v1alpha1.Distribution]*fakeProvisioner{
		v1alpha1.DistributionVanilla: {listErr: errTestDiscovery},
	})

	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(managedAndUnmanagedKubeconfig), 0o600))
	service.SetKubeconfigPathForTest(kubeconfig)

	err := service.Delete(context.Background(), "default", unmanagedContextName)
	require.ErrorIs(t, err, api.ErrNotFound)
	require.NotErrorIs(t, err, api.ErrUnmanagedCluster)
}

// TestLifecycleIncompleteDiscoveryNeverReachesEKSFallbackForUnmanagedRow checks the combination of a
// failed provider listing and persisted EKS ownership for an unmanaged row's name: the row must stay
// "not found" rather than resolve through the ownership fallback to a separately owned cluster.
//
//nolint:paralleltest // t.Setenv
func TestLifecycleIncompleteDiscoveryNeverReachesEKSFallbackForUnmanagedRow(t *testing.T) {
	service := unmanagedTestService(t, &countingLister{err: errTestDiscovery})
	require.NoError(t, state.SaveEKSOwnershipState(
		unmanagedContextName, "eu-north-1", ownershipRecordFor(unmanagedContextName, "eu-north-1")))

	err := service.Delete(context.Background(), "default", unmanagedContextName)
	require.ErrorIs(t, err, api.ErrNotFound)
}

// TestLifecycleRefusalRunsDiscoveryOnce checks that refusing an unmanaged row reuses the discovery
// that resolved it instead of listing every provider a second time.
//
//nolint:paralleltest // t.Setenv
func TestLifecycleRefusalRunsDiscoveryOnce(t *testing.T) {
	lister := &countingLister{}
	service := unmanagedTestService(t, lister)

	err := service.Delete(context.Background(), "default", unmanagedContextName)
	require.ErrorIs(t, err, api.ErrUnmanagedCluster)
	assert.Equal(t, 1, lister.count(), "the refusal must run provider discovery exactly once")
}

// unmanagedContextName is the context managedAndUnmanagedKubeconfig holds that ksail did not provision.
const unmanagedContextName = "colleague-cluster"

var errTestDiscovery = errors.New("provider unavailable")
