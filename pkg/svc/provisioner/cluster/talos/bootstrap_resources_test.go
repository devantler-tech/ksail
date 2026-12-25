package talosprovisioner_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/firewalllocktest"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bootstrapCluster = "dr-fixture"
	bootstrapCIDR    = "10.77.0.0/24"
	bootstrapGateway = "10.77.0.5"
	bootstrapNetwork = 12344
	bootstrapImage   = 15780
	bootstrapVersion = "v1.13.12"
)

func TestCreateWithPreparedHetznerResources(t *testing.T) {
	t.Parallel()

	for _, invalid := range []string{"", "image", "network"} {
		t.Run("invalid="+invalid, func(t *testing.T) {
			t.Parallel()

			var writes atomic.Int32

			endpoint := newBootstrapEndpoint(t, invalid, &writes)
			ctx, err := hetzner.WithBootstrapResources(t.Context(), hetzner.BootstrapResources{
				Schema:    1,
				NetworkID: bootstrapNetwork,
				ImageID:   bootstrapImage,
				Gateway:   bootstrapGateway,
			})
			require.NoError(t, err)

			err = newBootstrapProvisioner(endpoint).Create(ctx, bootstrapCluster)
			if invalid != "" {
				require.ErrorIs(t, err, hetzner.ErrBootstrapResourceMismatch)
				assert.Zero(
					t,
					writes.Load(),
					"changed prepared resources must stop before any API write",
				)

				return
			}

			require.ErrorContains(t, err, "fixture stops before a real server")
			assert.EqualValues(
				t,
				4,
				writes.Load(),
				"only the firewall, its name lock (reserve and release) and the server are written",
			)
		})
	}
}

func newBootstrapProvisioner(endpoint string) *talosprovisioner.Provisioner {
	client := hcloud.NewClient(hcloud.WithEndpoint(endpoint), hcloud.WithToken("test-token"))

	return talosprovisioner.NewProvisioner(nil, &talosprovisioner.Options{ControlPlaneNodes: 1}).
		WithLogWriter(io.Discard).
		WithInfraProvider(hetzner.NewProvider(client)).
		WithTalosOptions(v1alpha1.OptionsTalos{
			Version: bootstrapVersion, SchematicID: strings.Repeat("a", 64),
		}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			ControlPlaneServerType: "cx42", WorkerServerType: "cx42",
			Location: "fsn1", NetworkCIDR: bootstrapCIDR,
			PlacementGroupStrategy: v1alpha1.PlacementGroupStrategyNone,
		})
}

func newBootstrapEndpoint(t *testing.T, invalid string, writes *atomic.Int32) string {
	t.Helper()

	mux := http.NewServeMux()
	replies := map[string]string{
		"GET /servers":   `{"servers":[]}`,
		"GET /firewalls": `{"firewalls":[]}`,
		"GET /server_types": `{"server_types":[{"id":1,"name":"cx42",` +
			`"locations":[{"id":1,"name":"fsn1","available":true}]}]}`,
		fmt.Sprintf("GET /images/%d", bootstrapImage): bootstrapImageResponse(
			invalid != "image",
		),
		fmt.Sprintf("GET /networks/%d", bootstrapNetwork): bootstrapNetworkResponse(
			invalid != "network",
		),
	}

	for pattern, reply := range replies {
		mux.HandleFunc(pattern, func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(writer, reply)
		})
	}

	mux.HandleFunc("POST /firewalls", func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, `{"firewall":{"id":63}}`)
	})
	mux.HandleFunc("POST /servers", func(writer http.ResponseWriter, request *http.Request) {
		var create schema.ServerCreateRequest
		if assert.NoError(t, json.NewDecoder(request.Body).Decode(&create)) {
			assert.EqualValues(t, bootstrapImage, create.Image.ID)
			assert.Equal(t, []int64{bootstrapNetwork}, create.Networks)
		}

		writer.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(
			writer,
			`{"error":{"code":"invalid_input","message":"fixture stops before a real server"}}`,
		)
	})
	// Creating a cluster first reserves the firewall's name. The store answers that part.
	var locks firewalllocktest.Store

	resources := locks.Wrap(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			handler, pattern := mux.Handler(request)
			if pattern == "" {
				t.Errorf("unexpected Hetzner API request %s %s", request.Method, request.URL.Path)
			}

			writer.Header().Set("Content-Type", "application/json")
			handler.ServeHTTP(writer, request)
		}),
	)

	return serveCountingWrites(t, resources, writes)
}

// serveCountingWrites also counts the requests that reserve and release the lock.
func serveCountingWrites(t *testing.T, resources http.Handler, writes *atomic.Int32) string {
	t.Helper()

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodGet {
				writes.Add(1)
			}

			resources.ServeHTTP(writer, request)
		}),
	)
	t.Cleanup(server.Close)

	return server.URL
}

func bootstrapImageResponse(protected bool) string {
	return fmt.Sprintf(
		`{"image":{"id":%d,"type":"snapshot","status":"available","architecture":"x86",
		"protection":{"delete":%t},"labels":{"ksail.io/talos-version":%q,"ksail.io/talos-schematic":%q,
		"ksail.io/cluster":%q}}}`,
		bootstrapImage,
		protected,
		bootstrapVersion,
		strings.Repeat("a", 63),
		bootstrapCluster,
	)
}

func bootstrapNetworkResponse(matches bool) string {
	gateway := bootstrapGateway
	if !matches {
		gateway = "10.77.0.6"
	}

	return fmt.Sprintf(`{"network":{"id":%d,"name":%q,"ip_range":%q,
		"subnets":[{"type":"cloud","network_zone":"eu-central","ip_range":%q}],
		"routes":[{"destination":"0.0.0.0/0","gateway":%q}],
		"expose_routes_to_vswitch":false,"load_balancers":[]}}`,
		bootstrapNetwork, bootstrapCluster+"-network", bootstrapCIDR, bootstrapCIDR, gateway)
}
