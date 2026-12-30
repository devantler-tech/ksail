package talosprovisioner_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The servers never joined a network with another name (#9508), so KSail stops before it asks Hetzner.
func TestAnotherHetznerNetworkNameIsRefused(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusInternalServerError)
		}),
	)
	t.Cleanup(server.Close)

	provisioner := talosprovisioner.NewProvisioner(nil, &talosprovisioner.Options{}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{NetworkName: "shared"})

	_, err := provisioner.SelectHetznerNetworkForTest(
		t.Context(),
		hetzner.NewProvider(
			hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test-token")),
		),
		"lab",
	)
	require.ErrorIs(t, err, hetzner.ErrNetworkNameNotUsed)
	require.ErrorContains(t, err, "lab-network")
	assert.Zero(t, requests.Load())
}

// A refused name must not leave anything behind, such as a paid snapshot of the Talos image.
func TestCreateRefusesAnotherHetznerNetworkNameFirst(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusInternalServerError)
		}),
	)
	t.Cleanup(server.Close)

	provisioner := talosprovisioner.NewProvisioner(nil, &talosprovisioner.Options{}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{NetworkName: "shared"}).
		WithInfraProvider(hetzner.NewProvider(
			hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test-token")),
		))

	err := provisioner.Create(t.Context(), "lab")
	require.ErrorIs(t, err, hetzner.ErrNetworkNameNotUsed)
	assert.Zero(t, requests.Load())
}
