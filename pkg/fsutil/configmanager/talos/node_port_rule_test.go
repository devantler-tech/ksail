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

// A project can limit the NodePorts of one role only. The other role still needs its rule.
func TestWithNodePortsOnEveryAddress_FirewallRulePerRole(t *testing.T) {
	t.Parallel()

	const (
		block = "apiVersion: v1alpha1\nkind: NetworkDefaultActionConfig\ningress: block\n"
		rule  = "apiVersion: v1alpha1\nkind: NetworkRuleConfig\nname: mine\nportSelector:\n" +
			"  ports:\n    - 31000\n  protocol: tcp\ningress:\n  - subnet: 10.0.0.0/8\n"
	)

	open := []string{"0.0.0.0/0", "::/0"}
	mine := []string{"10.0.0.0/8"}

	tests := map[string]struct {
		blockScope, ruleScope      talos.PatchScope
		wantControlPlane, wantWork []string
	}{
		"own rule for workers": {
			blockScope: talos.PatchScopeCluster, ruleScope: talos.PatchScopeWorker,
			wantControlPlane: open, wantWork: mine,
		},
		"own rule for control planes": {
			blockScope: talos.PatchScopeCluster, ruleScope: talos.PatchScopeControlPlane,
			wantControlPlane: mine, wantWork: open,
		},
		"only workers block": {
			blockScope: talos.PatchScopeWorker, ruleScope: talos.PatchScopeControlPlane,
			wantControlPlane: mine, wantWork: open,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configs, err := talos.NewConfigManager(t.TempDir(), "test", "1.32.0", "10.5.0.0/24").
				WithAdditionalPatches([]talos.Patch{
					{Path: "block", Scope: test.blockScope, Content: []byte(block)},
					{Path: "rule", Scope: test.ruleScope, Content: []byte(rule)},
				}).
				WithNodePortsOnEveryAddress().
				Load(configmanager.LoadOptions{})
			require.NoError(t, err)

			assert.Equal(t, test.wantControlPlane, nodePortSources(configs.ControlPlane()))
			assert.Equal(t, test.wantWork, nodePortSources(configs.Worker()))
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
		"JSON patch of the arguments": {
			patch: `[{"op":"add","path":"/cluster/proxy/extraArgs","value":{"nodeport-addresses":"10.0.0.0/8"}}]`,
			own:   true,
		},
		"JSON patch of the proxy": {
			patch: `[{"op":"add","path":"/cluster/proxy","value":{"extraArgs":{"nodeport-addresses":"10.0.0.0/8"}}}]`,
			own:   true,
		},
		"JSON patch of the whole document": {
			patch: `[{"op":"add","path":"","value":{"cluster":{"proxy":{"extraArgs":{"nodeport-addresses":"x"}}}}}]`,
			own:   true,
		},
		"JSON patch of the proxy without the argument": {
			patch: `[{"op":"add","path":"/cluster/proxy","value":{"disabled":false}}]`,
		},
		"JSON patch of another program's argument": {
			patch: `[{"op":"add","path":"/cluster/apiServer/extraArgs/nodeport-addresses","value":"x"}]`,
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
