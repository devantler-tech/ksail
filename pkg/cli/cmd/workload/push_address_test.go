package workload_test

import (
	"fmt"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An address on the command line may leave parts out. The host decides which registry it is, so the
// port and login of the project's registry are used for that registry only.
func TestPushAddressKeepsPortAndLoginForTheSameRegistryOnly(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		address  string
		want     string
		wantUser string
	}{
		"same registry":            {"oci://project.test/app:v1", "project.test:5050/app:v1", "user"},
		"same registry, uppercase": {"oci://PROJECT.test/app:v1", "project.test:5050/app:v1", "user"},
		"only a repository":        {"oci:///app:v1", "project.test:5050/app:v1", "user"},
		"another host":             {"oci://other.test/app:v1", "other.test/app:v1", ""},
		"another port":             {"oci://:6060/app:v1", "project.test:6060/app:v1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			address, user, err := workload.ExportPushAddress(
				"project.test", 5050, "user", "test-value", test.address,
			)

			require.NoError(t, err)
			assert.Equal(t, test.want, address)
			assert.Equal(t, test.wantUser, user)
		})
	}
}

func TestPushAddressKeepsLoginForTheDefaultPort(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		host, port, wantUser string
	}{
		{"project.test", "443", "user"},
		{"project.test", "80", "user"}, // a local registry may use plain HTTP
		{"project.test", "5000", ""},
		{"registry.example.com", "443", "user"},
		{"registry.example.com", "80", ""},
		{"myorg", "443", ""}, // without a port this is a repository on Docker Hub
		{"myorg", "80", ""},
	} {
		t.Run(test.host+":"+test.port, func(t *testing.T) {
			t.Parallel()

			address, user, err := workload.ExportPushAddress(
				test.host, 0, "user", "test-value", "oci://:"+test.port+"/app:v1",
			)

			require.NoError(t, err)
			assert.Equal(t, test.host+":"+test.port+"/app:v1", address)
			assert.Equal(t, test.wantUser, user)
		})
	}
}

func TestPushAddressWithTheProjectsOwnHost(t *testing.T) {
	t.Parallel()

	for _, host := range []string{
		"localhost", "registry", "project.test", "registry.example.com", "docker.io", "index.docker.io",
	} {
		for _, port := range []int32{0, 5000} {
			for _, typed := range []string{"", host, strings.ToUpper(host)} {
				t.Run(fmt.Sprintf("%s:%d as %q", host, port, typed), func(t *testing.T) {
					t.Parallel()

					address, user, err := workload.ExportPushAddress(
						host, port, "user", "test-value", "oci://"+typed+"/app:v1",
					)

					want := host + "/app:v1"
					if port > 0 {
						want = fmt.Sprintf("%s:%d/app:v1", host, port)
					}

					require.NoError(t, err)
					assert.Equal(t, want, address)
					assert.Equal(t, "user", user)
				})
			}
		}
	}
}

func TestPushAddressKeepsLoginForEveryNameOfDockerHub(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		host, address, want, wantUser string
	}{
		{"docker.io", "oci://index.docker.io/team/app:v1", "index.docker.io/team/app:v1", "user"},
		{"index.docker.io", "oci://docker.io/team/app:v1", "docker.io/team/app:v1", "user"},
		{"team", "oci://docker.io/team/app:v1", "docker.io/team/app:v1", "user"},
		{"docker.io", "oci://ghcr.io/team/app:v1", "ghcr.io/team/app:v1", ""},
		{"ghcr.io", "oci://index.docker.io/team/app:v1", "index.docker.io/team/app:v1", ""},
	} {
		t.Run(test.host+" to "+test.address, func(t *testing.T) {
			t.Parallel()

			address, user, err := workload.ExportPushAddress(
				test.host, 0, "user", "test-value", test.address,
			)

			require.NoError(t, err)
			assert.Equal(t, test.want, address)
			assert.Equal(t, test.wantUser, user)
		})
	}
}

func TestPushAddressNeedsAPortForANameWithoutADot(t *testing.T) {
	t.Parallel()

	_, _, err := workload.ExportPushAddress(
		"project.test", 5050, "user", "test-value", "oci://my-registry/app:v1",
	)

	require.ErrorIs(t, err, workload.ErrRegistryPortRequired)
	require.ErrorContains(
		t,
		err,
		"oci://my-registry:<port>/app:v1, or oci://docker.io/my-registry/app:v1",
	)

	address, _, err := workload.ExportPushAddress(
		"project.test", 5050, "user", "test-value", "oci://localhost/app:v1",
	)

	require.NoError(t, err)
	assert.Equal(t, "localhost/app:v1", address)
}

// registryCalls counts what a registry received.
type registryCalls struct {
	requests, logins atomic.Int32
}

// signInRegistry asks for a login on every request. It returns its port and what it received.
func signInRegistry(t *testing.T) (uint16, *registryCalls) {
	t.Helper()

	calls := &registryCalls{}
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			calls.requests.Add(1)

			if request.Header.Get("Authorization") != "" {
				calls.logins.Add(1)
			}

			writer.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			writer.WriteHeader(http.StatusUnauthorized)
		},
	))
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	require.NoError(t, err)

	port, err := strconv.ParseUint(address.Port(), 10, 16)
	require.NoError(t, err)

	return uint16(port), calls
}

//nolint:paralleltest // changes the working directory.
func TestPushUsesTheLoginForTheConfiguredRegistryOnly(t *testing.T) {
	project, projectCalls := signInRegistry(t)
	other, otherCalls := signInRegistry(t)
	t.Chdir(projectOnPort(t, project))

	registryFlag := "--registry=user:test-value@localhost:" + strconv.Itoa(int(project))

	_, err := runPush(registryFlag, "oci://localhost/app:v1")
	require.Error(t, err)
	assert.Positive(t, projectCalls.logins.Load(), "the project's registry gets the login")

	_, err = runPush(registryFlag, "oci://:"+strconv.Itoa(int(other))+"/app:v1")
	require.Error(t, err)
	assert.Positive(t, otherCalls.requests.Load(), "the push reaches the other registry")
	assert.Zero(t, otherCalls.logins.Load(), "another registry does not get the login")
}

// An address with a host and a port got neither the login nor the tag of the project's registry (#9355).
//
//nolint:paralleltest // changes the working directory.
func TestPushToACompleteAddressUsesTheLoginForTheConfiguredRegistryOnly(t *testing.T) {
	project, projectCalls := signInRegistry(t)
	other, otherCalls := signInRegistry(t)
	dir := projectOnPort(t, project)
	t.Chdir(dir)

	path := filepath.Join(dir, "ksail.yaml")
	config, err := os.ReadFile(path) //nolint:gosec // a file of this test
	require.NoError(t, err)

	withLogin := strings.Replace(string(config), "registry: localhost", "registry: user:test-value@localhost", 1)
	require.NotEqual(t, string(config), withLogin)
	require.NoError(t, os.WriteFile(path, []byte(withLogin), 0o600))

	_, err = runPush("oci://localhost:" + strconv.Itoa(int(project)) + "/app")
	require.Error(t, err)
	assert.Positive(t, projectCalls.logins.Load(), "the project's registry gets the login")

	_, err = runPush("oci://localhost:" + strconv.Itoa(int(other)) + "/app")
	require.Error(t, err)
	assert.Positive(t, otherCalls.requests.Load(), "the push reaches the other registry")
	assert.Zero(t, otherCalls.logins.Load(), "another registry does not get the login")
}

//nolint:paralleltest // changes the working directory.
func TestPushToACompleteAddressFillsInTheTag(t *testing.T) {
	port, writes := countingRegistry(t)
	dir := projectOnPort(t, port)
	t.Chdir(dir)

	address := "localhost:" + strconv.Itoa(int(port)) + "/app"

	output, err := runPush("oci://" + address)
	require.NoError(t, err, output)
	assert.Contains(t, output, address+":dev")
	assert.Positive(t, writes.Load())

	path := filepath.Join(dir, "ksail.yaml")
	config, err := os.ReadFile(path) //nolint:gosec // a file of this test
	require.NoError(t, err)

	withoutRegistry := strings.Replace(
		string(config), "    localRegistry:\n      registry: localhost:"+strconv.Itoa(int(port))+"\n", "", 1,
	) + "    tag: stable\n"
	require.NotContains(t, withoutRegistry, "localRegistry")
	require.NoError(t, os.WriteFile(path, []byte(withoutRegistry), 0o600))

	for _, test := range []struct{ typed, want string }{{"", ":stable"}, {":v1", ":v1"}} {
		output, err = runPush("oci://" + address + test.typed)
		require.NoError(t, err, output)
		assert.Contains(t, output, address+test.want)
	}
}
