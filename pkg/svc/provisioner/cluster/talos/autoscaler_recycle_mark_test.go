package talosprovisioner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

const recyclePendingAnnotation = "ksail.io/autoscaler-recycle-pending"

// recycleMarkFixture is a cluster whose autoscaler servers can be replaced through the
// real update step: a Hetzner project with servers, and a cluster that keeps the Secret.
type recycleMarkFixture struct {
	client *fake.Clientset
	url    string

	mutex sync.Mutex
	// servers and deleted are Hetzner server IDs; protected ones refuse deletion.
	servers, deleted, protected []int
	// failListing makes the next server listing fail, before any server is deleted.
	failListing bool
	// onDelete runs after a deletion, with the mutex held.
	onDelete func(id int)
}

func newRecycleMarkFixture(t *testing.T) *recycleMarkFixture {
	t.Helper()

	fixture := &recycleMarkFixture{client: autoscalerImageRetryClient(t)}
	_, err := fixture.client.CoreV1().Nodes().Create(
		t.Context(), nodeWithIP("static-worker", "10.0.0.2"), metav1.CreateOptions{},
	)
	require.NoError(t, err)

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			fixture.serve(t, writer, request)
		}),
	)
	t.Cleanup(server.Close)

	fixture.url = server.URL

	return fixture
}

func (f *recycleMarkFixture) serve(
	t *testing.T, writer http.ResponseWriter, request *http.Request,
) {
	t.Helper()

	path := request.URL.Path

	switch {
	case strings.HasPrefix(path, "/api/v1/namespaces/kube-system/secrets/"):
		serveAutoscalerRetrySecret(t, f.client, writer, request)
	case path == "/apis/apps/v1/namespaces/kube-system/deployments":
		serveAutoscalerRetryDeploymentList(t, f.client, writer, request)
	case path == "/servers":
		f.listServers(writer)
	case strings.HasPrefix(path, "/servers/") && request.Method == http.MethodDelete:
		f.deleteServer(t, writer, strings.TrimPrefix(path, "/servers/"))
	case recycleMarkResponse(path) != "":
		_, _ = io.WriteString(writer, recycleMarkResponse(path))
	case strings.HasPrefix(path, "/api/v1/namespaces/longhorn-system"),
		strings.HasPrefix(path, "/apis/longhorn.io"):
		writer.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(writer, `{"apiVersion":"v1","kind":"Status","status":"Failure",`+
			`"message":"not found","reason":"NotFound","code":404}`)
	default:
		t.Errorf("unexpected fixture request: %s %s", request.Method, path)
		http.NotFound(writer, request)
	}
}

// recycleMarkResponse returns the answer to a request whose answer never changes.
func recycleMarkResponse(path string) string {
	switch path {
	case "/api/v1/nodes":
		return `{"kind":"NodeList","apiVersion":"v1","items":[]}`
	case "/images":
		return `{"images":[{"id":2,"status":"available","type":"snapshot"}]}`
	case "/networks":
		return `{"networks":[{"id":42,"name":"test-cluster-network"}]}`
	default:
		return ""
	}
}

func (f *recycleMarkFixture) listServers(writer http.ResponseWriter) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	if f.failListing {
		f.failListing = false

		writer.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(writer, `{"error":{"code":"invalid_input","message":"stopped"}}`)

		return
	}

	servers := make([]string, 0, len(f.servers))
	for _, id := range f.servers {
		servers = append(servers, fmt.Sprintf(`{"id":%d,"name":"pool-%d",`+
			`"labels":{"hcloud/node-group":"workers"},`+
			`"private_net":[{"network":42,"ip":"10.0.1.%d"}]}`, id, id, id))
	}

	_, _ = io.WriteString(writer, `{"servers":[`+strings.Join(servers, ",")+`]}`)
}

func (f *recycleMarkFixture) deleteServer(
	t *testing.T, writer http.ResponseWriter, name string,
) {
	t.Helper()
	f.mutex.Lock()
	defer f.mutex.Unlock()

	serverID, err := strconv.Atoi(name)
	if err != nil {
		t.Errorf("server ID %q: %v", name, err)
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	if slices.Contains(f.protected, serverID) {
		writer.WriteHeader(http.StatusLocked)
		_, _ = io.WriteString(writer, `{"error":{"code":"protected","message":"protected"}}`)

		return
	}

	f.servers = slices.DeleteFunc(f.servers, func(id int) bool { return id == serverID })
	f.deleted = append(f.deleted, serverID)

	if f.onDelete != nil {
		f.onDelete(serverID)
	}

	assert.NoError(t, json.NewEncoder(writer).Encode(
		map[string]any{"action": map[string]any{"id": 1, "status": "success"}},
	))
}

func (f *recycleMarkFixture) set(change func()) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	change()
}

func (f *recycleMarkFixture) deletedServers() []int {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.deleted)
}

// update runs the autoscaler step the way a fresh `ksail cluster update` would. Unchanged
// configs leave the Secret unchanged, and a nil diff is an update that finds no change.
func (f *recycleMarkFixture) update(
	t *testing.T, configs *talosconfigmanager.Configs, diff *clusterupdate.UpdateResult,
) error {
	t.Helper()

	//nolint:wrapcheck // the tests assert the exact error
	return newAutoscalerImageRetryProvisioner(t, f.url, configs).
		EnsureAutoscalerSecretWithDiffForTest(t.Context(), "test-cluster", diff)
}

func (f *recycleMarkFixture) mark(t *testing.T) string {
	t.Helper()

	secret, err := f.client.CoreV1().Secrets("kube-system").Get(
		t.Context(), "cluster-autoscaler-config", metav1.GetOptions{},
	)
	require.NoError(t, err)

	return secret.Annotations[recyclePendingAnnotation]
}

// updateFinds reports whether the next update sees unfinished work although no node and no
// setting differs.
func (f *recycleMarkFixture) updateFinds(t *testing.T) bool {
	t.Helper()

	changed, err := talosprovisioner.DistributionImageChangedForTest(
		t.Context(),
		[]talosprovisioner.NodeWithRoleForTest{{IP: "10.0.0.2", Role: talosprovisioner.RoleWorker}},
		testSchematic,
		func(context.Context, string) (string, error) { return testSchematic, nil },
		func() (kubernetes.Interface, error) { return f.client, nil },
	)
	require.NoError(t, err)

	return changed
}

func newServersDiff() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.WipeRequired = append(diff.WipeRequired, clusterupdate.Change{Field: "encryption"})

	return diff
}

// startedWithServers brings the Secret up to date without servers, then starts servers.
func startedWithServers(t *testing.T, servers ...int) *recycleMarkFixture {
	t.Helper()

	fixture := newRecycleMarkFixture(t)
	require.NoError(t, fixture.update(t, loadConfigs(t), nil))
	require.Empty(t, fixture.mark(t))
	fixture.set(func() { fixture.servers = servers })

	return fixture
}

// An update stops after the first of two servers. The next one finds no difference, and
// still replaces the second server, but not the one the autoscaler created meanwhile.
func TestAutoscalerRecycleContinuesAfterStop(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)
	fixture.set(func() {
		fixture.protected = []int{2}
		fixture.onDelete = func(id int) {
			if id == 1 {
				fixture.servers = append(fixture.servers, 3)
			}
		}
	})

	configs := loadConfigs(t)
	require.ErrorContains(t, fixture.update(t, configs, newServersDiff()), "pool-2")
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Equal(t, "1,2", fixture.mark(t))
	assert.True(t, fixture.updateFinds(t), "the next update must see the unfinished work")

	fixture.set(func() { fixture.protected = nil })
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers(), "server 3 already has the new setup")
	assert.Empty(t, fixture.mark(t))
	assert.False(t, fixture.updateFinds(t))

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers(), "finished work must not repeat")
}

// An update that stops before it knows the servers leaves the work for the next one.
func TestAutoscalerRecycleContinuesAfterStopBeforeFirstServer(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)
	fixture.set(func() { fixture.failListing = true })

	configs := loadConfigs(t)
	require.ErrorContains(t, fixture.update(t, configs, newServersDiff()),
		"listing autoscaler nodes")
	assert.Equal(t, "all", fixture.mark(t))
	assert.True(t, fixture.updateFinds(t))

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// A second change that needs new servers starts the list over: the server created after the
// first change has the setup in between.
func TestAutoscalerRecycleStartsOverAfterAnotherChange(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)
	fixture.set(func() {
		fixture.protected = []int{2}
		fixture.onDelete = func(id int) {
			if id == 1 {
				fixture.servers = append(fixture.servers, 3)
			}
		}
	})
	require.Error(t, fixture.update(t, loadConfigs(t), newServersDiff()))

	fixture.set(func() { fixture.protected = nil })
	require.NoError(t, fixture.update(t, loadConfigs(t), newServersDiff()))
	assert.Equal(t, []int{1, 2, 3}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// Another update saves different settings while servers are being replaced. The servers of
// this update do not have them, so its success must not clear the mark.
func TestAutoscalerRecycleKeepsMarkWhenSettingsChangeMeanwhile(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)
	fixture.set(func() {
		fixture.onDelete = func(int) {
			secrets := fixture.client.CoreV1().Secrets("kube-system")

			secret, err := secrets.Get(
				t.Context(), "cluster-autoscaler-config", metav1.GetOptions{},
			)
			if err != nil {
				t.Errorf("reading the Secret: %v", err)

				return
			}

			secret.Data["hcloud_cluster_config"] = []byte("changed")
			_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
			assert.NoError(t, err)
		}
	})

	require.ErrorContains(t, fixture.update(t, loadConfigs(t), newServersDiff()),
		"settings changed while its servers were replaced")
	assert.Equal(t, "1", fixture.mark(t))
}

// A mark that is not a list of server IDs must stop the update, not select no server and
// report the work as done.
func TestAutoscalerRecycleRefusesUnreadableMark(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)
	configs := loadConfigs(t)
	secrets := fixture.client.CoreV1().Secrets("kube-system")

	fixture.set(func() { fixture.failListing = true })
	require.Error(t, fixture.update(t, configs, newServersDiff()))

	secret, err := secrets.Get(t.Context(), "cluster-autoscaler-config", metav1.GetOptions{})
	require.NoError(t, err)

	secret.Annotations[recyclePendingAnnotation] = "pool-1"
	_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.ErrorContains(t, fixture.update(t, configs, nil), "nor a list of server IDs")
	assert.Empty(t, fixture.deletedServers())
	assert.Equal(t, "pool-1", fixture.mark(t))
}

// Changes that running servers can adopt leave no mark.
func TestAutoscalerRecycleMarkOnlyForNewServers(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t)

	require.NoError(t, fixture.update(t, loadConfigs(t), inPlaceDiff()))
	assert.Empty(t, fixture.mark(t))
}
