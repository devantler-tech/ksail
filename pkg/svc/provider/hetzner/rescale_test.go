package hetzner_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rescaleTestLocation = "fsn1"
	rescaleTestServerID = 42
)

func rescaleTestType(name, architecture string, disk int) *hcloud.ServerType {
	return &hcloud.ServerType{
		Name:         name,
		Architecture: hcloud.Architecture(architecture),
		StorageType:  hcloud.StorageTypeLocal,
		Disk:         disk,
		Locations: []hcloud.ServerTypeLocation{{
			Location:  &hcloud.Location{Name: rescaleTestLocation},
			Available: true,
		}},
	}
}

func rescaleTestServer(disk int) *hcloud.Server {
	return &hcloud.Server{
		Name:            "node-1",
		ServerType:      rescaleTestType("cx33", "x86", disk),
		PrimaryDiskSize: disk,
	}
}

// TestInPlaceRescaleBlocker verifies when a server can be given a new type in
// place while keeping its disk.
//
//nolint:funlen // Table-driven test with one case per blocker.
func TestInPlaceRescaleBlocker(t *testing.T) {
	t.Parallel()

	withISO := rescaleTestServer(80)
	withISO.ISO = &hcloud.ISO{Name: "talos.iso"}

	ceph := rescaleTestType("cx43", "x86", 160)
	ceph.StorageType = hcloud.StorageTypeCeph

	tests := []struct {
		name    string
		server  *hcloud.Server
		desired *hcloud.ServerType
		blocked string
	}{
		{
			name:    "bigger disk",
			server:  rescaleTestServer(80),
			desired: rescaleTestType("cx43", "x86", 160),
		},
		{
			name:    "equal disk",
			server:  rescaleTestServer(80),
			desired: rescaleTestType("cpx31", "x86", 80),
		},
		{
			name: "smaller disk", server: rescaleTestServer(160),
			desired: rescaleTestType("cx33", "x86", 80), blocked: "smaller than",
		},
		{
			name: "architecture change", server: rescaleTestServer(80),
			desired: rescaleTestType("cax31", "arm", 160), blocked: "CPU architecture",
		},
		{
			name:    "storage change",
			server:  rescaleTestServer(80),
			desired: ceph,
			blocked: "storage type",
		},
		{
			name: "attached ISO", server: withISO,
			desired: rescaleTestType("cx43", "x86", 160), blocked: "ISO",
		},
		{
			name:    "unknown current type",
			server:  &hcloud.Server{Name: "node-1", PrimaryDiskSize: 80},
			desired: rescaleTestType("cx43", "x86", 160),
			blocked: "current type",
		},
		{name: "unknown new type", server: rescaleTestServer(80), blocked: "new server type"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			blocker := hetzner.InPlaceRescaleBlocker(testCase.server, testCase.desired)
			if testCase.blocked == "" {
				assert.Empty(t, blocker)

				return
			}

			assert.Contains(t, blocker, testCase.blocked)
		})
	}
}

// TestServerTypeAvailableIn verifies the per-location availability check.
func TestServerTypeAvailableIn(t *testing.T) {
	t.Parallel()

	serverType := rescaleTestType("cx43", "x86", 160)

	assert.True(t, hetzner.ServerTypeAvailableIn(serverType, rescaleTestLocation))
	assert.False(t, hetzner.ServerTypeAvailableIn(serverType, "hel1"))
	assert.False(t, hetzner.ServerTypeAvailableIn(serverType, ""))
	assert.False(t, hetzner.ServerTypeAvailableIn(nil, rescaleTestLocation))
}

// rescaleTestAPI fakes the Hetzner endpoints an in-place rescale uses and
// records the server actions in order.
type rescaleTestAPI struct {
	mu         sync.Mutex
	status     string
	serverType string
	actions    []string
	changeBody schema.ServerActionChangeTypeRequest
}

func (api *rescaleTestAPI) recorded() ([]string, schema.ServerActionChangeTypeRequest) {
	api.mu.Lock()
	defer api.mu.Unlock()

	return slices.Clone(api.actions), api.changeBody
}

func (api *rescaleTestAPI) server() schema.Server {
	api.mu.Lock()
	defer api.mu.Unlock()

	return schema.Server{
		ID:         rescaleTestServerID,
		Name:       "node-1",
		Status:     api.status,
		ServerType: schema.ServerType{Name: api.serverType},
	}
}

func (api *rescaleTestAPI) act(t *testing.T, writer http.ResponseWriter, request *http.Request) {
	t.Helper()

	command := request.PathValue("command")

	api.mu.Lock()
	api.actions = append(api.actions, command)

	switch command {
	case "shutdown", "poweroff":
		api.status = string(hcloud.ServerStatusOff)
	case "poweron":
		api.status = string(hcloud.ServerStatusRunning)
	case "change_type":
		err := json.NewDecoder(request.Body).Decode(&api.changeBody)
		if err != nil {
			t.Errorf("decode change_type body: %v", err)
		}

		api.serverType = api.changeBody.ServerType.Name
	default:
		t.Errorf("unexpected server action %q", command)
	}
	api.mu.Unlock()

	writeJSONResponse(t, writer, map[string]any{"action": successTestAction(1)})
}

func (api *rescaleTestAPI) start(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /servers/{id}", func(writer http.ResponseWriter, request *http.Request) {
		id, err := strconv.ParseInt(request.PathValue("id"), 10, 64)
		if err != nil || id != rescaleTestServerID {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusNotFound)
			_, _ = writer.Write(
				[]byte(`{"error":{"code":"not_found","message":"server not found"}}`),
			)

			return
		}

		writeJSONResponse(t, writer, schema.ServerGetResponse{Server: api.server()})
	})
	mux.HandleFunc(
		"POST /servers/{id}/actions/{command}",
		func(writer http.ResponseWriter, request *http.Request) { api.act(t, writer, request) },
	)
	mux.HandleFunc("GET /actions", func(writer http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, writer, map[string]any{"actions": []any{successTestAction(1)}})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

// TestRescaleServerActions verifies the power cycle and type change an in-place
// rescale performs: a graceful shutdown, a type change that keeps the disk, and
// a power on, each skipped when the server is already in that state.
func TestRescaleServerActions(t *testing.T) {
	t.Parallel()

	api := &rescaleTestAPI{status: string(hcloud.ServerStatusRunning), serverType: "cx33"}
	prov := hetzner.NewProvider(newTestHcloudClient(t, api.start(t).URL))
	server := &hcloud.Server{ID: rescaleTestServerID, Name: "node-1"}

	require.NoError(t, prov.PowerOffServer(t.Context(), server))
	require.NoError(t, prov.PowerOffServer(t.Context(), server), "an off server stays off")
	require.NoError(
		t,
		prov.ChangeServerType(t.Context(), server, rescaleTestType("cx43", "x86", 160)),
	)
	require.NoError(t, prov.PowerOnServer(t.Context(), server))
	require.NoError(t, prov.PowerOnServer(t.Context(), server), "a running server stays running")

	actions, body := api.recorded()

	assert.Equal(t, []string{"shutdown", "change_type", "poweron"}, actions)
	assert.Equal(t, "cx43", body.ServerType.Name)
	assert.False(t, body.UpgradeDisk, "the disk must be kept so the change can be reversed")

	current, err := prov.GetServerByID(t.Context(), rescaleTestServerID)
	require.NoError(t, err)
	assert.Equal(t, "cx43", current.ServerType.Name)
}

// TestGetServerByID_Missing verifies a missing server is reported as not found.
func TestGetServerByID_Missing(t *testing.T) {
	t.Parallel()

	api := &rescaleTestAPI{status: string(hcloud.ServerStatusRunning), serverType: "cx33"}
	prov := hetzner.NewProvider(newTestHcloudClient(t, api.start(t).URL))

	_, err := prov.GetServerByID(t.Context(), 7)

	require.ErrorIs(t, err, hetzner.ErrServerNotFound)
}
