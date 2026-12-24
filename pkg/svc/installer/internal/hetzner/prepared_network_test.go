package hetzner_test

import (
	"testing"
	"time"

	hetzner "github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/hetzner"
	hetznerprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cloud controller and the storage driver share one secret. The one installed last must not
// replace the approved network ID with a name.
func TestEveryComponentKeepsThePreparedNetworkID(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	prepared, err := hetznerprovider.WithBootstrapResources(
		ctx,
		hetznerprovider.BootstrapResources{
			Schema: 1, NetworkID: 12344, ImageID: 15780, Gateway: "10.77.0.5",
		},
	)
	require.NoError(t, err)

	for _, name := range []string{"hcloud-ccm", "hetzner-csi"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			installer := hetzner.NewInstaller(nil, "", "", time.Minute, hetzner.ChartConfig{
				Name:       name,
				SecretData: hetzner.BuildNetworkSecretData(testNetworkName),
			})

			assert.Equal(
				t,
				"12344",
				string(installer.NetworkSecretDataForTest(prepared)["network"]),
			)
			assert.Equal(
				t,
				testNetworkName,
				string(installer.NetworkSecretDataForTest(ctx)["network"]),
			)
		})
	}
}
