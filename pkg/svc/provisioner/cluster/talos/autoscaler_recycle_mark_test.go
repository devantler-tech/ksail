package talosprovisioner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var errStaleSecret = errors.New("the Secret changed since it was read")

const (
	recyclePendingAnnotation      = "ksail.io/autoscaler-recycle-pending"
	recycleRemovedPoolsAnnotation = "ksail.io/autoscaler-recycle-removed-pools"
)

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
	// onList runs before the servers are listed, with the mutex held.
	onList func()
	// onListed runs after the servers are listed, with the mutex held and before the answer.
	onListed func()
	// removedPool holds the servers whose pool is no longer configured.
	removedPool []int
	// onRestart runs after the autoscaler was restarted, with the mutex held.
	onRestart func()
}

func newRecycleMarkFixture(t *testing.T) *recycleMarkFixture {
	t.Helper()

	fixture := &recycleMarkFixture{client: autoscalerImageRetryClient(t)}
	refuseStaleSecrets(fixture.client)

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

	if f.serveAutoscaler(t, writer, request) {
		return
	}

	switch {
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

// serveAutoscaler answers requests about the autoscaler in the cluster. It reports whether this was
// one.
func (f *recycleMarkFixture) serveAutoscaler(
	t *testing.T, writer http.ResponseWriter, request *http.Request,
) bool {
	t.Helper()

	path := request.URL.Path

	switch {
	case strings.HasPrefix(path, "/api/v1/namespaces/kube-system/secrets/"):
		serveAutoscalerRetrySecret(t, f.client, writer, request)
	case path == "/apis/apps/v1/namespaces/kube-system/deployments":
		serveAutoscalerRetryDeploymentList(t, f.client, writer, request)
	case path == "/apis/apps/v1/namespaces/kube-system/deployments/cluster-autoscaler":
		serveAutoscalerRetryDeployment(t, f.client, writer, request)

		if request.Method == http.MethodPatch && f.onRestart != nil {
			f.set(f.onRestart)
		}
	default:
		return false
	}

	return true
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

	if f.onList != nil {
		f.onList()
	}

	servers := make([]string, 0, len(f.servers))
	for _, serverID := range f.servers {
		pool := "workers"
		if slices.Contains(f.removedPool, serverID) {
			pool = "removed"
		}

		servers = append(servers, fmt.Sprintf(`{"id":%d,"name":"pool-%d",`+
			`"labels":{"hcloud/node-group":%q},`+
			`"private_net":[{"network":42,"ip":"10.0.1.%d"}]}`, serverID, serverID, pool, serverID))
	}

	if f.onListed != nil {
		f.onListed()
	}

	_, _ = io.WriteString(writer, `{"servers":[`+strings.Join(servers, ",")+`]}`)
}

// refuseStaleSecrets makes the fake client refuse a save that is based on an older Secret, the
// way a cluster does.
func refuseStaleSecrets(client *fake.Clientset) {
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")

	client.PrependReactor("update", "secrets",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, _ := action.(k8stesting.UpdateAction)
			secret, _ := update.GetObject().(*corev1.Secret)

			current, err := client.Tracker().Get(secrets, secret.Namespace, secret.Name)
			if err != nil {
				return true, nil, fmt.Errorf("reading the saved Secret: %w", err)
			}

			saved, _ := current.(*corev1.Secret)
			if saved.ResourceVersion != secret.ResourceVersion {
				return true, nil, apierrors.NewConflict(
					secrets.GroupResource(), secret.Name, errStaleSecret,
				)
			}

			revision, _ := strconv.Atoi(saved.ResourceVersion)
			secret.ResourceVersion = strconv.Itoa(revision + 1)

			return true, secret, client.Tracker().Update(secrets, secret, secret.Namespace)
		})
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
// The user agreed to replace every server.
func (f *recycleMarkFixture) update(
	t *testing.T, configs *talosconfigmanager.Configs, diff *clusterupdate.UpdateResult,
) error {
	t.Helper()

	agreed := make([]string, 0, 9)
	for serverID := range 9 {
		agreed = append(agreed, fmt.Sprintf("pool-%d", serverID+1))
	}

	return f.updateAgreedTo(t, configs, diff, agreed...)
}

// updateAgreedTo is update for a user who agreed to replace only the given servers.
func (f *recycleMarkFixture) updateAgreedTo(
	t *testing.T,
	configs *talosconfigmanager.Configs,
	diff *clusterupdate.UpdateResult,
	agreed ...string,
) error {
	t.Helper()

	provisioner := newAutoscalerImageRetryProvisioner(t, f.url, configs)
	provisioner.AllowServerReplacement(agreed)

	//nolint:wrapcheck // the tests assert the exact error
	return provisioner.EnsureAutoscalerSecretWithDiffForTest(t.Context(), "test-cluster", diff)
}

// planned returns the servers the next update asks about.
func (f *recycleMarkFixture) planned(
	t *testing.T, configs *talosconfigmanager.Configs,
) []string {
	t.Helper()

	servers, err := newAutoscalerImageRetryProvisioner(t, f.url, configs).
		PlannedServerReplacement(t.Context(), "test-cluster")
	require.NoError(t, err)

	return servers
}

// changeSecret changes the Secret the way another update would.
func (f *recycleMarkFixture) changeSecret(t *testing.T, change func(*corev1.Secret)) {
	t.Helper()

	secrets := f.client.CoreV1().Secrets("kube-system")

	secret, err := secrets.Get(t.Context(), "cluster-autoscaler-config", metav1.GetOptions{})
	if err != nil {
		t.Errorf("reading the Secret: %v", err)

		return
	}

	change(secret)

	_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
	assert.NoError(t, err)
}

func (f *recycleMarkFixture) mark(t *testing.T) string {
	t.Helper()

	return f.annotation(t, recyclePendingAnnotation)
}

// removedPoolServers returns the listed servers whose pool is no longer configured.
func (f *recycleMarkFixture) removedPoolServers(t *testing.T) string {
	t.Helper()

	return f.annotation(t, recycleRemovedPoolsAnnotation)
}

func (f *recycleMarkFixture) annotation(t *testing.T, name string) string {
	t.Helper()

	secret, err := f.client.CoreV1().Secrets("kube-system").Get(
		t.Context(), "cluster-autoscaler-config", metav1.GetOptions{},
	)
	require.NoError(t, err)

	return secret.Annotations[name]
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

// stoppedAfterFirstServer has replaced server 1 by server 3, and still has to replace 2.
func stoppedAfterFirstServer(
	t *testing.T, configs *talosconfigmanager.Configs,
) *recycleMarkFixture {
	t.Helper()

	fixture := startedWithServers(t, 1, 2)
	fixture.set(func() {
		fixture.protected = []int{2}
		fixture.onDelete = func(int) {
			fixture.servers = append(fixture.servers, 2+len(fixture.deleted))
		}
	})
	require.ErrorContains(t, fixture.update(t, configs, newServersDiff()), "pool-2")
	require.Equal(t, "1,2", fixture.mark(t))
	fixture.set(func() { fixture.protected = nil })

	return fixture
}

// encryptedConfigs differ from loadConfigs in the disk encryption, which only a new server
// can adopt.
func encryptedConfigs(t *testing.T) *talosconfigmanager.Configs {
	t.Helper()

	return patchedConfigs(t, "machine:\n  systemDiskEncryption:\n    ephemeral:\n"+
		"      provider: luks2\n      keys:\n        - slot: 0\n          nodeID: {}\n")
}

func patchedConfigs(t *testing.T, patch string) *talosconfigmanager.Configs {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{{
		Path: "test", Scope: talosconfigmanager.PatchScopeCluster, Content: []byte(patch),
	}})
	require.NoError(t, err)

	return configs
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
			fixture.changeSecret(t, func(secret *corev1.Secret) {
				secret.Data["hcloud_cluster_config"] = []byte("changed")
			})
		}
	})

	require.ErrorContains(t, fixture.update(t, loadConfigs(t), newServersDiff()),
		"settings changed while its servers were replaced")
	assert.Equal(t, "1", fixture.mark(t))
}

// Another update saves different settings before this one has listed the servers. The list was
// made for the old settings, so it must not replace the mark of the other update.
func TestAutoscalerRecycleKeepsMarkOfAnotherUpdate(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)
	fixture.set(func() {
		fixture.onList = func() {
			fixture.changeSecret(t, func(secret *corev1.Secret) {
				secret.Data["hcloud_cluster_config"] = []byte("changed")
				secret.Annotations[recyclePendingAnnotation] = "all"
			})
		}
	})

	require.ErrorContains(t, fixture.update(t, loadConfigs(t), newServersDiff()),
		"settings changed while its servers were replaced")
	assert.Empty(t, fixture.deletedServers())
	assert.Equal(t, "all", fixture.mark(t))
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

// The first pass of an update runs before the change is classified. A second change that needs
// new servers must still reach the server created after the first one, and the classified
// pass of the same update must not replace them all again.
func TestAutoscalerRecycleStartsOverBeforeClassification(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := stoppedAfterFirstServer(t, loadConfigs(t))
	prov := newAutoscalerImageRetryProvisioner(t, fixture.url, encryptedConfigs(t))
	prov.AllowServerReplacement([]string{"pool-2", "pool-3"})

	require.NoError(t, prov.EnsureAutoscalerSecretIfNeededForTest(t.Context(), "test-cluster"))
	assert.Equal(t, []int{1, 2, 3}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))

	require.NoError(t, prov.EnsureAutoscalerSecretWithDiffForTest(
		t.Context(), "test-cluster", newServersDiff(),
	))
	assert.Equal(t, []int{1, 2, 3}, fixture.deletedServers(), "servers 4 and 5 are up to date")
}

// Any other change of the worker settings reaches the servers of an unfinished replacement by
// replacing them all, also one that running servers could adopt.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestAutoscalerRecycleStartsOverForAnyChange(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	for name, patch := range map[string]string{
		"reboot":   "machine:\n  features:\n    diskQuotaSupport: false\n",
		"in place": "machine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := stoppedAfterFirstServer(t, loadConfigs(t))

			require.NoError(t, fixture.update(t, patchedConfigs(t, patch), inPlaceDiff()))
			assert.Equal(t, []int{1, 2, 3}, fixture.deletedServers())
			assert.Empty(t, fixture.mark(t))
		})
	}
}

// Every kind of change that running servers cannot adopt replaces them, whatever the
// templates say.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestAutoscalerRecycleForEveryChangeThatNeedsNewServers(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	change := []clusterupdate.Change{{}}

	for _, testCase := range []struct {
		name string
		diff *clusterupdate.UpdateResult
	}{
		{"wipe", &clusterupdate.UpdateResult{WipeRequired: change}},
		{"recreate", &clusterupdate.UpdateResult{RecreateRequired: change}},
		{"rolling recreate", &clusterupdate.UpdateResult{RollingRecreate: change}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := startedWithServers(t, 1)
			configs := patchedConfigs(t, "machine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n")

			require.NoError(t, fixture.update(t, configs, testCase.diff))
			assert.Equal(t, []int{1}, fixture.deletedServers())
			assert.Empty(t, fixture.mark(t))
		})
	}
}

// An update stopped after the other nodes adopted the encryption, before it saved the
// template. The next one finds only an in-place difference.
func TestAutoscalerRecycleComparesTemplates(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)

	require.NoError(t, fixture.update(t, encryptedConfigs(t), inPlaceDiff()))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// The pass before classification marks the servers when it saves such a change, but leaves
// replacing them to a later pass.
func TestAutoscalerRecycleMarksBeforeClassification(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t)
	configs := encryptedConfigs(t)

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, "all", fixture.mark(t))
	assert.True(t, fixture.updateFinds(t))

	fixture.set(func() { fixture.servers = []int{1} })
	require.NoError(t, fixture.update(t, configs, newServersDiff()))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// A listed server whose pool was removed is left alone and is no unfinished work, but
// restoring the pool replaces it, and only it.
func TestAutoscalerRecycleKeepsServersOfRemovedPoolListed(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)

	fixture.set(func() { fixture.removedPool = []int{2} })
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Equal(t, "2", fixture.removedPoolServers(t))
	assert.False(t, fixture.updateFinds(t))

	fixture.set(func() { fixture.removedPool = nil })
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Empty(t, fixture.removedPoolServers(t))
}

// A server of a removed pool must not make a later small change replace the servers that are
// up to date. They get the change in place. This fixture has no Talos node to take it, so the
// log shows the attempt.
func TestAutoscalerRecycleOfRemovedPoolDoesNotStartOver(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)
	fixture.set(func() { fixture.removedPool = []int{2} })
	require.NoError(t, fixture.update(t, configs, nil))
	require.Equal(t, "2", fixture.removedPoolServers(t))

	configs = patchedConfigs(t, "machine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var log bytes.Buffer

	require.NoError(t, newAutoscalerImageRetryProvisioner(t, fixture.url, configs).
		WithLogWriter(&log).
		EnsureAutoscalerSecretWithDiffForTest(ctx, "test-cluster", inPlaceDiff()))
	assert.Contains(t, log.String(), "to 1 autoscaler node(s) in place")
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Equal(t, "2", fixture.removedPoolServers(t))
}

// A listed server that is gone is forgotten.
func TestAutoscalerRecycleForgetsDeletedServersOfRemovedPool(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)
	fixture.set(func() { fixture.removedPool = []int{2} })
	require.NoError(t, fixture.update(t, configs, nil))

	fixture.set(func() { fixture.servers = []int{3} })
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Empty(t, fixture.removedPoolServers(t))
}

// The first pass saves a template that running servers could adopt. Only the classified pass
// of the same update knows that the change needs new servers, and must mark them itself.
func TestAutoscalerRecycleStartsAfterEarlierPassSavedTemplate(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t)
	configs := patchedConfigs(t, "machine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n")
	prov := newAutoscalerImageRetryProvisioner(t, fixture.url, configs)

	require.NoError(t, prov.EnsureAutoscalerSecretIfNeededForTest(t.Context(), "test-cluster"))
	require.Empty(t, fixture.mark(t))
	fixture.set(func() { fixture.servers = []int{1} })

	require.NoError(t, prov.EnsureAutoscalerSecretWithDiffForTest(
		t.Context(), "test-cluster", newServersDiff(),
	))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// Another update saves other settings just before this one marks the servers. Those settings may
// need no new servers, so the mark must not be set for them.
func TestAutoscalerRecycleMarksOnlyForItsOwnSettings(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)
	prov := newAutoscalerImageRetryProvisioner(t, fixture.url, loadConfigs(t))

	secret, err := fixture.client.CoreV1().Secrets("kube-system").Get(
		t.Context(), "cluster-autoscaler-config", metav1.GetOptions{},
	)
	require.NoError(t, err)

	saved := maps.Clone(secret.Data)

	fixture.changeSecret(t, func(secret *corev1.Secret) {
		secret.Data["OTHER_SETTING"] = []byte("new")
	})
	require.ErrorContains(t, prov.StartAutoscalerRecycleForTest(t.Context(), saved),
		"settings changed while its servers were replaced")
	assert.Empty(t, fixture.mark(t))

	fixture.changeSecret(t, func(secret *corev1.Secret) { secret.Data = saved })
	require.NoError(t, prov.StartAutoscalerRecycleForTest(t.Context(), saved))
	assert.Equal(t, "all", fixture.mark(t))
}

// A server whose pool was already removed when the change came has the old setup too.
func TestAutoscalerRecycleListsServersOfRemovedPool(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1, 2)
	fixture.set(func() { fixture.removedPool = []int{2} })

	require.NoError(t, fixture.update(t, loadConfigs(t), newServersDiff()))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Equal(t, "2", fixture.removedPoolServers(t))
}

// The same when it is the only server left.
func TestAutoscalerRecycleListsOnlyServersOfRemovedPool(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 2)
	fixture.set(func() { fixture.removedPool = []int{2} })

	require.NoError(t, fixture.update(t, loadConfigs(t), newServersDiff()))
	assert.Empty(t, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Equal(t, "2", fixture.removedPoolServers(t))
}

// Another update finishes the work after this one saw the mark. Its new servers must stay.
func TestAutoscalerRecycleStopsWhenMarkIsGone(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	configs := loadConfigs(t)
	fixture := stoppedAfterFirstServer(t, configs)
	fixture.set(func() {
		fixture.onList = func() {
			fixture.changeSecret(t, func(secret *corev1.Secret) {
				delete(secret.Annotations, recyclePendingAnnotation)
			})
		}
	})

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// Two other updates change the settings and change them back while servers are being replaced.
// The settings match again, but the new mark is about servers this update never replaced.
func TestAutoscalerRecycleKeepsMarkSetMeanwhileForTheSameSettings(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)
	fixture.set(func() {
		fixture.onDelete = func(id int) {
			if id != 1 {
				return
			}

			fixture.servers = append(fixture.servers, 2)
			fixture.changeSecret(t, func(secret *corev1.Secret) {
				secret.Annotations[recyclePendingAnnotation] = "all"
			})
		}
	})

	configs := loadConfigs(t)
	require.ErrorContains(t, fixture.update(t, configs, newServersDiff()),
		"settings changed while its servers were replaced")
	assert.Equal(t, "all", fixture.mark(t))

	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{1, 2}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
}

// The retry helper reports a timeout as success. Servers must not be deleted while their
// list was never saved.
func TestAutoscalerRecycleReportsTimeoutWhileSaving(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(&corev1.Secret{
		Name: "cluster-autoscaler-config", Namespace: "kube-system",
	})
	client.PrependReactor("update", "secrets",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, context.DeadlineExceeded
		})

	err := talosprovisioner.UpdateAutoscalerConfigSecretForTest(t.Context(), client,
		func(secret *corev1.Secret) error {
			secret.Annotations = map[string]string{recyclePendingAnnotation: "1"}

			return nil
		})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// A pool is restored, and its server is replaced. While a new boot image has not reached every
// server yet, the other one is replaced as well: it must not keep the old image unnoticed.
//
//nolint:paralleltest // t.Setenv forbids parallel tests.
func TestAutoscalerRecycleOfRestoredPool(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	const imagePending = "ksail.io/autoscaler-image-rollout-pending"

	for name, test := range map[string]struct {
		annotations map[string]string
		deleted     []int
	}{
		"no pending image": {
			annotations: map[string]string{recycleRemovedPoolsAnnotation: "2"},
			deleted:     []int{2},
		},
		"pending image": {
			annotations: map[string]string{recycleRemovedPoolsAnnotation: "2", imagePending: "2"},
			deleted:     []int{1, 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRecycleMarkFixture(t)
			configs := loadConfigs(t)
			require.NoError(t, fixture.update(t, configs, nil))
			fixture.set(func() { fixture.servers = []int{1, 2} })
			fixture.changeSecret(
				t,
				func(secret *corev1.Secret) { secret.Annotations = test.annotations },
			)

			require.NoError(t, fixture.update(t, configs, nil))
			assert.ElementsMatch(t, test.deleted, fixture.deletedServers())
			assert.Empty(t, fixture.mark(t))
			assert.Empty(t, fixture.annotation(t, imagePending))
		})
	}
}

// This update finds no server. Two others change the settings and change them back, and a server
// starts with the settings in between. Whenever that happens, the server must be replaced, by
// this update or the next one, and never be forgotten.
func TestAutoscalerRecycleWithoutServersKeepsMarkSetMeanwhile(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	// The other update stopped before or after it saved the list of servers.
	//
	//nolint:paralleltest // the test sets an environment variable
	for _, mark := range []string{"all", "2"} {
		t.Run(mark, func(t *testing.T) { checkMarkSetMeanwhile(t, mark) })
	}
}

func checkMarkSetMeanwhile(t *testing.T, mark string) {
	t.Helper()

	listings := 0

	for moment := 1; ; moment++ {
		fixture := startedWithServers(t)
		configs := loadConfigs(t)
		listing := 0

		fixture.set(func() {
			fixture.onListed = func() {
				listing++
				if listing != moment {
					return
				}

				fixture.servers = []int{2}
				fixture.changeSecret(t, func(secret *corev1.Secret) {
					if secret.Annotations == nil {
						secret.Annotations = map[string]string{}
					}

					secret.Annotations[recyclePendingAnnotation] = mark
				})
			}
		})

		err := fixture.update(t, configs, newServersDiff())
		if listing < moment {
			require.NoError(t, err)

			break
		}

		listings = moment

		if fixture.mark(t) != "" {
			require.NoError(t, fixture.update(t, configs, nil))
		}

		assert.Equal(t, []int{2}, fixture.deletedServers(), "other updates at listing %d", moment)
		assert.Empty(t, fixture.mark(t))
	}

	assert.GreaterOrEqual(t, listings, 3, "before, while and after the servers are listed")
}

// Another update saves its settings right after this one restarted the autoscaler, and stops
// before it restarts it as well. New servers would then boot the older settings, so no server
// may be deleted until the autoscaler runs with the saved ones.
func TestAutoscalerRecycleRestartsForSettingsSavedMeanwhile(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	fixture := startedWithServers(t, 1)

	_, err := fixture.client.AppsV1().Deployments("kube-system").Create(
		t.Context(), readyAutoscalerDeployment(), metav1.CreateOptions{},
	)
	require.NoError(t, err)

	const otherSetting = "OTHER_SETTING"

	restarts, running := 0, ""

	fixture.onRestart = func() {
		secret, getErr := fixture.client.CoreV1().Secrets("kube-system").Get(
			t.Context(), "cluster-autoscaler-config", metav1.GetOptions{},
		)
		if getErr != nil {
			t.Errorf("reading the Secret: %v", getErr)

			return
		}

		restarts++
		running = string(secret.Data[otherSetting])

		if restarts == 1 {
			fixture.changeSecret(t, func(secret *corev1.Secret) {
				secret.Data[otherSetting] = []byte("new")
			})
		}
	}
	fixture.set(func() {
		fixture.onDelete = func(int) { assert.Equal(t, "new", running) }
	})

	require.NoError(t, fixture.update(t, encryptedConfigs(t), newServersDiff()))
	assert.Equal(t, []int{1}, fixture.deletedServers())
	assert.Equal(t, 2, restarts)
}

func readyAutoscalerDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		Name: "cluster-autoscaler", Namespace: "kube-system",
		Labels: map[string]string{"app.kubernetes.io/instance": "cluster-autoscaler"},
		Spec:   appsv1.DeploymentSpec{Replicas: new(int32(1))},
		Status: appsv1.DeploymentStatus{
			Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		},
	}
}

// A second server is added to the list of removed pools just after the servers were listed.
// Its pool is configured again, so it must be replaced like the first one.
func TestAutoscalerRecycleOfRestoredPoolKeepsServerAddedMeanwhile(t *testing.T) {
	t.Setenv(autoscalerRetryEnvironmentVariable, "test-token")

	// The same settings throughout: others would replace every server, listed or not.
	configs := loadConfigs(t)
	fixture := newRecycleMarkFixture(t)
	require.NoError(t, fixture.update(t, configs, nil))
	fixture.set(func() { fixture.servers = []int{2} })

	list := func(servers string) {
		fixture.changeSecret(t, func(secret *corev1.Secret) {
			secret.Annotations = map[string]string{recycleRemovedPoolsAnnotation: servers}
		})
	}

	list("2")

	added := false

	fixture.set(func() {
		fixture.onListed = func() {
			if added {
				return
			}

			added = true

			fixture.servers = append(fixture.servers, 3)

			list("2,3")
		}
	})

	require.NoError(t, fixture.update(t, configs, nil))
	require.NoError(t, fixture.update(t, configs, nil))
	assert.Equal(t, []int{2, 3}, fixture.deletedServers())
	assert.Empty(t, fixture.mark(t))
	assert.Empty(t, fixture.removedPoolServers(t))
}
