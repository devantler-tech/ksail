package talos_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	talos "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Talos accepts what any rule allows, so the NodePort rule must stay away from a project that
// already limits a NodePort, and from one whose firewall lets everything in anyway.
func TestWithNodePortsOnEveryAddress_FirewallRule(t *testing.T) {
	t.Parallel()

	const (
		block = "apiVersion: v1alpha1\nkind: NetworkDefaultActionConfig\n" +
			"ingress: block # everything else\n"
		accept = "apiVersion: v1alpha1\nkind: NetworkDefaultActionConfig\ningress: accept\n"
		rule   = "---\napiVersion: v1alpha1\nkind: NetworkRuleConfig\nname: mine\nportSelector:\n"
		from   = "ingress:\n  - subnet: 10.0.0.0/8\n"
	)

	open := []string{"0.0.0.0/0", "::/0"}
	mine := []string{"10.0.0.0/8"}

	tests := map[string]struct {
		patch string
		want  []string
	}{
		"no firewall":                 {patch: "machine:\n  sysctls:\n    vm.swappiness: \"1\"\n"},
		"firewall accepts by default": {patch: accept},
		"firewall blocks by default":  {patch: block, want: open},
		"own rule for a range of NodePorts": {
			patch: block + rule + "  ports:\n    - 443\n    - 31000-31100\n  protocol: tcp\n" + from,
			want:  mine,
		},
		"own rule for one NodePort leaves the others closed": {
			patch: block + rule + "  ports:\n    - 30080\n  protocol: tcp\n" + from,
		},
		"own rule for other ports": {
			patch: block + rule + "  ports:\n    - 29999\n    - 32768\n  protocol: tcp\n" + from,
			want:  open,
		},
		"own rule for UDP": {
			patch: block + rule + "  ports:\n    - 31000\n  protocol: udp\n" + from,
			want:  open,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configs, err := talos.NewConfigManager(t.TempDir(), "test", "1.32.0", "10.5.0.0/24").
				WithAdditionalPatches([]talos.Patch{{
					Path: "own", Scope: talos.PatchScopeCluster, Content: []byte(test.patch),
				}}).
				WithNodePortsOnEveryAddress().
				Load(configmanager.LoadOptions{})
			require.NoError(t, err)

			// Every node serves NodePorts, so workers need the rule as much as control planes.
			assert.Equal(t, test.want, nodePortSources(configs.ControlPlane()))
			assert.Equal(t, test.want, nodePortSources(configs.Worker()))
		})
	}
}

// Only a setting of kube-proxy itself is a choice of the project. The same words elsewhere are not.
func TestNodePortsOnEveryAddress_KeepsOnlyAnOwnChoice(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		patch string
		own   bool
	}{
		"argument": {
			patch: "cluster:\n  proxy:\n    extraArgs:\n      \"nodeport-addresses\": 10.0.0.0/8\n",
			own:   true,
		},
		"flow style": {
			patch: "cluster: {proxy: {extraArgs: {nodeport-addresses: 10.0.0.0/8}}}\n", own: true,
		},
		"configuration file, second document": {
			patch: "machine: {}\n---\nkind: KubeProxyConfig\nconfig:\n  nodePortAddresses: [10.0.0.0/8]\n",
			own:   true,
		},
		"argument in the configuration file": {
			patch: "kind: KubeProxyConfig\nextraArgs:\n  nodeport-addresses: 10.0.0.0/8\n",
			own:   true,
		},
		"JSON patch": {
			patch: `[{"op":"add","path":"/cluster/proxy/extraArgs/nodeport-addresses","value":"10.0.0.0/8"}]`,
			own:   true,
		},
		"annotation": {
			patch: "machine:\n  nodeAnnotations:\n    example.com/note: nodePortAddresses\n",
		},
		"another program's argument": {
			patch: "cluster:\n  apiServer:\n    extraArgs:\n      nodeport-addresses: x\n",
		},
		"comment": {patch: "machine: {} # nodeport-addresses\n"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			patches := talos.NodePortsOnEveryAddress(
				[]talos.Patch{{Content: []byte(test.patch)}},
				nil,
			)
			assert.Equal(t, test.own, len(patches) == 1)
		})
	}
}

// nodePortSources lists the networks that the Talos firewall rules let in on TCP port 31000.
func nodePortSources(provider talosconfig.Provider) []string {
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
