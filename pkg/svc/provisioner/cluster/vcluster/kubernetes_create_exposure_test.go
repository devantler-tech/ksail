package vclusterprovisioner_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/firewalllocktest"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

var errFixtureChartRejected = errors.New("fixture rejected the chart")

const readyKubeconfig = `apiVersion: v1
kind: Config
clusters: [{name: fixture, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: fixture, user: {token: fixture}}]
contexts: [{name: fixture, context: {cluster: fixture, user: fixture}}]
current-context: fixture
`

// Once the chart is installed, the cluster can still become healthy after KSail gave up
// waiting. Its API port must stay open then, because nothing opens it again.
func TestFailedCreateKeepsGrantOfInstalledChart(t *testing.T) {
	for name, testCase := range map[string]struct {
		cancelAfter string // "install" or "secret"
		kubeconfig  string
		wantError   string
	}{
		"canceled while waiting for the kubeconfig": {
			cancelAfter: "install", wantError: "get kubeconfig secret",
		},
		"unreadable kubeconfig": {
			kubeconfig: "{", wantError: "rewrite vCluster kubeconfig",
		},
		"canceled while waiting for the API server": {
			cancelAfter: "secret", kubeconfig: readyKubeconfig,
			wantError: "publish vCluster kubeconfig",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Create writes its values files to the temporary directory.
			t.Setenv("TMPDIR", t.TempDir())

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			host := newCreateHost(t)
			firewall := newHostFirewall(t)
			provisioner := newCreateProvisioner(t, host, firewall.client)

			host.PrependReactor("get", "secrets",
				func(k8stesting.Action) (bool, runtime.Object, error) {
					if testCase.cancelAfter == "secret" {
						cancel()
					}

					return true, &corev1.Secret{Data: map[string][]byte{
						vclusterprovisioner.KubeconfigSecretKey: []byte(testCase.kubeconfig),
					}}, nil
				})
			provisioner.InstallChartForTest(func(context.Context) error {
				assert.True(t, firewall.admits(), "the port is open before the chart")

				if testCase.cancelAfter == "install" {
					cancel()
				}

				return nil
			})

			require.ErrorContains(t, provisioner.Create(ctx, "fixture"), testCase.wantError)
			assert.True(t, firewall.admits(), "the port stays open")
		})
	}
}

// An install can report an error after the chart created the control plane. That cluster can still
// become healthy, so its port closes only when the host cluster shows that there is none.
func TestFailedInstallKeepsGrantOnlyOfCreatedControlPlane(t *testing.T) {
	controlPlane := appsv1.StatefulSet{
		Labels: map[string]string{"app": "vcluster", "release": "fixture"},
	}

	for name, testCase := range map[string]struct {
		controlPlanes []appsv1.StatefulSet
		listErr       error
		wantGrant     bool
	}{
		"no control plane":                  {},
		"control plane created":             {controlPlanes: []appsv1.StatefulSet{controlPlane}, wantGrant: true},
		"host cluster that does not answer": {listErr: errHostUnavailable, wantGrant: true},
	} {
		t.Run(name, func(t *testing.T) {
			// Create writes its values files to the temporary directory.
			t.Setenv("TMPDIR", t.TempDir())

			host := newCreateHost(t)
			firewall := newHostFirewall(t)
			provisioner := newCreateProvisioner(t, host, firewall.client)

			host.PrependReactor("list", "statefulsets",
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, &appsv1.StatefulSetList{
						Items: testCase.controlPlanes,
					}, testCase.listErr
				})
			provisioner.InstallChartForTest(func(context.Context) error {
				assert.True(t, firewall.admits(), "the port is open before the chart")

				return errFixtureChartRejected
			})

			err := provisioner.Create(t.Context(), "fixture")
			require.ErrorIs(t, err, errFixtureChartRejected)
			assert.Equal(t, testCase.wantGrant, firewall.admits())
		})
	}
}

// Without a grant there is no port to close, so a failed install has nothing to ask the host.
func TestFailedInstallWithoutGrantDoesNotAskTheHost(t *testing.T) {
	// Create writes its values files to the temporary directory.
	t.Setenv("TMPDIR", t.TempDir())

	host := newCreateHost(t)
	provisioner := newCreateProvisioner(t, host, nil)

	host.PrependReactor("list", "statefulsets",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errHostUnavailable
		})
	provisioner.InstallChartForTest(func(context.Context) error { return errFixtureChartRejected })

	err := provisioner.Create(t.Context(), "fixture")
	require.ErrorIs(t, err, errFixtureChartRejected)
	require.NotErrorIs(t, err, errHostUnavailable)
}

func newCreateHost(t *testing.T) *fake.Clientset {
	t.Helper()

	node := &corev1.Node{}
	node.Name = "host-node"
	node.Spec.ProviderID = "hcloud://42"
	node.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeExternalIP, Address: "198.51.100.9"},
	}

	service := &corev1.Service{}
	service.Name = kubernetesprovider.APIServiceName
	service.Namespace = vclusterprovisioner.NamespacePrefix + "fixture"
	service.UID = "service"
	service.ResourceVersion = "1"
	service.Labels = kubernetesprovider.CommonLabels("fixture")
	service.Spec.Ports = []corev1.ServicePort{{Name: "https", Port: 8443, NodePort: 31234}}

	host := fake.NewClientset(node, service)
	host.PrependReactor("create", "leases",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, _ := action.(k8stesting.CreateAction)
			lease, _ := create.GetObject().(*coordinationv1.Lease)
			lease.UID = "lease"
			lease.ResourceVersion = "1"

			return false, nil, nil
		})

	return host
}

func newCreateProvisioner(
	t *testing.T, host *fake.Clientset, cloud *hcloud.Client,
) *vclusterprovisioner.KubernetesProvisioner {
	t.Helper()

	provider, err := kubernetesprovider.NewProvider(host, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	path, _ := vclusterprovisioner.ReadinessHostKubeconfigForTest(t)
	provisioner, err := vclusterprovisioner.NewKubernetesProvisioner(
		vclusterprovisioner.KubernetesProvisionerConfig{
			ClusterName:    "fixture",
			HostContext:    "host",
			KubeconfigPath: path,
			HostClientset:  host,
			K8sProvider:    provider.WithHetznerAPIFirewall(cloud),
			RestConfig:     &rest.Config{Host: "https://198.51.100.9:6443"},
		},
	)
	require.NoError(t, err)

	return provisioner
}

// hostFirewall serves the owned host server and its firewall.
type hostFirewall struct {
	client *hcloud.Client
	mu     sync.Mutex
	rules  []map[string]any
}

func newHostFirewall(t *testing.T) *hostFirewall {
	t.Helper()

	firewall := &hostFirewall{rules: []map[string]any{{
		"direction": "in", "protocol": "tcp", "port": "6443",
		"source_ips": []string{"192.0.2.7/32"}, "description": "Kubernetes API",
	}}}
	labels := map[string]string{"ksail.owned": "true", "ksail.cluster.name": "host"}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /servers/42", func(writer http.ResponseWriter, _ *http.Request) {
		writeFixture(t, writer, map[string]any{"server": map[string]any{
			"id": 42, "name": "host-node", "labels": labels,
			"public_net": map[string]any{
				"firewalls": []map[string]any{{"id": 7, "status": "applied"}},
			},
		}})
	})
	mux.HandleFunc("GET /firewalls", func(writer http.ResponseWriter, _ *http.Request) {
		firewall.mu.Lock()
		defer firewall.mu.Unlock()

		writeFixture(t, writer, map[string]any{"firewalls": []map[string]any{{
			"id": 7, "name": "host-firewall", "labels": labels, "rules": firewall.rules,
		}}})
	})
	mux.HandleFunc("POST /firewalls/7/actions/set_rules",
		func(writer http.ResponseWriter, request *http.Request) {
			var payload map[string][]map[string]any

			assert.NoError(t, json.NewDecoder(request.Body).Decode(&payload))

			firewall.mu.Lock()
			defer firewall.mu.Unlock()

			firewall.rules = payload["rules"]

			writeFixture(t, writer, map[string]any{"actions": []any{}})
		})

	server := httptest.NewServer(new(firewalllocktest.Store).Wrap(mux))
	t.Cleanup(server.Close)

	firewall.client = hcloud.NewClient(
		hcloud.WithToken("fixture"), hcloud.WithEndpoint(server.URL),
		hcloud.WithHTTPClient(server.Client()),
	)

	return firewall
}

// admits reports whether the port of the nested API is open.
func (f *hostFirewall) admits() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, rule := range f.rules {
		if rule["port"] == "31234" {
			return true
		}
	}

	return false
}

func writeFixture(t *testing.T, writer http.ResponseWriter, body any) {
	t.Helper()

	writer.Header().Set("Content-Type", "application/json")
	assert.NoError(t, json.NewEncoder(writer).Encode(body))
}
