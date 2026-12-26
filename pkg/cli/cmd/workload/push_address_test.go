package workload_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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

	address, user, err := workload.ExportPushAddress(
		"project.test", 0, "user", "test-value", "oci://:443/app:v1",
	)

	require.NoError(t, err)
	assert.Equal(t, "project.test:443/app:v1", address)
	assert.Equal(t, "user", user)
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

// signInRegistry asks for a login on every request. It returns its port and how many logins it got.
func signInRegistry(t *testing.T) (uint16, *atomic.Int32) {
	t.Helper()

	logins := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Authorization") != "" {
				logins.Add(1)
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

	return uint16(port), logins
}

//nolint:paralleltest // changes the working directory.
func TestPushUsesTheLoginForTheConfiguredRegistryOnly(t *testing.T) {
	project, projectLogins := signInRegistry(t)
	other, otherLogins := signInRegistry(t)
	t.Chdir(projectOnPort(t, project))

	registryFlag := "--registry=user:test-value@localhost:" + strconv.Itoa(int(project))

	_, err := runPush(registryFlag, "oci://localhost/app:v1")
	require.Error(t, err)
	assert.Positive(t, projectLogins.Load(), "the project's registry gets the login")

	_, err = runPush(registryFlag, "oci://:"+strconv.Itoa(int(other))+"/app:v1")
	require.Error(t, err)
	assert.Zero(t, otherLogins.Load(), "another registry does not")
}
