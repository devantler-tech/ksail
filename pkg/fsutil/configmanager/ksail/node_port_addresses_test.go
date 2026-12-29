package configmanager_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	talosgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A nested cluster publishes its API on the public address of a Hetzner server, which Talos'
// kube-proxy does not serve NodePorts on by itself. The Talos firewall must let them through too.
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
	open := []string{"0.0.0.0/0", "::/0"}

	tests := map[string]struct {
		provider, cni, talos, patch, extra string
		scaffolded, noPatches              bool
		wantArg                            []string
		wantConfig                         any
		wantRule                           []string
	}{
		"Hetzner": {
			provider: "Hetzner", cni: "Default", wantArg: []string{"0.0.0.0/0,::/0"},
			wantRule: open,
		},
		"Hetzner with Calico": {
			provider: "Hetzner", cni: "Calico", wantArg: []string{"0.0.0.0/0,::/0"},
			wantRule: open,
		},
		"Hetzner on Talos 1.14": {
			provider: "Hetzner", cni: "Default", talos: "v1.14.6", wantConfig: everywhere,
			wantRule: open,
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
			wantRule: open,
			patch:    "# nodeport-addresses: see the docs\nmachine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n",
		},
		"own value wins on Talos 1.14": {
			provider: "Hetzner", cni: "Default", talos: "v1.14.6", patch: ownFile,
			wantConfig: []any{"10.0.0.0/8"},
		},
		"firewall files from project init": {
			provider: "Hetzner", cni: "Default", scaffolded: true,
			wantArg: []string{"0.0.0.0/0,::/0"}, wantRule: open,
		},
		"no patches folder": {
			provider:  "Hetzner",
			cni:       "Default",
			noPatches: true,
			wantArg:   []string{"0.0.0.0/0,::/0"},
		},
		"no patches folder on Talos 1.14": {
			provider: "Hetzner", cni: "Default", noPatches: true, talos: "v1.14.6",
			wantConfig: everywhere,
		},
		"no patches folder with Cilium": {provider: "Hetzner", cni: "Cilium", noPatches: true},
		"Talos firewall switched off": {
			provider: "Hetzner",
			cni:      "Default",
			wantArg:  []string{"0.0.0.0/0,::/0"},
			extra:    "  provider:\n    hetzner:\n      ingressFirewall: Disabled\n",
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

			if !test.noPatches {
				for _, dir := range []string{"cluster", "control-planes", "workers"} {
					require.NoError(t, os.MkdirAll(filepath.Join("talos", dir), 0o750))
				}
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

			if test.scaffolded {
				writeFirewallFiles(t)
			}

			manager := configmanager.NewConfigManager(io.Discard, "")
			manager.Viper.SetConfigFile("ksail.yaml")

			_, err := manager.Load(configmanagerinterface.LoadOptions{})
			require.NoError(t, err)
			require.NotNil(t, manager.DistributionConfig.Talos)

			proxy := manager.DistributionConfig.Talos.ControlPlane().K8sProxyConfig()
			assert.Equal(t, test.wantArg, proxy.ExtraArgs()["nodeport-addresses"])
			assert.Equal(t, test.wantConfig, proxy.Config()["nodePortAddresses"])

			// Every node serves NodePorts, so workers need the rule as much as control planes.
			talos := manager.DistributionConfig.Talos
			assert.Equal(t, test.wantRule, sourcesOfNodePort(talos.ControlPlane()))
			assert.Equal(t, test.wantRule, sourcesOfNodePort(talos.Worker()))
		})
	}
}

// writeFirewallFiles writes the Talos firewall patches the way 'ksail project init' does.
func writeFirewallFiles(t *testing.T) {
	t.Helper()

	const cidr, cniPort = "10.0.0.0/16", 4789

	for path, content := range map[string]string{
		"cluster/ingress-firewall-default-action.yaml": talosgenerator.IngressFirewallDefaultActionYAML,
		"control-planes/ingress-firewall-rules.yaml": talosgenerator.IngressFirewallCPRulesYAML(
			cidr, cniPort, nil,
		),
		"workers/ingress-firewall-rules.yaml": talosgenerator.IngressFirewallWorkerRulesYAML(
			cidr, cniPort, nil,
		),
	} {
		require.NoError(t, os.WriteFile(filepath.Join("talos", path), []byte(content), 0o600))
	}
}

// sourcesOfNodePort lists the networks that the Talos firewall rules let in on one TCP NodePort.
func sourcesOfNodePort(provider talosconfig.Provider) []string {
	const nodePort = 31000

	var sources []string

	for _, rule := range provider.NetworkRules().Rules() {
		if rule.Protocol() != nethelpers.ProtocolTCP {
			continue
		}

		for _, ports := range rule.PortRanges() {
			if ports[0] > nodePort || ports[1] < nodePort {
				continue
			}

			for _, subnet := range rule.Subnets() {
				sources = append(sources, subnet.String())
			}
		}
	}

	return sources
}
