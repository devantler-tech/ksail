package talosprovisioner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	settings "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	removalVIP = "192.0.2.90"
	removalDNS = "service.example.invalid"
)

type removalRuntime struct{}

func (removalRuntime) String() string        { return "metal" }
func (removalRuntime) RequiresInstall() bool { return true }
func (removalRuntime) InContainer() bool     { return false }

func removalBundle(t *testing.T, version string) *settings.Configs {
	t.Helper()

	contract, err := talosconfig.ParseContractFromVersion(version)
	require.NoError(t, err)
	base, err := settings.NewDefaultConfigsWithVersionContractAndPatches("", contract, nil)
	require.NoError(t, err)
	base, err = base.WithCertSANs([]string{removalDNS})
	require.NoError(t, err)

	return base
}

func removalInventory() []*hcloud.Server {
	servers := make([]*hcloud.Server, 4)
	for i := range servers {
		servers[i] = &hcloud.Server{
			ID:   int64(i + 1),
			Name: fmt.Sprintf("fixture-%d", i+1),
			PublicNet: hcloud.ServerPublicNet{
				IPv4: hcloud.ServerPublicNetIPv4{IP: net.ParseIP(fmt.Sprintf("192.0.2.%d", i+1))},
			},
		}
	}

	servers[1].PublicNet = hcloud.ServerPublicNet{}
	servers[1].PrivateNet = []hcloud.ServerPrivateNet{{IP: net.ParseIP("10.0.0.2")}}

	return servers
}

func removalConfig(
	t *testing.T,
	base *settings.Configs,
	servers []*hcloud.Server,
	identity string,
) *settings.Configs {
	t.Helper()

	sans, err := hetznerFloatingIPEndpointCertSANs(removalVIP, servers)
	require.NoError(t, err)
	rendered, err := hetznerEndpointConfigs(
		base,
		removalVIP,
		sans,
		true,
		func() (string, error) { return identity, nil },
	)
	require.NoError(t, err)

	return rendered
}

func removalProvisioner(
	t *testing.T,
	bundle *settings.Configs,
	servers []*hcloud.Server,
) *Provisioner {
	t.Helper()

	provisioner := NewProvisioner(
		bundle,
		nil,
	).WithLogWriter(io.Discard).
		WithHetznerOptions(v1alpha1.OptionsHetzner{FloatingIPEnabled: true})

	nodes := make([]nodeWithRole, 0, len(servers))
	for _, server := range servers {
		nodeIP, err := hetznerNodeTalosAddress(server)
		require.NoError(t, err)

		nodes = append(nodes, nodeWithRole{Role: RoleControlPlane, IP: nodeIP})
	}

	provisioner.recordControlPlanes("fixture", nodes)

	return provisioner
}

func removalApplied(
	t *testing.T,
	provisioner *Provisioner,
	input talosconfig.Provider,
	nodeIP string,
) talosconfig.Provider {
	t.Helper()

	desired, err := provisioner.buildDesiredConfigForNode(
		input,
		input,
		nodeWithRole{Role: RoleControlPlane, IP: nodeIP},
	)
	require.NoError(t, err)
	raw, err := desired.Bytes()
	require.NoError(t, err)
	actual, err := configloader.NewFromBytes(raw)
	require.NoError(t, err)
	_, err = actual.ValidateAsClient(removalRuntime{})
	require.NoError(t, err)

	return actual
}

func requireSameRemovalConfig(t *testing.T, before, after talosconfig.Provider) {
	t.Helper()

	diff, err := configdiff.DiffConfigs(before, after)
	require.NoError(t, err)
	// Keep the generated machine configuration out of failure logs.
	if diff != "" {
		t.Fatal("an unchanged survivor must have no config delta")
	}
}

func requireRemovalNames(t *testing.T, cfg talosconfig.Provider, nodeIP string, all []string) {
	t.Helper()
	require.True(t, hasHetznerFloatingIPConfig(cfg, removalVIP))

	for _, names := range [][]string{runningAPIServerCertSANs(cfg), cfg.RawV1Alpha1().MachineConfig.MachineCertSANs} {
		require.Contains(t, names, removalDNS)
		require.Contains(t, names, removalVIP)

		for _, direct := range all {
			require.Equal(t, direct == nodeIP, slices.Contains(names, direct))
		}
	}
}

// Enable the floating endpoint, refresh it twice around the reduction, then
// plan a separate invocation from the files. Compare full configs in memory.
func TestScaleDownEndpointIdentity(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v1.12.4", "v1.14.6"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			servers := removalInventory()
			base := removalBundle(t, version)
			direct, err := base.WithEndpoint("192.0.2.1")
			require.NoError(t, err)
			first := removalConfig(t, base, servers, "fixture")
			enabled := removalProvisioner(t, first, servers)
			prepared := removalConfig(t, base, servers, "fixture")
			preflight := removalProvisioner(t, prepared, servers)
			survivors := []*hcloud.Server{servers[2], servers[0], servers[1]}
			refreshed := removalConfig(t, prepared, survivors, "fixture")
			update := removalProvisioner(t, refreshed, survivors)
			again := removalProvisioner(t, removalBundle(t, version), survivors)
			running := make(map[string]talosconfig.Provider)

			for _, nodeIP := range update.controlPlaneAddresses {
				initial := removalApplied(t, enabled, direct.ControlPlane(), nodeIP)
				running[nodeIP] = initial
				requireRemovalNames(t, initial, nodeIP, enabled.controlPlaneAddresses)
				requireBootNames(t, enabled, nodeIP)
				after := removalApplied(t, update, initial, nodeIP)
				requireSameRemovalConfig(t, initial, after)
				requireRemovalNames(t, after, nodeIP, enabled.controlPlaneAddresses)
				requireSameRemovalConfig(t, after, removalApplied(t, again, after, nodeIP))
				changes, planErr := again.detectRoleMachineConfigDrift(
					after,
					after,
					RoleControlPlane,
				)
				require.NoError(t, planErr)
				require.Empty(t, changes)
			}

			require.NotContains(t, runningAPIServerCertSANs(refreshed.ControlPlane()), "192.0.2.4")
			require.NotContains(
				t,
				refreshed.Worker().RawV1Alpha1().MachineConfig.MachineCertSANs,
				"192.0.2.4",
			)
			require.Contains(t, runningAPIServerCertSANs(prepared.ControlPlane()), "192.0.2.4")
			requireRemovalRefusals(t, preflight, servers, running)
			requireRemovalRotation(t, base, servers, running["192.0.2.1"])
			requireRemovalWorker(t, first, update, again)
			requireReplacementAddress(t, enabled, servers)
		})
	}
}

func requireBootNames(t *testing.T, enabled *Provisioner, nodeIP string) {
	t.Helper()

	raw, err := enabled.marshalHetznerNode(
		enabled.talosConfigs.ControlPlane(), "fixture-control-plane-1", nodeIP,
	)
	require.NoError(t, err)
	boot, err := configloader.NewFromBytes(raw)
	require.NoError(t, err)
	requireRemovalNames(t, boot, nodeIP, enabled.controlPlaneAddresses)
}

func requireRemovalRefusals(
	t *testing.T,
	provisioner *Provisioner,
	servers []*hcloud.Server,
	running map[string]talosconfig.Provider,
) {
	t.Helper()

	provisioner.nodeConfigFetcher = func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
		return running[nodeIP], nil
	}
	check := func() error {
		return provisioner.proveRemovalEndpointNames(t.Context(), servers, 4, removalVIP)
	}
	require.NoError(t, check())

	running["10.0.0.2"] = provisioner.talosConfigs.ControlPlane()

	require.ErrorIs(t, check(), ErrControlPlaneScaleDownUnsafe)

	delete(running, "10.0.0.2")

	require.ErrorIs(t, check(), ErrControlPlaneScaleDownUnsafe)

	provisioner.nodeConfigFetcher = func(context.Context, string) (talosconfig.Provider, error) {
		return nil, io.ErrUnexpectedEOF
	}

	require.ErrorIs(t, check(), ErrControlPlaneScaleDownUnsafe)

	for _, nodeIP := range []string{"", removalVIP, "192.0.2.45"} {
		_, err := provisioner.talosConfigs.HetznerControlPlane(nodeIP)
		require.ErrorIs(t, err, settings.ErrInvalidPatch)
	}
}

func requireRemovalWorker(t *testing.T, first *settings.Configs, update, again *Provisioner) {
	t.Helper()

	node := nodeWithRole{Role: RoleWorker, IP: "192.0.2.100"}
	worker, err := update.buildDesiredConfigForNode(first.Worker(), first.ControlPlane(), node)
	require.NoError(t, err)
	require.NotContains(t, worker.RawV1Alpha1().MachineConfig.MachineCertSANs, "192.0.2.4")
	require.NotContains(t, runningAPIServerCertSANs(worker), "192.0.2.4")
	_, err = worker.ValidateAsClient(removalRuntime{})
	require.NoError(t, err)
	next, err := again.buildDesiredConfigForNode(worker, first.ControlPlane(), node)
	require.NoError(t, err)
	requireSameRemovalConfig(t, worker, next)
}

func requireReplacementAddress(t *testing.T, provisioner *Provisioner, servers []*hcloud.Server) {
	t.Helper()

	replacement := &hcloud.Server{ID: 5, Name: "fixture-5", PublicNet: hcloud.ServerPublicNet{
		IPv4: hcloud.ServerPublicNetIPv4{IP: net.ParseIP("192.0.2.5")},
	}}
	require.NoError(t, provisioner.addReplacementCertSAN(replacement, RoleControlPlane))
	fresh, err := provisioner.talosConfigs.HetznerControlPlane("192.0.2.5")
	require.NoError(t, err)
	requireRemovalNames(
		t,
		fresh,
		"192.0.2.5",
		append(slices.Clone(provisioner.controlPlaneAddresses), "192.0.2.5"),
	)
	require.True(t, hasHetznerVIPToken(fresh, removalVIP, "fixture"))
	sans, err := hetznerFloatingIPEndpointCertSANs(removalVIP, servers)
	require.NoError(t, err)
	require.Subset(t, runningAPIServerCertSANs(provisioner.talosConfigs.ControlPlane()), sans)
}

func requireRemovalRotation(
	t *testing.T,
	base *settings.Configs,
	servers []*hcloud.Server,
	current talosconfig.Provider,
) {
	t.Helper()
	next := removalConfig(t, base, servers, "next-fixture")
	provisioner := removalProvisioner(t, next, servers)
	changed := removalApplied(t, provisioner, current, "192.0.2.1")
	require.True(t, hasHetznerVIPToken(changed, removalVIP, "next-fixture"))
	require.Equal(t, runningAPIServerCertSANs(current), runningAPIServerCertSANs(changed))
	require.Equal(
		t,
		current.RawV1Alpha1().MachineConfig.MachineCertSANs,
		changed.RawV1Alpha1().MachineConfig.MachineCertSANs,
	)
	requireSameRemovalConfig(t, changed, removalApplied(t, provisioner, changed, "192.0.2.1"))
}

func TestScaleDownConfiguredNames(t *testing.T) {
	t.Parallel()

	const nodeIP = "192.0.2.1"

	for _, version := range []string{"v1.12.4", "v1.14.6"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			servers := removalInventory()
			base, err := removalBundle(
				t,
				version,
			).WithCertSANs([]string{removalVIP, nodeIP, removalDNS})
			require.NoError(t, err)
			first := removalConfig(t, base, servers, "fixture")
			running, err := first.HetznerControlPlane(nodeIP)
			require.NoError(t, err)
			again := removalProvisioner(t, base, servers[:3])
			changes, err := again.detectRoleMachineConfigDrift(running, running, RoleControlPlane)
			require.NoError(t, err)
			require.Equal(
				t,
				runningAPIServerCertSANs(base.ControlPlane()),
				runningAPIServerCertSANs(running),
			)
			require.Equal(
				t,
				base.ControlPlane().RawV1Alpha1().MachineConfig.MachineCertSANs,
				running.RawV1Alpha1().MachineConfig.MachineCertSANs,
			)
			require.Empty(t, changes)
			requireSameRemovalConfig(t, running, removalApplied(t, again, running, nodeIP))
		})
	}
}

func TestScaleDownDifferentCertificateNames(t *testing.T) {
	t.Parallel()

	const nodeIP = "192.0.2.1"

	for _, version := range []string{"v1.12.4", "v1.14.6"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			contract, err := talosconfig.ParseContractFromVersion(version)
			require.NoError(t, err)

			api := "cluster:\n  apiServer:\n    certSANs: [192.0.2.90, api.example.invalid]\n"
			if contract.MultidocKubernetesConfigSupported() {
				api = "apiVersion: v1alpha1\nkind: KubeAPIServerConfig\ncertExtraSANs: [192.0.2.90, api.example.invalid]\n"
			}

			base, err := settings.NewDefaultConfigsWithVersionContractAndPatches(
				"",
				contract,
				[]settings.Patch{
					{Scope: settings.PatchScopeControlPlane, Path: "api", Content: []byte(api)},
					{
						Scope: settings.PatchScopeControlPlane,
						Path:  "machine",
						Content: []byte(
							"machine:\n  certSANs: [192.0.2.1, node.example.invalid]\n",
						),
					},
				},
			)
			require.NoError(t, err)

			servers := removalInventory()
			first := removalConfig(t, base, servers, "fixture")
			running, err := first.HetznerControlPlane(nodeIP)
			require.NoError(t, err)

			wantAPI := append(slices.Clone(runningAPIServerCertSANs(base.ControlPlane())), nodeIP)
			wantMachine := append(
				slices.Clone(base.ControlPlane().RawV1Alpha1().MachineConfig.MachineCertSANs),
				removalVIP,
			)

			require.Equal(t, wantAPI, runningAPIServerCertSANs(running))
			require.Equal(t, wantMachine, running.RawV1Alpha1().MachineConfig.MachineCertSANs)
			again := removalProvisioner(t, base, servers[:3])
			requireSameRemovalConfig(t, running, removalApplied(t, again, running, nodeIP))
		})
	}
}

func prepareSurvivorRecheck(t *testing.T, fixture *removalFixture) *Provisioner {
	t.Helper()

	provisioner := fixture.provisioner.WithHetznerOptions(
		v1alpha1.OptionsHetzner{FloatingIPEnabled: true},
	)
	base := removalBundle(t, "v1.14.6")
	sans, err := hetznerFloatingIPEndpointCertSANs(
		fixture.floatingAddress,
		slices.Collect(maps.Values(fixture.servers)),
	)
	require.NoError(t, err)
	provisioner.talosConfigs, err = hetznerEndpointConfigs(
		base,
		fixture.floatingAddress,
		sans,
		true,
		func() (string, error) { return "fixture", nil },
	)
	require.NoError(t, err)

	return provisioner
}

func TestScaleDownSurvivorRecheck(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"changed", "unreadable", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			provisioner := prepareSurvivorRecheck(t, fixture)

			const name = "fixture-control-plane-1"

			uid := fixture.nodes[name].UID

			var rechecked bool

			provisioner.nodeConfigFetcher = func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
				fixture.mu.Lock()
				defer fixture.mu.Unlock()

				if target := fixture.nodes[name]; target != nil && target.Spec.Unschedulable &&
					nodeIP == "192.0.2.2" {
					rechecked = true

					switch scenario {
					case "changed":
						return provisioner.talosConfigs.ControlPlane(), nil
					case "unreadable":
						return nil, io.ErrUnexpectedEOF
					}
				}

				return provisioner.talosConfigs.HetznerControlPlane(nodeIP)
			}
			err := runRemovalScaleDown(fixture)
			require.True(t, rechecked, "must verify the survivor again after cordon: %v", err)

			if scenario == "unchanged" {
				require.NoError(t, err)
				require.Equal(t, []int64{1, 3}, fixture.deleted)

				return
			}

			require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
			require.Empty(t, fixture.leaves)
			require.Empty(t, fixture.deleted)
			require.Equal(t, uid, fixture.nodes[name].UID)
			require.False(t, fixture.nodes[name].Spec.Unschedulable)
			require.NoError(
				t,
				proveNoRemovalRecord(filepath.Dir(provisioner.options.KubeconfigPath), "fixture"),
			)
		})
	}
}

func TestScaleDownStoredTemplate(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v1.12.4", "v1.14.6"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			delete(fixture.servers, 5)
			fixture.floatingAddress = removalVIP
			fixture.floatingHolder = 3
			servers := []*hcloud.Server{
				fixture.servers[1],
				fixture.servers[2],
				fixture.servers[3],
				fixture.servers[4],
			}
			opts := v1alpha1.OptionsHetzner{
				FloatingIPEnabled:     true,
				NodeAutoscalerEnabled: true,
				AutoscalerNodePools:   []v1alpha1.NodePool{{Name: "pool1"}},
			}
			first := removalConfig(t, removalBundle(t, version), servers, "fixture")
			provisioner := removalProvisioner(t, first, servers).WithHetznerOptions(opts)
			fixture.template = storedRemovalTemplate(t, provisioner)
			raw, err := decodeAutoscalerCloudInit(
				installedAutoscalerNodeConfigs(fixture.template)["pool1"].CloudInit,
			)
			require.NoError(t, err)
			stored, err := configloader.NewFromBytes(raw)
			require.NoError(t, err)
			delete(fixture.servers, 4)
			refreshed := removalConfig(t, first, servers[:3], "fixture")
			final, err := provisioner.buildAutoscalerPoolConfigs(refreshed.Bundle())
			require.NoError(t, err)
			drift, err := autoscalerTemplateDrift(fixture.template, final)
			require.NoError(t, err)
			require.Empty(t, drift)

			var log bytes.Buffer

			fresh := fixture.provisioner.WithHetznerOptions(opts).WithLogWriter(&log)
			fresh.talosConfigs = removalBundle(t, version)
			fresh.nodeConfigFetcher = func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
				return first.HetznerControlPlane(nodeIP)
			}
			spec := &v1alpha1.ClusterSpec{ControlPlanes: 3}
			result, err := fresh.DiffConfig(t.Context(), "fixture", spec, spec.DeepCopy())
			require.NoError(t, err)
			require.Positive(t, fixture.templateReads)
			require.NotContains(t, log.String(), "Failed to")
			require.Len(t, fresh.controlPlaneAddresses, 3)
			require.Contains(t, stored.RawV1Alpha1().MachineConfig.MachineCertSANs, removalDNS)
			require.NotContains(t, stored.RawV1Alpha1().MachineConfig.MachineCertSANs, "192.0.2.4")
			require.NotContains(t, runningAPIServerCertSANs(stored), "192.0.2.4")
			require.Zero(t, result.TotalChanges())
		})
	}
}

// Exercise the actual pre-scaling writer, including a retry after a conflict
// with an older template. A repeat with the same input must skip the rollout.
func storedRemovalTemplate(t *testing.T, provisioner *Provisioner) *corev1.Secret {
	t.Helper()

	client := fake.NewClientset()
	legacy, err := provisioner.talosConfigs.WithCertSANs(
		append([]string{removalVIP}, provisioner.controlPlaneAddresses...),
	)
	require.NoError(t, err)
	oldPools, err := provisioner.buildAutoscalerPoolConfigs(legacy.Bundle())
	require.NoError(t, err)
	wrote, err := provisioner.storeAutoscalerTemplates(t.Context(), client, "123456789", oldPools)
	require.NoError(t, err)
	require.True(t, wrote)

	var attempts int

	client.PrependReactor(
		"update",
		"secrets",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			attempts++
			if attempts == 1 {
				return true, nil, apierrors.NewConflict(
					action.GetResource().GroupResource(),
					autoscalerConfigSecretName,
					nil,
				)
			}

			return false, nil, nil
		},
	)

	pools, err := provisioner.buildAutoscalerPoolConfigs(provisioner.talosConfigs.Bundle())
	require.NoError(t, err)

	for _, expectWrite := range []bool{true, false} {
		changed, writeErr := provisioner.storeAutoscalerTemplates(
			t.Context(),
			client,
			"123456789",
			pools,
		)
		require.NoError(t, writeErr)
		require.Equal(t, expectWrite, changed)
	}

	require.Equal(t, 2, attempts)
	stored, err := client.CoreV1().
		Secrets(autoscalerConfigSecretNamespace).
		Get(t.Context(), autoscalerConfigSecretName, metav1.GetOptions{})
	require.NoError(t, err)

	return stored
}

func TestScaleDownRenderAddresses(t *testing.T) {
	t.Parallel()
	base := removalBundle(t, "v1.14.6")

	const direct = "192.0.2.1"
	for _, names := range [][]string{{direct, removalVIP}, {removalVIP, direct}, {direct, removalVIP, direct}} {
		rendered, err := RenderMachineConfigs(
			base,
			v1alpha1.ProviderHetzner,
			v1alpha1.OptionsHetzner{FloatingIPEnabled: true},
			RenderOptions{EndpointIP: removalVIP, CertSANs: names},
		)
		require.NoError(t, err)
		cp, err := configloader.NewFromBytes(rendered.ControlPlane)
		require.NoError(t, err)
		requireRemovalNames(t, cp, direct, []string{direct, "192.0.2.2"})
	}
}

// Without an endpoint, the names and the VIP block use the one the rendered configuration has,
// wherever it was set.
func TestScaleDownRenderUsesTheConfiguredEndpoint(t *testing.T) {
	t.Parallel()

	const (
		direct  = "192.0.2.1"
		patched = "2001:db8::90"
	)

	derived := removalBundle(t, "v1.14.6")
	configured, err := derived.WithEndpoint(removalVIP)
	require.NoError(t, err)

	for endpoint, base := range map[string]*settings.Configs{
		derived.ControlPlane().K8sClusterConfig().ClusterEndpoint().Hostname(): derived,
		removalVIP: configured,
		patched:    endpointPatchedBundle(t, "https://["+patched+"]:6443"),
	} {
		rendered, err := renderFloating(base, direct, strings.ToUpper(endpoint))
		require.NoError(t, err)
		cp, err := configloader.NewFromBytes(rendered.ControlPlane)
		require.NoError(t, err)
		require.Equal(t, endpoint, cp.K8sClusterConfig().ClusterEndpoint().Hostname())
		require.Subset(t, runningAPIServerCertSANs(cp), []string{endpoint, direct})
		require.True(t, hasHetznerFloatingIPConfig(cp, endpoint))

		_, err = renderFloating(base, direct, "192.0.2.2")
		require.ErrorIs(t, err, errAmbiguousRenderNames)
	}

	// The VIP block needs an address, so a DNS endpoint is refused instead of rendered without one.
	_, err = renderFloating(endpointPatchedBundle(t, "https://"+removalDNS+":6443"))
	require.ErrorIs(t, err, errRenderFloatingEndpoint)
}

func renderFloating(base *settings.Configs, names ...string) (*RenderedMachineConfigs, error) {
	return RenderMachineConfigs(
		base,
		v1alpha1.ProviderHetzner,
		v1alpha1.OptionsHetzner{FloatingIPEnabled: true},
		RenderOptions{CertSANs: names},
	)
}

func endpointPatchedBundle(t *testing.T, endpoint string) *settings.Configs {
	t.Helper()

	contract, err := talosconfig.ParseContractFromVersion("v1.12.4")
	require.NoError(t, err)
	patched, err := settings.NewDefaultConfigsWithVersionContractAndPatches(
		"",
		contract,
		[]settings.Patch{{
			Scope:   settings.PatchScopeCluster,
			Path:    "endpoint",
			Content: []byte("cluster:\n  controlPlane:\n    endpoint: " + endpoint + "\n"),
		}},
	)
	require.NoError(t, err)

	return patched
}

func TestScaleDownRenderInput(t *testing.T) {
	t.Parallel()

	var opts RenderOptions

	endpoint := net.ParseIP(removalVIP)
	names, err := opts.firstControlPlaneNames(endpoint)
	require.NoError(t, err)
	require.Empty(t, names)

	for _, invalid := range [][]string{
		{removalVIP},
		{removalVIP, removalVIP},
		{removalVIP, "::ffff:" + removalVIP},
		{removalVIP, "host.example"},
		{"192.0.2.1"},
		{"192.0.2.1", "192.0.2.2", removalVIP},
	} {
		opts.CertSANs = invalid
		_, err = opts.firstControlPlaneNames(endpoint)
		require.ErrorIs(t, err, errAmbiguousRenderNames)
	}

	// Generic non-floating renders still accept explicitly configured DNS names.
	rendered, err := RenderMachineConfigs(
		removalBundle(t, "v1.14.6"),
		v1alpha1.ProviderHetzner,
		v1alpha1.OptionsHetzner{},
		RenderOptions{EndpointIP: removalVIP, CertSANs: []string{"other.example.invalid"}},
	)
	require.NoError(t, err)
	cp, err := configloader.NewFromBytes(rendered.ControlPlane)
	require.NoError(t, err)
	require.Contains(t, runningAPIServerCertSANs(cp), "other.example.invalid")
}
