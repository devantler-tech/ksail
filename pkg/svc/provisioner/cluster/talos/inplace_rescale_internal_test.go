package talosprovisioner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	rescaleCluster      = "rescale"
	rescaleFromType     = "cx33"
	rescaleToType       = "cx43"
	rescaleArmType      = "cax31"
	rescaleLocation     = "fsn1"
	rescaleFloatingIPID = 7
	rescaleFirstBoot    = "boot-1"
)

// rescaleRecorder records the side effects of an in-place rescale in order.
type rescaleRecorder struct {
	mu     sync.Mutex
	events []string
}

func (recorder *rescaleRecorder) add(event string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()

	recorder.events = append(recorder.events, event)
}

func (recorder *rescaleRecorder) list() []string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()

	return slices.Clone(recorder.events)
}

// rescaleNode is one fake Hetzner server and the Kubernetes node it backs.
type rescaleNode struct {
	id         int64
	name       string
	role       string
	ip         string
	status     string
	serverType string
	disk       int
	memberID   uint64
}

// rescaleAPI fakes the Hetzner API an in-place rescale talks to. Server actions
// change the fake state and are recorded; hooks let a test react to them.
type rescaleAPI struct {
	t        *testing.T
	recorder *rescaleRecorder

	mu               sync.Mutex
	nodes            []*rescaleNode
	floatingIPHolder int64
	hasFloatingIP    bool
	failChangeType   bool
	onShutdown       func(node *rescaleNode)
	onPowerOn        func(node *rescaleNode)
}

func rescaleServerType(id int, name, architecture string, disk int) map[string]any {
	return map[string]any{
		"id": id, "name": name, "description": "", "cores": 2, "memory": 4,
		"disk": disk, "storage_type": "local", "cpu_type": "shared",
		"architecture": architecture,
		"locations":    []map[string]any{{"id": 1, "name": rescaleLocation, "available": true}},
	}
}

func rescaleServerTypes() map[string]map[string]any {
	return map[string]map[string]any{
		rescaleFromType: rescaleServerType(1, rescaleFromType, "x86", 80),
		rescaleToType:   rescaleServerType(2, rescaleToType, "x86", 160),
		rescaleArmType:  rescaleServerType(3, rescaleArmType, "arm", 160),
	}
}

// serverTypeName resolves a change_type request's server type, sent as an ID
// or a name, to the type's name.
func serverTypeName(ref schema.IDOrName) string {
	if ref.Name != "" {
		return ref.Name
	}

	for typeName, serverType := range rescaleServerTypes() {
		if serverType["id"] == int(ref.ID) {
			return typeName
		}
	}

	return ""
}

// newRescaleNodes returns three control planes and one worker on the old type.
func newRescaleNodes() []*rescaleNode {
	node := func(id int64, name, role string, memberID uint64) *rescaleNode {
		return &rescaleNode{
			id: id, name: rescaleCluster + "-" + name, role: role,
			ip: "10.0.0." + strconv.FormatInt(id, 10), status: "running",
			serverType: rescaleFromType, disk: 80, memberID: memberID,
		}
	}

	return []*rescaleNode{
		node(1, "control-plane-1", RoleControlPlane, quorumTarget),
		node(2, "control-plane-2", RoleControlPlane, quorumSurvivor),
		node(3, "control-plane-3", RoleControlPlane, quorumThird),
		node(4, "worker-1", RoleWorker, 0),
	}
}

func (api *rescaleAPI) serverJSON(node *rescaleNode) map[string]any {
	nodeType := hetzner.NodeTypeWorker
	if node.role == RoleControlPlane {
		nodeType = hetzner.NodeTypeControlPlane
	}

	return map[string]any{
		"id": node.id, "name": node.name, "status": node.status,
		"public_net": map[string]any{
			"ipv4": map[string]any{"ip": node.ip, "blocked": false, "dns_ptr": ""},
			"ipv6": nil, "floating_ips": []int64{},
		},
		"private_net":       []any{},
		"server_type":       rescaleServerTypes()[node.serverType],
		"location":          map[string]any{"id": 1, "name": rescaleLocation},
		"primary_disk_size": node.disk,
		"labels": map[string]string{
			hetzner.LabelOwned: "true", hetzner.LabelClusterName: rescaleCluster,
			hetzner.LabelNodeType: nodeType,
		},
		"created": "2026-07-02T00:00:00+00:00",
	}
}

func (api *rescaleAPI) nodeByID(id int64) *rescaleNode {
	for _, node := range api.nodes {
		if node.id == id {
			return node
		}
	}

	return nil
}

func (api *rescaleAPI) writeJSON(writer http.ResponseWriter, value any) {
	writer.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(writer).Encode(value)
	if err != nil {
		api.t.Errorf("encode response: %v", err)
	}
}

func (api *rescaleAPI) listServers(writer http.ResponseWriter, request *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()

	name := request.URL.Query().Get("name")
	servers := []map[string]any{}

	for _, node := range api.nodes {
		if name == "" || name == node.name {
			servers = append(servers, api.serverJSON(node))
		}
	}

	api.writeJSON(writer, map[string]any{"servers": servers})
}

func (api *rescaleAPI) getServer(writer http.ResponseWriter, request *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()

	id, _ := strconv.ParseInt(request.PathValue("id"), 10, 64)

	node := api.nodeByID(id)
	if node == nil {
		writer.WriteHeader(http.StatusNotFound)
		api.writeJSON(
			writer,
			map[string]any{"error": map[string]any{"code": "not_found", "message": "gone"}},
		)

		return
	}

	api.writeJSON(writer, map[string]any{"server": api.serverJSON(node)})
}

func (api *rescaleAPI) serverAction(writer http.ResponseWriter, request *http.Request) {
	id, _ := strconv.ParseInt(request.PathValue("id"), 10, 64)
	command := request.PathValue("command")

	api.mu.Lock()
	node := api.nodeByID(id)

	var hook func(*rescaleNode)

	switch command {
	case "shutdown", "poweroff":
		node.status = "off"
		api.recorder.add(command + ":" + node.name)
		hook = api.onShutdown
	case "poweron":
		node.status = "running"
		api.recorder.add("poweron:" + node.name)
		hook = api.onPowerOn
	case "change_type":
		var body schema.ServerActionChangeTypeRequest

		_ = json.NewDecoder(request.Body).Decode(&body)
		api.recorder.add("change_type:" + node.name + ":" + serverTypeName(body.ServerType) +
			":upgrade_disk=" + strconv.FormatBool(body.UpgradeDisk))

		if api.failChangeType {
			api.mu.Unlock()
			writer.WriteHeader(http.StatusUnprocessableEntity)
			api.writeJSON(writer, map[string]any{
				"error": map[string]any{"code": "invalid_input", "message": "change refused"},
			})

			return
		}

		node.serverType = serverTypeName(body.ServerType)
	default:
		api.t.Errorf("unexpected server action %q", command)
	}
	api.mu.Unlock()

	if hook != nil {
		hook(node)
	}

	api.writeJSON(writer, map[string]any{"action": rescaleAction()})
}

func rescaleAction() map[string]any {
	return map[string]any{
		"id": 1, "command": "action", "status": "success", "progress": 100,
		"started": "2026-07-02T00:00:00+00:00", "finished": "2026-07-02T00:00:00+00:00",
		"resources": []any{}, "error": nil,
	}
}

func (api *rescaleAPI) floatingIPs(writer http.ResponseWriter, _ *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()

	if !api.hasFloatingIP {
		api.writeJSON(writer, map[string]any{"floating_ips": []any{}})

		return
	}

	var holder any
	if api.floatingIPHolder != 0 {
		holder = api.floatingIPHolder
	}

	api.writeJSON(writer, map[string]any{"floating_ips": []any{
		map[string]any{
			"id":            rescaleFloatingIPID,
			"name":          rescaleCluster + hetzner.FloatingIPSuffix,
			"description":   "",
			"ip":            "192.0.2.10",
			"type":          "ipv4",
			"server":        holder,
			"dns_ptr":       []any{},
			"home_location": map[string]any{"id": 1, "name": rescaleLocation},
			"blocked":       false,
			"protection":    map[string]any{"delete": false},
			"labels": map[string]string{
				hetzner.LabelOwned:       "true",
				hetzner.LabelClusterName: rescaleCluster,
			},
			"created": "2026-07-02T00:00:00+00:00",
		},
	}})
}

func (api *rescaleAPI) start() *hetzner.Provider {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /servers", api.listServers)
	mux.HandleFunc("GET /servers/{id}", api.getServer)
	mux.HandleFunc("POST /servers/{id}/actions/{command}", api.serverAction)
	mux.HandleFunc("GET /actions", func(writer http.ResponseWriter, _ *http.Request) {
		api.writeJSON(writer, map[string]any{"actions": []any{rescaleAction()}})
	})
	mux.HandleFunc("GET /server_types", func(writer http.ResponseWriter, request *http.Request) {
		types := []any{}
		if serverType, ok := rescaleServerTypes()[request.URL.Query().Get("name")]; ok {
			types = append(types, serverType)
		}

		api.writeJSON(writer, map[string]any{"server_types": types})
	})
	mux.HandleFunc("GET /floating_ips", api.floatingIPs)

	srv := httptest.NewServer(mux)
	api.t.Cleanup(srv.Close)

	return hetzner.NewProvider(hcloud.NewClient(
		hcloud.WithToken("test-token"),
		hcloud.WithEndpoint(srv.URL),
		hcloud.WithPollOpts(hcloud.PollOpts{BackoffFunc: hcloud.ConstantBackoff(time.Millisecond)}),
	))
}

// rescaleHarness wires a provisioner to the fake Hetzner API, a fake Kubernetes
// API, a fake etcd and fake reachability checks, all recording into one log.
type rescaleHarness struct {
	api       *rescaleAPI
	recorder  *rescaleRecorder
	clientset *fake.Clientset
	prov      *Provisioner
	// etcdUnhealthy, when set, makes the etcd gate see an alarm.
	etcdUnhealthy func() bool
	// etcdUnreadable makes every etcd connection fail.
	etcdUnreadable bool
}

func newRescaleHarness(t *testing.T, opts v1alpha1.OptionsHetzner) *rescaleHarness {
	t.Helper()

	recorder := &rescaleRecorder{}
	api := &rescaleAPI{t: t, recorder: recorder, nodes: newRescaleNodes()}
	harness := &rescaleHarness{api: api, recorder: recorder, clientset: fake.NewClientset()}

	for _, node := range api.nodes {
		_, err := harness.clientset.CoreV1().Nodes().Create(
			t.Context(), readyRescaleNode(node, rescaleFirstBoot), metav1.CreateOptions{},
		)
		require.NoError(t, err)
	}

	api.onPowerOn = func(node *rescaleNode) { harness.bootAgain(t, node) }

	if opts.ControlPlaneServerType == "" {
		opts.ControlPlaneServerType = rescaleToType
	}

	if opts.WorkerServerType == "" {
		opts.WorkerServerType = rescaleToType
	}

	prov := NewProvisioner(nil, nil).
		WithHetznerOptions(opts).
		WithInfraProvider(api.start()).
		WithLogWriter(io.Discard)

	prov.etcdObservationOpener = harness.openEtcd
	prov.nodeReachabilityCheck = func(_ context.Context, ip string) error {
		recorder.add("talos-api:" + harness.nameForIP(ip))

		return nil
	}
	prov.apiEndpointReachabilityCheck = func(context.Context, string, time.Duration) error {
		recorder.add("endpoint-answers")

		return nil
	}
	prov.rescaleWaits = rescaleWaits{
		controlPlaneHealth: 50 * time.Millisecond,
		floatingIPHandover: 50 * time.Millisecond,
		nodeReady:          2 * time.Second,
		interval:           5 * time.Millisecond,
	}

	harness.prov = prov

	return harness
}

// bootAgain makes a powered-on server's node report a new boot ID, as a real
// node does after it boots.
func (harness *rescaleHarness) bootAgain(t *testing.T, node *rescaleNode) {
	t.Helper()

	nodes := harness.clientset.CoreV1().Nodes()

	k8sNode, err := nodes.Get(context.Background(), node.name, metav1.GetOptions{})
	if err != nil {
		t.Errorf("get node %s: %v", node.name, err)

		return
	}

	k8sNode.Status.NodeInfo.BootID = "boot-after-" + node.name

	_, err = nodes.UpdateStatus(context.Background(), k8sNode, metav1.UpdateOptions{})
	if err != nil {
		t.Errorf("update node %s: %v", node.name, err)
	}
}

func readyRescaleNode(node *rescaleNode, bootID string) *corev1.Node {
	return &corev1.Node{
		Name: node.name,
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: node.ip}},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
			NodeInfo: corev1.NodeSystemInfo{BootID: bootID},
		},
	}
}

func (harness *rescaleHarness) unschedulable(t *testing.T, name string) bool {
	t.Helper()

	node, err := harness.clientset.CoreV1().Nodes().Get(
		context.Background(), name, metav1.GetOptions{},
	)
	if err != nil {
		t.Errorf("get node %s: %v", name, err)

		return false
	}

	return node.Spec.Unschedulable
}

func (harness *rescaleHarness) nameForIP(address string) string {
	for _, node := range harness.api.nodes {
		if node.ip == address {
			return node.name
		}
	}

	return address
}

func (harness *rescaleHarness) openEtcd(
	_ context.Context,
	nodeIP string,
) (etcdObservationClient, error) {
	harness.recorder.add("etcd:" + harness.nameForIP(nodeIP))

	if harness.etcdUnreadable {
		return nil, errObservationRPC
	}

	for _, node := range harness.api.nodes {
		if node.ip != nodeIP || node.role != RoleControlPlane {
			continue
		}

		client := healthyObservationClient(node.memberID)
		if harness.etcdUnhealthy != nil && harness.etcdUnhealthy() {
			client.alarms = &machineapi.EtcdAlarmListResponse{Messages: []*machineapi.EtcdAlarm{{
				MemberAlarms: []*machineapi.EtcdMemberAlarm{{
					MemberId: node.memberID, Alarm: machineapi.EtcdMemberAlarm_NOSPACE,
				}},
			}}}
		}

		return client, nil
	}

	return nil, errObservationRPC
}

func rescaleResult(fields ...string) *clusterupdate.UpdateResult {
	result := clusterupdate.NewEmptyUpdateResult()
	for _, field := range fields {
		result.InPlaceRescale = append(result.InPlaceRescale, clusterupdate.Change{
			Field: field, Category: clusterupdate.ChangeCategoryInPlaceRescale,
		})
	}

	return result
}

func controlPlaneGate() []string {
	return []string{
		"etcd:" + rescaleCluster + "-control-plane-1",
		"etcd:" + rescaleCluster + "-control-plane-2",
		"etcd:" + rescaleCluster + "-control-plane-3",
	}
}

func rescaleSteps(name string) []string {
	return []string{
		"shutdown:" + name,
		"change_type:" + name + ":" + rescaleToType + ":upgrade_disk=false",
		"poweron:" + name,
		"talos-api:" + name,
	}
}

func eventsFor(events []string, name string) []string {
	var out []string

	for _, event := range events {
		if strings.HasPrefix(event, "etcd:") {
			continue
		}

		if strings.HasSuffix(event, ":"+name) || strings.Contains(event, ":"+name+":") {
			out = append(out, event)
		}
	}

	return out
}

// TestApplyServerTypeChanges_RescalesWorkersThenControlPlanesBehindGates proves
// the order of an in-place rescale: workers first, then each control plane only
// after etcd and every control plane were proven healthy, and again before the
// next one is touched. Every type change keeps the disk.
func TestApplyServerTypeChanges_RescalesWorkersThenControlPlanesBehindGates(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{})
	result := rescaleResult(
		"provider.hetzner.controlPlaneServerType", "provider.hetzner.workerServerType",
	)

	err := harness.prov.applyServerTypeChangesWithClient(
		t.Context(), harness.clientset, rescaleCluster, result,
	)
	require.NoError(t, err)

	var want []string

	want = append(want, rescaleSteps(rescaleCluster+"-worker-1")...)
	for index := 1; index <= 3; index++ {
		name := rescaleCluster + "-control-plane-" + strconv.Itoa(index)

		want = append(want, controlPlaneGate()...)
		want = append(want, rescaleSteps(name)...)
		want = append(want, controlPlaneGate()...)
	}

	assert.Equal(t, want, harness.recorder.list())
	assert.Len(t, result.AppliedChanges, 4)
	assert.Empty(t, result.FailedChanges)

	for _, node := range harness.api.nodes {
		assert.Equal(t, rescaleToType, node.serverType, node.name)
		assert.False(t, harness.unschedulable(t, node.name), "%s must be uncordoned", node.name)
	}
}

// TestRescaleRoleInPlace_UnreadableGateTouchesNothing proves the gate fails
// closed: when etcd health cannot be read, no server is drained or powered off.
func TestRescaleRoleInPlace_UnreadableGateTouchesNothing(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{})
	harness.etcdUnreadable = true
	result := rescaleResult("provider.hetzner.controlPlaneServerType")

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleControlPlane, result,
	)

	require.ErrorIs(t, err, ErrControlPlaneUnhealthy)
	require.ErrorIs(t, err, ErrEtcdObservationIncomplete)

	for _, event := range harness.recorder.list() {
		assert.True(t, strings.HasPrefix(event, "etcd:"), "unexpected side effect %q", event)
	}

	assert.Len(t, result.FailedChanges, 1)

	for _, node := range harness.api.nodes {
		assert.Equal(t, rescaleFromType, node.serverType, node.name)
		assert.Equal(t, "running", node.status, node.name)
		assert.False(t, harness.unschedulable(t, node.name), "%s must not be cordoned", node.name)
	}
}

// TestRescaleRoleInPlace_UnhealthyAfterFirstStopsTheRest proves a control plane
// that does not come back healthy stops the update: it stays cordoned and the
// remaining control planes are not touched.
func TestRescaleRoleInPlace_UnhealthyAfterFirstStopsTheRest(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{})

	var poweredOn sync.Once

	unhealthy := make(chan struct{})
	previous := harness.api.onPowerOn
	harness.api.onPowerOn = func(node *rescaleNode) {
		previous(node)
		poweredOn.Do(func() { close(unhealthy) })
	}
	harness.etcdUnhealthy = func() bool {
		select {
		case <-unhealthy:
			return true
		default:
			return false
		}
	}

	result := rescaleResult("provider.hetzner.controlPlaneServerType")

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleControlPlane, result,
	)

	require.ErrorIs(t, err, ErrControlPlaneUnhealthy)
	require.ErrorIs(t, err, ErrEtcdQuorumUnproven)

	first := rescaleCluster + "-control-plane-1"
	events := harness.recorder.list()

	assert.Equal(t, rescaleSteps(first), eventsFor(events, first))
	assert.NotContains(t, events, "shutdown:"+rescaleCluster+"-control-plane-2")
	assert.NotContains(t, events, "shutdown:"+rescaleCluster+"-control-plane-3")
	assert.True(t, harness.unschedulable(t, first), "a node that failed its gate stays cordoned")
	assert.Empty(t, result.AppliedChanges)
	assert.Len(t, result.FailedChanges, 1)
}

// TestRescaleRoleInPlace_IneligibleServerTouchesNothing proves every server is
// checked before the first is touched: one whose disk is bigger than the new
// type's stops the rescale before any server is read by the gate or changed.
func TestRescaleRoleInPlace_IneligibleServerTouchesNothing(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{})
	harness.api.nodes[2].disk = 240

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleControlPlane, rescaleResult(),
	)

	require.ErrorIs(t, err, ErrInPlaceRescaleIneligible)
	assert.Empty(t, harness.recorder.list())
}

// TestRescaleRoleInPlace_FloatingIPHandover proves the control plane holding the
// API floating IP is only given its new type once Talos moved the address to
// another control plane and the API answers on it again.
func TestRescaleRoleInPlace_FloatingIPHandover(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{FloatingIPEnabled: true})
	harness.api.hasFloatingIP = true
	harness.api.floatingIPHolder = 1
	// Talos: the VIP leader resigns on shutdown and the next leader claims it.
	harness.api.onShutdown = func(node *rescaleNode) {
		harness.api.mu.Lock()
		defer harness.api.mu.Unlock()

		if harness.api.floatingIPHolder == node.id {
			harness.api.floatingIPHolder = node.id%3 + 1
		}
	}

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleControlPlane, rescaleResult(),
	)
	require.NoError(t, err)

	events := harness.recorder.list()
	first := rescaleCluster + "-control-plane-1"
	shutdown := slices.Index(events, "shutdown:"+first)
	answers := slices.Index(events, "endpoint-answers")
	changeType := slices.Index(events, "change_type:"+first+":"+rescaleToType+":upgrade_disk=false")

	require.GreaterOrEqual(t, shutdown, 0)
	assert.Less(t, shutdown, answers, "the endpoint is checked after the shutdown")
	assert.Less(t, answers, changeType, "the type changes only after the handover")
}

// TestRescaleRoleInPlace_FloatingIPStuckPowersBackOn proves a floating IP that
// does not move off its holder stops the rescale before the type changes and
// powers the server back on as it was.
func TestRescaleRoleInPlace_FloatingIPStuckPowersBackOn(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{FloatingIPEnabled: true})
	harness.api.hasFloatingIP = true
	harness.api.floatingIPHolder = 1

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleControlPlane, rescaleResult(),
	)

	require.ErrorIs(t, err, ErrFloatingIPHandoverFailed)

	first := rescaleCluster + "-control-plane-1"
	assert.Equal(t, []string{"shutdown:" + first, "poweron:" + first},
		eventsFor(harness.recorder.list(), first))
	assert.Equal(t, rescaleFromType, harness.api.nodes[0].serverType)
	assert.NotContains(t, harness.recorder.list(), "shutdown:"+rescaleCluster+"-control-plane-2")
}

// TestRescaleRoleInPlace_ChangeTypeFailurePowersBackOn proves a refused type
// change powers the server back on and stops before the next server.
func TestRescaleRoleInPlace_ChangeTypeFailurePowersBackOn(t *testing.T) {
	t.Parallel()

	harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{})
	harness.api.failChangeType = true

	err := harness.prov.rescaleRoleInPlace(
		t.Context(), harness.clientset, rescaleCluster, RoleWorker, rescaleResult(),
	)
	require.Error(t, err)

	worker := rescaleCluster + "-worker-1"
	assert.Equal(t, []string{
		"shutdown:" + worker,
		"change_type:" + worker + ":" + rescaleToType + ":upgrade_disk=false",
		"poweron:" + worker,
	}, harness.recorder.list())
	assert.Equal(t, "running", harness.api.nodes[3].status)
	assert.True(t, harness.unschedulable(t, worker), "a failed rescale leaves the node cordoned")
}

// TestMergeServerTypeChanges_ClassifiesFromLiveServers proves the plan names a
// server-type change an in-place rescale only when every server can keep its
// disk, keeps a rolling recreate (with the reason) otherwise, and that the
// DiffConfig pass reports in-place rescales only.
//
//nolint:funlen // Table-driven test with one case per classification.
func TestMergeServerTypeChanges_ClassifiesFromLiveServers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		desired      string
		rescaleOnly  bool
		mutate       func([]*rescaleNode) []*rescaleNode
		wantCategory clusterupdate.ChangeCategory
		wantReason   string
		wantNone     bool
	}{
		{
			name:         "bigger type rescales in place",
			desired:      rescaleToType,
			wantCategory: clusterupdate.ChangeCategoryInPlaceRescale,
			wantReason:   "resized in place",
		},
		{
			name:         "architecture change rolls",
			desired:      rescaleArmType,
			wantCategory: clusterupdate.ChangeCategoryRollingRecreate,
			wantReason:   "CPU architecture",
		},
		{
			name: "architecture change is left out of DiffConfig", desired: rescaleArmType,
			rescaleOnly: true, wantNone: true,
		},
		{
			name: "two control planes still need a recreate", desired: rescaleToType,
			mutate: func(nodes []*rescaleNode) []*rescaleNode {
				return slices.Delete(nodes, 2, 3)
			},
			wantCategory: clusterupdate.ChangeCategoryRecreateRequired,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			harness := newRescaleHarness(t, v1alpha1.OptionsHetzner{
				ControlPlaneServerType: testCase.desired, WorkerServerType: rescaleFromType,
			})
			if testCase.mutate != nil {
				harness.api.nodes = testCase.mutate(harness.api.nodes)
			}

			diff := clusterupdate.NewEmptyUpdateResult()
			harness.prov.mergeServerTypeChanges(
				t.Context(),
				rescaleCluster,
				diff,
				testCase.rescaleOnly,
			)

			if testCase.wantNone {
				assert.Zero(t, diff.TotalChanges())

				return
			}

			require.Len(t, diff.AllChanges(), 1)

			change := diff.AllChanges()[0]
			assert.Equal(t, "provider.hetzner.controlPlaneServerType", change.Field)
			assert.Equal(t, testCase.wantCategory, change.Category)
			assert.Contains(t, change.Reason, testCase.wantReason)

			// A second pass never classifies the same role twice.
			harness.prov.mergeServerTypeChanges(t.Context(), rescaleCluster, diff, false)
			assert.Len(t, diff.AllChanges(), 1)
		})
	}
}
