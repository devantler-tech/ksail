package talosprovisioner_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	poolServerOne      = "pool-1"
	poolServerTwo      = "pool-2"
	guardVolume        = "longhorn-system/pvc-a"
	storageTestNetwork = "storage-test" + hetzner.NetworkSuffix
	// guardShortWait lets a check that can never pass give up after its first read.
	guardShortWait = 50 * time.Millisecond
	// guardLongWait leaves room for the two-second interval between two reads.
	guardLongWait = 15 * time.Second
)

var errStorageUnreadable = errors.New("storage unavailable")

type storageTestServer struct {
	id      int64
	address string
}

// poolServerHarness runs the recycle of pool servers against a fake Hetzner API and
// fake Kubernetes clients, and records every server Hetzner was asked to delete.
type poolServerHarness struct {
	clientset         *fake.Clientset
	storage           *dynamicfake.FakeDynamicClient
	log               *bytes.Buffer
	onDelete          func(server string)
	servers           map[string]storageTestServer
	networkMembers    []int64
	refuseNetworkRead bool
	// refuseDelete makes Hetzner answer every deletion with an error.
	refuseDelete bool

	mutex   sync.Mutex
	deleted []string
}

func longhornReplicaGVR() runtimeschema.GroupVersionResource {
	return talosprovisioner.LonghornVolumeGVRForTest().GroupVersion().WithResource("replicas")
}

func longhornNodeGVR() runtimeschema.GroupVersionResource {
	return talosprovisioner.LonghornVolumeGVRForTest().GroupVersion().WithResource("nodes")
}

func newPoolServerHarness(storage ...runtime.Object) *poolServerHarness {
	servers := map[string]storageTestServer{
		poolServerOne: {id: 1, address: "10.0.1.1"},
		poolServerTwo: {id: 2, address: "10.0.1.2"},
		"worker-1":    {id: 3, address: "10.0.2.1"},
		"worker-2":    {id: 4, address: "10.0.2.2"},
		"worker-3":    {id: 5, address: "10.0.2.3"},
	}
	nodes := make([]runtime.Object, 0, len(servers)+1)
	nodes = append(nodes, &corev1.Namespace{Name: "longhorn-system"})
	members := make([]int64, 0, len(servers))

	for name, server := range servers {
		node := guardReadyNode(name, server.address)
		node.Spec.ProviderID = "hcloud://" + strconv.FormatInt(server.id, 10)
		nodes = append(nodes, node)
		storage = append(storage, guardLonghornNode(name, "disk-of-"+name, "True", "True"))
		members = append(members, server.id)
	}

	return &poolServerHarness{
		clientset: fake.NewClientset(nodes...),
		storage: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[runtimeschema.GroupVersionResource]string{
				talosprovisioner.LonghornVolumeGVRForTest(): "VolumeList",
				longhornReplicaGVR():                        "ReplicaList",
				longhornNodeGVR():                           "NodeList",
			},
			storage...,
		),
		log:            &bytes.Buffer{},
		servers:        servers,
		networkMembers: members,
	}
}

func guardReadyNode(name, address string) *corev1.Node {
	node := nodeWithIP(name, address)
	node.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
	}

	return node
}

func (h *poolServerHarness) markNodeUnready(t *testing.T, name string) {
	t.Helper()

	nodes := h.clientset.CoreV1().Nodes()
	node, err := nodes.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)

	node.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionUnknown,
	}}
	_, err = nodes.UpdateStatus(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func (h *poolServerHarness) serveNetwork(
	t *testing.T, writer http.ResponseWriter, request *http.Request,
) {
	t.Helper()

	if request.URL.Query().Get("name") != storageTestNetwork {
		writeHcloudJSON(t, writer, schema.NetworkListResponse{})

		return
	}

	if h.refuseNetworkRead {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusForbidden)
		_, _ = writer.Write(
			[]byte(`{"error":{"code":"forbidden","message":"network lookup rejected"}}`),
		)

		return
	}

	writeHcloudJSON(t, writer, schema.NetworkListResponse{
		Networks: []schema.Network{{
			ID: autoscalerFakeNetworkID, Name: storageTestNetwork, Servers: h.networkMembers,
		}},
	})
}

// recycle recycles the named pool servers, waiting at most timeout for storage.
func (h *poolServerHarness) recycle(
	t *testing.T,
	timeout time.Duration,
	names ...string,
) error {
	t.Helper()

	servers := make([]*hcloud.Server, 0, len(names))
	namesByID := make(map[string]string, len(names))

	for _, name := range names {
		server := h.servers[name]
		namesByID[strconv.FormatInt(server.id, 10)] = name
		servers = append(servers, hcloud.ServerFromSchema(schema.Server{
			ID: server.id, Name: name, Status: "running",
			PrivateNet: []schema.ServerPrivateNet{
				{Network: autoscalerFakeNetworkID, IP: server.address},
			},
		}))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /networks", func(writer http.ResponseWriter, request *http.Request) {
		h.serveNetwork(t, writer, request)
	})
	mux.HandleFunc("DELETE /servers/{id}", func(writer http.ResponseWriter, request *http.Request) {
		h.serveDelete(t, writer, namesByID[request.PathValue("id")])
	})

	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	prov := talosprovisioner.NewProvisioner(
		nil, talosprovisioner.NewOptions().WithDrainTimeout(timeout),
	).WithLogWriter(h.log)

	//nolint:wrapcheck // the tests assert the exact error
	return prov.RecycleAutoscalerServersForTest(
		t.Context(), h.clientset, h.storage,
		hetzner.NewProvider(hcloud.NewClient(
			hcloud.WithToken("test-token"), hcloud.WithEndpoint(api.URL),
		)),
		servers,
	)
}

func (h *poolServerHarness) serveDelete(t *testing.T, writer http.ResponseWriter, name string) {
	t.Helper()

	if h.refuseDelete {
		http.Error(
			writer,
			`{"error":{"code":"protected","message":"protected"}}`,
			http.StatusLocked,
		)

		return
	}

	h.mutex.Lock()
	h.deleted = append(h.deleted, name)
	h.mutex.Unlock()

	if h.onDelete != nil {
		h.onDelete(name)
	}

	writeHcloudJSON(t, writer, schema.ServerDeleteResponse{
		Action: schema.Action{ID: 1, Status: "success"},
	})
}

func (h *poolServerHarness) deletedServers() []string {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	return slices.Clone(h.deleted)
}

// requireLeftRunning asserts the server was not deleted and still accepts workloads.
func (h *poolServerHarness) requireLeftRunning(t *testing.T, name string) {
	t.Helper()

	assert.NotContains(t, h.deletedServers(), name)

	node, err := h.clientset.CoreV1().Nodes().Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, node.Spec.Unschedulable, "%s must still accept workloads", name)
}

func guardVolumeObject(state, robustness string) *unstructured.Unstructured {
	volume := longhornVolume("pvc-a", robustness)
	_ = unstructured.SetNestedField(volume.Object, int64(3), "spec", "numberOfReplicas")
	_ = unstructured.SetNestedField(volume.Object, state, "status", "state")

	return volume
}

// guardLonghornNode is Longhorn's record of a server with one disk.
func guardLonghornNode(name, disk, nodeReady, diskReady string) *unstructured.Unstructured {
	ready := func(status string) []any {
		return []any{map[string]any{"type": "Ready", "status": status}}
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
		"metadata": map[string]any{"name": name, "namespace": "longhorn-system"},
		"status": map[string]any{
			"conditions": ready(nodeReady),
			"diskStatus": map[string]any{
				"default": map[string]any{"diskUUID": disk, "conditions": ready(diskReady)},
			},
		},
	}}
}

// guardCopy is a healthy Longhorn copy of pvc-a on node, changed by any mutations.
func guardCopy(node string, mutations ...func(spec map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{
		"volumeName": "pvc-a", "nodeID": node, "diskID": "disk-of-" + node, "active": true,
		"healthyAt": "2026-12-03T12:45:39Z", "failedAt": "",
	}
	for _, mutate := range mutations {
		mutate(spec)
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Replica",
		"metadata": map[string]any{"name": "pvc-a-r-" + node, "namespace": "longhorn-system"},
		"spec":     spec,
	}}
}

// secondCopy is a further healthy copy of pvc-a on a server that already has one.
func secondCopy(node string) *unstructured.Unstructured {
	replica := guardCopy(node)
	replica.SetName("pvc-a-r-second-" + node)

	return replica
}

func failedCopy(spec map[string]any)   { spec["failedAt"] = "2026-12-04T12:00:00Z" }
func rebuiltCopy(spec map[string]any)  { spec["healthyAt"] = "" }
func inactiveCopy(spec map[string]any) { spec["active"] = false }
func leavingCopy(spec map[string]any)  { spec["evictionRequested"] = true }

// threeCopies returns copies of pvc-a on the three fixed workers.
func threeCopies() []runtime.Object {
	return []runtime.Object{guardCopy("worker-1"), guardCopy("worker-2"), guardCopy("worker-3")}
}

// sparesOnPoolServers is a healthy volume with a full set of copies on the workers and
// spare ones on both pool servers, so either server may go but its state matters.
func sparesOnPoolServers() []runtime.Object {
	return append(threeCopies(), guardVolumeObject("attached", "healthy"),
		guardCopy(poolServerOne), guardCopy(poolServerTwo))
}

func TestRecyclePoolServer_ProceedsWhenStorageIsSafe(t *testing.T) {
	t.Parallel()

	tests := map[string][]runtime.Object{
		"no volumes": nil,
		"attached volume with every copy elsewhere": append(
			threeCopies(), guardVolumeObject("attached", "healthy")),
		"detached volume with every copy elsewhere": append(
			threeCopies(), guardVolumeObject("detached", "unknown")),
		"spare copy here beside a full set elsewhere": append(
			threeCopies(), guardVolumeObject("attached", "healthy"), guardCopy(poolServerOne)),
		"attached volume missing a copy, none of it here": {
			guardVolumeObject("attached", "degraded"), guardCopy("worker-1"), guardCopy("worker-2"),
		},
		"faulted volume without a copy here": {
			guardVolumeObject("detached", "faulted"), guardCopy("worker-1", failedCopy),
		},
		"detached volume missing a copy, none of it here": {
			guardVolumeObject("detached", "unknown"), guardCopy("worker-1"), guardCopy("worker-2"),
		},
	}

	for name, storage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			harness := newPoolServerHarness(storage...)
			// With no Longhorn replicas there are no copies to check in Hetzner.
			harness.refuseNetworkRead = len(storage) == 0
			require.NoError(t, harness.recycle(t, guardShortWait, poolServerOne))
			assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
		})
	}
}

// Every copy may be healthy and the server still be the only place one of them
// exists. Waiting cannot change that, so the recycle must stop at once.
func TestRecyclePoolServer_StopsWhileServerHoldsNeededCopy(t *testing.T) {
	t.Parallel()

	tests := map[string][]runtime.Object{
		"attached healthy volume": {
			guardVolumeObject("attached", "healthy"),
			guardCopy(poolServerOne), guardCopy("worker-1"), guardCopy("worker-2"),
		},
		"detached volume": {
			guardVolumeObject("detached", "unknown"),
			guardCopy(poolServerOne), guardCopy("worker-1"), guardCopy("worker-2"),
		},
		"detached volume with a failed copy elsewhere": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne),
			guardCopy("worker-1"), guardCopy("worker-2"), guardCopy("worker-3", failedCopy),
		},
		"detached volume with an unfinished copy elsewhere": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne),
			guardCopy("worker-1"), guardCopy("worker-2"), guardCopy("worker-3", rebuiltCopy),
		},
		"detached volume with an unused copy elsewhere": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne),
			guardCopy("worker-1"), guardCopy("worker-2"), guardCopy("worker-3", inactiveCopy),
		},
		"detached volume with a copy on a server that is gone": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne),
			guardCopy("worker-1"), guardCopy("worker-2"), guardCopy("deleted-server"),
		},
		"detached volume with two copies on one other server": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne),
			guardCopy("worker-1"), guardCopy("worker-2"), secondCopy("worker-2"),
		},
		"failed copy here that may be needed for recovery": {
			guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne, failedCopy),
			guardCopy("worker-1"), guardCopy("worker-2"),
		},
	}

	for name, storage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			harness := newPoolServerHarness(storage...)
			started := time.Now()
			err := harness.recycle(t, time.Minute, poolServerOne, poolServerTwo)

			require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
			assert.Contains(t, err.Error(), guardVolume)
			assert.Contains(t, err.Error(), poolServerOne)
			assert.Less(t, time.Since(started), 30*time.Second, "waiting cannot help here")
			assert.NotContains(t, harness.log.String(), "Cordoning")
			harness.requireLeftRunning(t, poolServerOne)
			harness.requireLeftRunning(t, poolServerTwo)
		})
	}
}

func TestRecyclePoolServer_IgnoresCopyOnUnreadyServer(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(append(threeCopies(),
		guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne))...)
	harness.markNodeUnready(t, "worker-3")

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	harness.requireLeftRunning(t, poolServerOne)
}

// KSail gives a replacement server the old name and an empty disk. Longhorn can keep
// listing the copies of a detached volume there as healthy, so a copy counts only while
// its own disk is still in that server and works.
func TestRecyclePoolServer_IgnoresCopyWhoseDiskIsGone(t *testing.T) {
	t.Parallel()

	tests := map[string]*unstructured.Unstructured{
		"replaced server with a new disk": guardLonghornNode(
			"worker-3",
			"new-disk",
			"True",
			"True",
		),
		"disk not ready": guardLonghornNode(
			"worker-3",
			"disk-of-worker-3",
			"True",
			"False",
		),
		"Longhorn not running there": guardLonghornNode(
			"worker-3",
			"disk-of-worker-3",
			"False",
			"True",
		),
		"server unknown to Longhorn": nil,
	}

	for name, longhornNode := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			harness := newPoolServerHarness(append(threeCopies(),
				guardVolumeObject("detached", "unknown"), guardCopy(poolServerOne))...)
			nodes := harness.storage.Resource(longhornNodeGVR()).Namespace("longhorn-system")

			var err error
			if longhornNode == nil {
				err = nodes.Delete(t.Context(), "worker-3", metav1.DeleteOptions{})
			} else {
				_, err = nodes.Update(t.Context(), longhornNode, metav1.UpdateOptions{})
			}

			require.NoError(t, err)

			err = harness.recycle(t, guardShortWait, poolServerOne)
			require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
			harness.requireLeftRunning(t, poolServerOne)
		})
	}
}

// A copy being deleted is as good as gone.
func TestRecyclePoolServer_IgnoresCopyBeingDeleted(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	going := guardCopy("worker-3")
	going.SetDeletionTimestamp(&now)
	going.SetFinalizers([]string{"longhorn.io"})

	harness := newPoolServerHarness(guardVolumeObject("detached", "unknown"), going,
		guardCopy(poolServerOne), guardCopy("worker-1"), guardCopy("worker-2"))

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	harness.requireLeftRunning(t, poolServerOne)
}

// The volume of a copy may be missing from the list because the two reads straddle a change.
func TestRecyclePoolServer_StopsForCopyOfUnlistedVolume(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(guardCopy(poolServerOne))
	err := harness.recycle(t, guardShortWait, poolServerOne)

	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.Contains(t, err.Error(), guardVolume)
	harness.requireLeftRunning(t, poolServerOne)
}

// Longhorn is already moving the copy away, so waiting does help.
func TestRecyclePoolServer_WaitsWhileCopyIsBeingMoved(t *testing.T) {
	t.Parallel()

	storage := []runtime.Object{
		guardVolumeObject("attached", "healthy"), guardCopy(poolServerOne, leavingCopy),
		guardCopy("worker-1"), guardCopy("worker-2"),
	}

	t.Run("moved in time", func(t *testing.T) {
		t.Parallel()

		harness := newPoolServerHarness(storage...)
		reads := &atomic.Int32{}

		harness.storage.PrependReactor("list", "replicas",
			func(k8stesting.Action) (bool, runtime.Object, error) {
				if reads.Add(1) == 2 {
					assert.NoError(t, harness.storage.Tracker().Create(
						longhornReplicaGVR(), guardCopy("worker-3"), "longhorn-system"))
				}

				return false, nil, nil
			})

		require.NoError(t, harness.recycle(t, guardLongWait, poolServerOne))
		assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
	})

	t.Run("never moved", func(t *testing.T) {
		t.Parallel()

		harness := newPoolServerHarness(storage...)
		err := harness.recycle(t, guardShortWait, poolServerOne)

		require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
		harness.requireLeftRunning(t, poolServerOne)
	})
}

// A volume that misses a copy, and has one on this server or is attached to it, must be
// whole again first, even with enough healthy copies recorded elsewhere.
func TestRecyclePoolServer_StopsWhileVolumeMissesCopy(t *testing.T) {
	t.Parallel()

	for _, robustness := range []string{"degraded", "faulted", "unknown", ""} {
		attachedHere := guardVolumeObject("attached", robustness)
		_ = unstructured.SetNestedField(
			attachedHere.Object, poolServerOne, "status", "currentNodeID")

		cases := map[string][]runtime.Object{
			"copy here": append(threeCopies(),
				guardVolumeObject("attached", robustness), guardCopy(poolServerOne)),
			"attached here": append(threeCopies(), attachedHere),
		}

		for name, storage := range cases {
			t.Run(name+", robustness "+robustness, func(t *testing.T) {
				t.Parallel()

				harness := newPoolServerHarness(storage...)
				err := harness.recycle(t, guardShortWait, poolServerOne)

				require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
				assert.Contains(t, err.Error(), guardVolume)
				assert.NotContains(t, harness.log.String(), "Cordoning")
				harness.requireLeftRunning(t, poolServerOne)
			})
		}
	}
}

// Longhorn normally stops judging a volume once it is detached. One that is still reported
// as missing a copy is not settled, even with enough healthy copies recorded elsewhere.
func TestRecyclePoolServer_StopsWhileDetachedVolumeMissesCopy(t *testing.T) {
	t.Parallel()

	for _, robustness := range []string{"degraded", "faulted"} {
		t.Run(robustness, func(t *testing.T) {
			t.Parallel()

			harness := newPoolServerHarness(append(threeCopies(),
				guardVolumeObject("detached", robustness), guardCopy(poolServerOne))...)
			err := harness.recycle(t, guardShortWait, poolServerOne)

			require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
			assert.Contains(t, err.Error(), guardVolume)
			assert.NotContains(t, harness.log.String(), "Cordoning")
			harness.requireLeftRunning(t, poolServerOne)
		})
	}
}

// volumeAttachedTo is a volume Longhorn reports as whole, in use on the given server.
func volumeAttachedTo(node string) *unstructured.Unstructured {
	volume := guardVolumeObject("attached", "healthy")
	_ = unstructured.SetNestedField(volume.Object, node, "status", "currentNodeID")

	return volume
}

// Longhorn can call a volume healthy for a while after the server of a copy failed. Before
// the server that uses the volume is emptied, its copies are therefore counted too.
func TestRecyclePoolServer_StopsWhileAttachedVolumeHasTooFewCopies(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(append(threeCopies(), volumeAttachedTo(poolServerOne))...)
	harness.markNodeUnready(t, "worker-3")

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.Contains(t, err.Error(), guardVolume)
	assert.NotContains(t, harness.log.String(), "Cordoning")
	harness.requireLeftRunning(t, poolServerOne)
}

// Longhorn may be allowed to keep two copies on one server. That is no reason to keep a
// server that has none of them.
func TestRecyclePoolServer_ProceedsWhenAttachedVolumeSharesAnotherServer(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(volumeAttachedTo(poolServerOne),
		guardCopy("worker-1"), guardCopy("worker-2"), secondCopy("worker-2"))
	require.NoError(t, harness.recycle(t, guardShortWait, poolServerOne))
	assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
}

func TestRecyclePoolServer_StopsWhenStorageCannotBeRead(t *testing.T) {
	t.Parallel()

	missingCRD := apierrors.NewNotFound(
		runtimeschema.GroupResource{Group: "longhorn.io", Resource: "volumes"}, "")

	tests := map[string]func(*poolServerHarness){
		"volumes": func(h *poolServerHarness) { h.failStorageList("volumes", errStorageUnreadable) },
		"copies":  func(h *poolServerHarness) { h.failStorageList("replicas", errStorageUnreadable) },
		"disks":   func(h *poolServerHarness) { h.failStorageList("nodes", errStorageUnreadable) },
		"Longhorn installed without its volume type": func(h *poolServerHarness) {
			h.failStorageList("volumes", missingCRD)
		},
		"servers": func(h *poolServerHarness) {
			h.clientset.PrependReactor("list", "nodes",
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errStorageUnreadable
				})
		},
		"server of a copy": func(h *poolServerHarness) {
			copyHere := secondCopy(poolServerOne)
			_ = unstructured.SetNestedField(copyHere.Object, int64(1), "spec", "nodeID")
			_, _ = h.storage.Resource(longhornReplicaGVR()).Namespace("longhorn-system").
				Create(context.Background(), copyHere, metav1.CreateOptions{})
		},
		"wanted number of copies": func(h *poolServerHarness) {
			volume := guardVolumeObject("attached", "healthy")
			unstructured.RemoveNestedField(volume.Object, "spec", "numberOfReplicas")
			_, _ = h.volumes().Update(context.Background(), volume, metav1.UpdateOptions{})
		},
	}

	for name, breakStorage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			harness := newPoolServerHarness(sparesOnPoolServers()...)
			breakStorage(harness)

			err := harness.recycle(t, guardShortWait, poolServerOne)
			require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
			harness.requireLeftRunning(t, poolServerOne)
		})
	}
}

func (h *poolServerHarness) failStorageList(resource string, failure error) {
	h.storage.PrependReactor("list", resource,
		func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, failure })
}

func (h *poolServerHarness) volumes() dynamic.ResourceInterface {
	return h.storage.Resource(talosprovisioner.LonghornVolumeGVRForTest()).
		Namespace("longhorn-system")
}

func TestRecyclePoolServer_StopsWhenHetznerInventoryCannotBeRead(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)
	harness.refuseNetworkRead = true

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.True(
		t,
		hcloud.IsError(err, hcloud.ErrorCodeForbidden),
		"expected Hetzner error in %v",
		err,
	)
	assert.Empty(t, harness.deletedServers())
	harness.requireLeftRunning(t, poolServerOne)
}

func TestRecyclePoolServer_ProceedsWithoutLonghorn(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness()
	harness.refuseNetworkRead = true
	harness.failStorageList("volumes", apierrors.NewNotFound(
		runtimeschema.GroupResource{Group: "longhorn.io", Resource: "volumes"}, ""))
	require.NoError(t, harness.clientset.CoreV1().Namespaces().Delete(
		t.Context(), "longhorn-system", metav1.DeleteOptions{}))

	require.NoError(t, harness.recycle(t, guardShortWait, poolServerOne))
	assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
}

// Deleting the first server disturbs a volume. The second must not go until that
// volume has all its copies again, and must stay if that never happens.
func TestRecyclePoolServers_SecondWaitsForStorageAfterFirst(t *testing.T) {
	t.Parallel()

	t.Run("rebuilt in time", func(t *testing.T) {
		t.Parallel()

		harness := newPoolServerHarness(sparesOnPoolServers()...)
		reads := harness.degradeAfterFirstDelete(t, 2)

		require.NoError(t, harness.recycle(t, guardLongWait, poolServerOne, poolServerTwo))
		assert.Equal(t, []string{poolServerOne, poolServerTwo}, harness.deletedServers())
		assert.GreaterOrEqual(t, reads.Load(), int32(2), "the second server must have waited")
		assert.Contains(t, harness.log.String(), "Waiting for storage")
	})

	t.Run("never rebuilt", func(t *testing.T) {
		t.Parallel()

		harness := newPoolServerHarness(sparesOnPoolServers()...)
		harness.degradeAfterFirstDelete(t, 0)

		err := harness.recycle(t, guardShortWait, poolServerOne, poolServerTwo)
		require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
		assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
		harness.requireLeftRunning(t, poolServerTwo)
	})
}

// degradeAfterFirstDelete degrades the volume once the first server is deleted and
// heals it at the given storage read after that; zero never heals it. It returns the
// number of reads since the delete.
func (h *poolServerHarness) degradeAfterFirstDelete(t *testing.T, healAtRead int32) *atomic.Int32 {
	t.Helper()

	reads := &atomic.Int32{}
	set := func(robustness string) {
		assert.NoError(t, h.storage.Tracker().Update(
			talosprovisioner.LonghornVolumeGVRForTest(),
			guardVolumeObject("attached", robustness), "longhorn-system"))
	}

	h.onDelete = func(server string) {
		if server != poolServerOne {
			return
		}

		set("degraded")
		h.storage.PrependReactor("list", "volumes",
			func(k8stesting.Action) (bool, runtime.Object, error) {
				if reads.Add(1) == healAtRead {
					set("healthy")
				}

				return false, nil, nil
			})
	}

	return reads
}

// Emptying a server moves its volumes, so storage is checked once more before the
// delete. A server that fails that check must take workloads again.
func TestRecyclePoolServer_ReopensServerWhenStorageDegradesDuringDrain(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)

	harness.degradeDuringDrain(t)

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.Contains(t, harness.log.String(), "Draining "+poolServerOne)
	assert.Empty(t, harness.deletedServers())
	harness.requireLeftRunning(t, poolServerOne)
}

// degradeDuringDrain makes the volume miss a copy while the server is being emptied.
func (h *poolServerHarness) degradeDuringDrain(t *testing.T) {
	t.Helper()

	h.clientset.PrependReactor("list", "pods",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			_, err := h.volumes().Update(context.Background(),
				guardVolumeObject("attached", "degraded"), metav1.UpdateOptions{})
			assert.NoError(t, err)

			return false, nil, nil
		})
}

// closeServer closes the server for new workloads before the recycle starts.
func (h *poolServerHarness) closeServer(t *testing.T, name string, annotations map[string]string) {
	t.Helper()

	node, err := h.clientset.CoreV1().Nodes().Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)

	node.Spec.Unschedulable = true
	node.Annotations = annotations

	_, err = h.clientset.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// A server someone closed for new workloads must stay closed when it is not deleted.
func TestRecyclePoolServer_KeepsServerClosedThatWasClosedBefore(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)
	harness.degradeDuringDrain(t)
	harness.closeServer(t, poolServerOne, nil)

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.Empty(t, harness.deletedServers())

	node, err := harness.clientset.CoreV1().Nodes().Get(
		t.Context(), poolServerOne, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, node.Spec.Unschedulable, "KSail must not undo someone else's decision")
}

// A server that an interrupted KSail upgrade left closed is KSail's own to reopen.
func TestRecyclePoolServer_ReopensServerThatKSailClosed(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)
	harness.degradeDuringDrain(t)
	harness.closeServer(t, poolServerOne,
		map[string]string{testImageUpgradeCordonAnnotation: "true"})

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	harness.requireLeftRunning(t, poolServerOne)
}

func TestRecyclePoolServer_ReopensServerWhenHetznerRefusesToDeleteIt(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)
	harness.refuseDelete = true

	require.Error(t, harness.recycle(t, guardShortWait, poolServerOne, poolServerTwo))
	assert.Contains(t, harness.log.String(), "Draining "+poolServerOne)
	harness.requireLeftRunning(t, poolServerOne)
	harness.requireLeftRunning(t, poolServerTwo)
}

// One failed read of the servers must not end the update.
func TestRecyclePoolServer_RetriesReadingServers(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(sparesOnPoolServers()...)
	reads := &atomic.Int32{}

	harness.clientset.PrependReactor("list", "nodes",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			if reads.Add(1) == 1 {
				return true, nil, errStorageUnreadable
			}

			return false, nil, nil
		})

	require.NoError(t, harness.recycle(t, guardLongWait, poolServerOne))
	assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
}

// A server missing from Kubernetes can still hold copies: Longhorn records them under
// the server's name.
func TestRecyclePoolServer_ChecksStorageOfUnregisteredServer(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(
		guardVolumeObject("detached", "unknown"),
		guardCopy(poolServerOne), guardCopy("worker-1"), guardCopy("worker-2"),
	)
	require.NoError(t, harness.clientset.CoreV1().Nodes().Delete(
		t.Context(), poolServerOne, metav1.DeleteOptions{}))

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	assert.Empty(t, harness.deletedServers())
	assert.Contains(t, err.Error(), poolServerOne)
}

// After an interrupted update, Kubernetes and Longhorn can still report a healthy copy
// on the server that was deleted. The next update must retain the only remaining copy.
func TestRecyclePoolServer_IgnoresCopyOnServerDeletedInEarlierRun(t *testing.T) {
	t.Parallel()

	volume := guardVolumeObject("detached", "unknown")
	require.NoError(t, unstructured.SetNestedField(
		volume.Object, int64(1), "spec", "numberOfReplicas"))

	harness := newPoolServerHarness(volume, guardCopy(poolServerOne), guardCopy(poolServerTwo))
	harness.networkMembers = []int64{harness.servers[poolServerOne].id}

	err := harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	assert.Contains(t, err.Error(), guardVolume)
	assert.Empty(t, harness.deletedServers())
	harness.requireLeftRunning(t, poolServerOne)
}

// Kubernetes can still show a server as Ready just after it was deleted. Its copy must
// not justify deleting the next server, or the last copy goes too.
func TestRecyclePoolServers_NeverCountsCopyOnServerDeletedInThisRun(t *testing.T) {
	t.Parallel()

	volume := guardVolumeObject("detached", "unknown")
	require.NoError(t, unstructured.SetNestedField(
		volume.Object, int64(1), "spec", "numberOfReplicas"))

	harness := newPoolServerHarness(volume, guardCopy(poolServerOne), guardCopy(poolServerTwo))
	// Retain the network membership in the fixture to exercise the same-run exclusion.
	harness.clientset.PrependReactor("delete", "nodes",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errStorageUnreadable
		})

	err := harness.recycle(t, guardShortWait, poolServerOne, poolServerTwo)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
	harness.requireLeftRunning(t, poolServerTwo)
}

// A node whose name and address both differ from the server's is still found by the
// provider ID the cloud controller sets.
func TestRecyclePoolServer_FindsStorageByProviderID(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(
		guardVolumeObject("detached", "unknown"),
		guardCopy("renamed"), guardCopy("worker-1"), guardCopy("worker-2"),
	)
	require.NoError(t, harness.clientset.CoreV1().Nodes().Delete(
		t.Context(), poolServerOne, metav1.DeleteOptions{}))

	renamed := guardReadyNode("renamed", "10.0.9.9")
	renamed.Spec.ProviderID = "hcloud://" + strconv.FormatInt(harness.servers[poolServerOne].id, 10)
	_, err := harness.clientset.CoreV1().Nodes().Create(
		t.Context(), renamed, metav1.CreateOptions{})
	require.NoError(t, err)

	err = harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	assert.Empty(t, harness.deletedServers())
}

// A node with another name and no provider ID is still found by its address.
func TestRecyclePoolServer_FindsStorageByAddress(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(
		guardVolumeObject("detached", "unknown"),
		guardCopy("renamed"), guardCopy("worker-1"), guardCopy("worker-2"),
	)
	require.NoError(t, harness.clientset.CoreV1().Nodes().Delete(
		t.Context(), poolServerOne, metav1.DeleteOptions{}))

	_, err := harness.clientset.CoreV1().Nodes().Create(t.Context(),
		guardReadyNode("renamed", "10.0.1.1"), metav1.CreateOptions{})
	require.NoError(t, err)

	err = harness.recycle(t, guardShortWait, poolServerOne)
	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerHoldsStorage)
	assert.Empty(t, harness.deletedServers())
}

// Only a changed boot image leaves a mark that makes the next update try again. After any
// other change that needs new servers, the user must be told.
func TestRecycleFailureSaysWhenNextUpdateDoesNotRepeatIt(t *testing.T) {
	t.Parallel()

	failure := talosprovisioner.ErrPoolServerHoldsStorage

	err := talosprovisioner.ExplainRecycleFailureForTest(failure, false)
	require.ErrorIs(t, err, failure)
	assert.Contains(t, err.Error(), "the next update does not repeat")

	err = talosprovisioner.ExplainRecycleFailureForTest(failure, true)
	assert.Equal(t, failure, err)
	assert.NoError(t, talosprovisioner.ExplainRecycleFailureForTest(nil, false))
}
