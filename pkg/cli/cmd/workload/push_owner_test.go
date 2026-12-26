package workload_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ksailRegistryLabel = "io.ksail.registry"
	registryDataPath   = "/var/lib/registry"
)

// countingRegistry serves an OCI registry on this machine. It returns its port and how many requests
// that write it has received.
func countingRegistry(t *testing.T) (uint16, *atomic.Int32) {
	t.Helper()

	writes := &atomic.Int32{}
	handler := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodGet && request.Method != http.MethodHead {
				writes.Add(1)
			}

			handler.ServeHTTP(writer, request)
		},
	))
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	require.NoError(t, err)

	port, err := strconv.ParseUint(address.Port(), 10, 16)
	require.NoError(t, err)

	return uint16(port), writes
}

// dockerWith makes Docker answer every container list with one container.
func dockerWith(t *testing.T, summary container.Summary) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			if strings.HasSuffix(request.URL.Path, "/containers/json") {
				_ = json.NewEncoder(writer).Encode([]container.Summary{summary})
			}
		},
	))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
}

// projectOnPort writes a project whose cluster is called "mine" and whose registry is on the port.
func projectOnPort(t *testing.T, port uint16) string {
	t.Helper()

	dir := t.TempDir()
	config := `apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: mine
spec:
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
    localRegistry:
      registry: localhost:` + strconv.Itoa(int(port)) + `
  workload:
    sourceDirectory: k8s
`
	// The name in kind.yaml is not the one the cluster gets: metadata.name replaces it.
	kind := "kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nname: copied\n"

	require.NoError(t, os.Mkdir(filepath.Join(dir, "k8s"), 0o750))

	for name, content := range map[string]string{
		"ksail.yaml":             config,
		"kind.yaml":              kind,
		"k8s/kustomization.yaml": "resources: []\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	return dir
}

func runPush(args ...string) (string, error) {
	var output bytes.Buffer

	cmd := workload.NewPushCmd()
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)

	err := cmd.Execute()

	return output.String(), err
}

// Two projects can configure the same port, and only one of their clusters can run. A push from the
// other project would replace the workloads of the running cluster.
//
//nolint:paralleltest // Uses t.Setenv and t.Chdir.
func TestPushStopsAtTheRegistryOfAnotherCluster(t *testing.T) {
	k3dRegistry := map[string]string{"app": "k3d", "k3d.role": "registry"}

	for _, testCase := range []pushOwnerCase{
		{name: "another cluster", cluster: "other", stops: true},
		{name: "another K3s cluster", cluster: "other", labels: k3dRegistry, stops: true},
		{name: "only named in the distribution config", cluster: "copied", stops: true},
		{
			name: "another cluster in another folder", cluster: "other", stops: true,
			volume: func(string) string {
				return registry.BuildLocalRegistryVolumeName("other", "/another/project")
			},
		},
		{name: "own cluster", cluster: "mine"},
		{name: "own K3s cluster", cluster: "mine", labels: k3dRegistry},
		{
			name: "own cluster under another name", cluster: "renamed",
			volume: func(projectDir string) string {
				return registry.BuildLocalRegistryVolumeName("renamed", projectDir)
			},
		},
		{name: "not created by KSail", cluster: "other", labels: map[string]string{"app": "own"}},
	} {
		t.Run(testCase.name, func(t *testing.T) { checkPushOwner(t, testCase) })
	}
}

type pushOwnerCase struct {
	name    string
	cluster string
	labels  map[string]string
	volume  func(projectDir string) string
	stops   bool
}

func checkPushOwner(t *testing.T, testCase pushOwnerCase) {
	t.Helper()

	port, writes := countingRegistry(t)
	dir := projectOnPort(t, port)
	t.Chdir(dir)

	name := testCase.cluster + "-local-registry"
	labels := testCase.labels

	if labels == nil {
		labels = map[string]string{ksailRegistryLabel: name}
	}

	volume := ""
	if testCase.volume != nil {
		volume = testCase.volume(dir)
	}

	dockerWith(t, container.Summary{
		ID: name, Names: []string{"/" + name}, State: "running", Labels: labels,
		Ports:  []container.Port{{PrivatePort: 5000, PublicPort: port}},
		Mounts: []container.MountPoint{{Name: volume, Destination: registryDataPath}},
	})

	output, err := runPush()

	if !testCase.stops {
		require.NoError(t, err, output)
		assert.Positive(t, writes.Load())

		return
	}

	require.Error(t, err)
	require.ErrorContains(t, err, strconv.Quote(testCase.cluster))
	require.ErrorContains(t, err, `"mine"`)
	assert.Zero(t, writes.Load(), "nothing may reach the registry of another cluster")

	// The way out that the message gives must work.
	address := "localhost:" + strconv.Itoa(int(port))
	require.ErrorContains(t, err, "--registry "+address)

	output, err = runPush("--registry", address)
	require.NoError(t, err, output)
	assert.Positive(t, writes.Load())
}

// Something else can serve the port, and Docker may not run at all.
//
//nolint:paralleltest // Uses t.Setenv and t.Chdir.
func TestPushWorksWhenNoKSailRegistryServesThePort(t *testing.T) {
	t.Run("another port", func(t *testing.T) {
		port, writes := countingRegistry(t)
		t.Chdir(projectOnPort(t, port))
		dockerWith(t, container.Summary{
			ID: "other", Names: []string{"/other-local-registry"}, State: "running",
			Labels: map[string]string{ksailRegistryLabel: "other-local-registry"},
			Ports:  []container.Port{{PrivatePort: 5000, PublicPort: port - 1}},
		})

		output, err := runPush()
		require.NoError(t, err, output)
		assert.Positive(t, writes.Load())
	})

	t.Run("no Docker", func(t *testing.T) {
		port, writes := countingRegistry(t)
		t.Chdir(projectOnPort(t, port))
		t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

		output, err := runPush()
		require.NoError(t, err, output)
		assert.Positive(t, writes.Load())
	})
}

// A new project names no registry. The push then takes the address from the selected cluster, which
// can be another one.
func TestPushStopsAtTheRegistryThatTheSelectedClusterUses(t *testing.T) {
	port, writes := countingRegistry(t)
	dir := projectOnPort(t, port)
	t.Chdir(dir)

	cluster := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{
				"apiVersion": "fluxcd.controlplane.io/v1", "kind": "FluxInstance",
				"spec": {"sync": {"url": "oci://localhost:`+strconv.Itoa(int(port))+`/k8s", "ref": "dev"}}
			}`)
		},
	))
	t.Cleanup(cluster.Close)

	kubeconfig := filepath.Join(dir, "kubeconfig")
	t.Setenv("KUBECONFIG", kubeconfig)

	configure := func(connection string) {
		for name, content := range map[string]string{
			"ksail.yaml": `{apiVersion: ksail.io/v1alpha1, kind: Cluster, metadata: {name: mine},
				spec: {cluster: {connection: {` + connection + `}}, workload: {sourceDirectory: k8s}}}`,
			"kubeconfig": `{apiVersion: v1, kind: Config, current-context: kind-other, users: [],
				clusters: [{name: other, cluster: {server: "` + cluster.URL + `"}}],
				contexts: [{name: kind-other, context: {cluster: other}}]}`,
		} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		}
	}

	dockerWith(t, container.Summary{
		ID: "other", Names: []string{"/other-local-registry"}, State: "running",
		Labels: map[string]string{ksailRegistryLabel: "other-local-registry"},
		Ports:  []container.Port{{PrivatePort: 5000, PublicPort: port}},
	})

	configure("")

	output, err := runPush()
	require.ErrorContains(t, err, `what cluster "other" deploys`, output)
	assert.Zero(t, writes.Load(), "nothing may reach the registry of another cluster")

	// The way out that the message gives must work.
	require.ErrorContains(t, err, `spec.cluster.connection.context to "kind-other"`)
	configure("context: kind-other")

	output, err = runPush()
	require.NoError(t, err, output)
	assert.Positive(t, writes.Load())
}
