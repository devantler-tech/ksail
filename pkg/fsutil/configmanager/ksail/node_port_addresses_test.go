package configmanager_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A nested cluster publishes its API on the public address of a Hetzner server, which Talos'
// kube-proxy does not serve NodePorts on by itself.
//
//nolint:paralleltest,funlen // Uses t.Chdir to isolate filesystem state; a table of cases.
func TestLoadConfig_TalosNodePortAddresses(t *testing.T) {
	const (
		legacyOwn = "cluster:\n  proxy:\n    extraArgs:\n      nodeport-addresses: 10.0.0.0/8\n"
		ownFile   = "apiVersion: v1alpha1\nkind: KubeProxyConfig\nconfig:\n" +
			"  nodePortAddresses:\n    - 10.0.0.0/8\n"
		noCNI = "cluster:\n  network:\n    cni:\n      name: none\n"
	)

	everywhere := []any{"0.0.0.0/0", "::/0"}

	tests := map[string]struct {
		provider, cni, talos, patch, extra string
		wantArg                            []string
		wantConfig                         any
	}{
		"Hetzner": {
			provider: "Hetzner", cni: "Default", wantArg: []string{"0.0.0.0/0,::/0"},
		},
		"Hetzner with Calico": {
			provider: "Hetzner", cni: "Calico", wantArg: []string{"0.0.0.0/0,::/0"},
		},
		"Hetzner on Talos 1.14": {
			provider: "Hetzner", cni: "Default", talos: "v1.14.6", wantConfig: everywhere,
		},
		"Cilium replaces kube-proxy": {provider: "Hetzner", cni: "Cilium", patch: noCNI},
		"Docker keeps Talos' own":    {provider: "Docker", cni: "Default"},
		"autoscaled servers have no Hetzner firewall": {
			provider: "Hetzner",
			cni:      "Default",
			extra: "    autoscaler:\n      node:\n        enabled: Enabled\n        pools:\n" +
				"          - {name: a, serverType: cx23, location: fsn1, min: 0, max: 1}\n",
		},
		"own value wins": {
			provider: "Hetzner", cni: "Default", patch: legacyOwn, wantArg: []string{"10.0.0.0/8"},
		},
		"a comment is not an own value": {
			provider: "Hetzner",
			cni:      "Default",
			wantArg:  []string{"0.0.0.0/0,::/0"},
			patch:    "# nodeport-addresses: see the docs\nmachine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n",
		},
		"own value wins on Talos 1.14": {
			provider: "Hetzner", cni: "Default", talos: "v1.14.6", patch: ownFile,
			wantConfig: []any{"10.0.0.0/8"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			config := "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n" +
				"    distribution: Talos\n    distributionConfig: talos\n" +
				"    provider: " + test.provider + "\n    cni: " + test.cni + "\n"
			config += test.extra

			if test.talos != "" {
				config += "    talos:\n      version: " + test.talos + "\n"
			}

			require.NoError(t, os.WriteFile("ksail.yaml", []byte(config), 0o600))

			for _, dir := range []string{"cluster", "control-planes"} {
				require.NoError(t, os.MkdirAll(filepath.Join("talos", dir), 0o750))
			}

			if test.patch != "" {
				dir := "cluster"
				if test.patch == ownFile {
					dir = "control-planes"
				}

				require.NoError(t, os.WriteFile(
					filepath.Join("talos", dir, "own.yaml"), []byte(test.patch), 0o600,
				))
			}

			manager := configmanager.NewConfigManager(io.Discard, "")
			manager.Viper.SetConfigFile("ksail.yaml")

			_, err := manager.Load(configmanagerinterface.LoadOptions{})
			require.NoError(t, err)
			require.NotNil(t, manager.DistributionConfig.Talos)

			proxy := manager.DistributionConfig.Talos.ControlPlane().K8sProxyConfig()
			assert.Equal(t, test.wantArg, proxy.ExtraArgs()["nodeport-addresses"])
			assert.Equal(t, test.wantConfig, proxy.Config()["nodePortAddresses"])
		})
	}
}
