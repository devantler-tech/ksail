package talosprovisioner_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	v1alpha1talos "github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Create puts the cluster name in front of the mirror names. The project files do not have it,
// so a node added later must take those addresses from the running cluster. Registry settings
// that belong to one role stay with that role.
func TestAddedDockerNodeUsesTheMirrorsOfTheCluster(t *testing.T) {
	t.Parallel()

	const clusterName = "mirrored"

	running := createTestTalosConfigs(t, clusterName)
	require.NoError(t, running.ApplyMirrorRegistries([]talosconfigmanager.MirrorRegistry{
		{
			Host: "ghcr.io", Endpoints: []string{"http://mirrored-ghcr.io:5000"},
			Username: "control-plane-user", Password: "secret",
		},
		{Host: "quay.io", Endpoints: []string{"https://removed.example.com"}},
		{Host: "localhost:5050", Endpoints: []string{"http://mirrored-local-registry:5000"}},
	}))

	project, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{
		{Path: "mirrors", Scope: talosconfigmanager.PatchScopeCluster, Content: []byte(
			"machine: {registries: {mirrors: {ghcr.io: {endpoints: [\"http://ghcr.io:5000\"]}}}}",
		)},
		{Path: "login", Scope: talosconfigmanager.PatchScopeWorker, Content: []byte(
			"machine: {registries: {config: {registry.example.com: {auth: {username: worker-user}}}}}",
		)},
	})
	require.NoError(t, err)

	provisioner, _ := syncWithRunning(t, clusterName, project, running)

	worker := registriesOf(t, provisioner, talosprovisioner.RoleWorker)
	controlPlane := registriesOf(t, provisioner, talosprovisioner.RoleControlPlane)

	for _, registries := range []v1alpha1talos.RegistriesConfig{worker, controlPlane} {
		require.Contains(t, registries.RegistryMirrors, "ghcr.io")
		assert.Equal(t, []string{"http://mirrored-ghcr.io:5000"},
			registries.RegistryMirrors["ghcr.io"].MirrorEndpoints)
		assert.NotContains(t, registries.RegistryMirrors, "quay.io")
		require.Contains(t, registries.RegistryMirrors, "localhost:5050", "the local registry")
		assert.Equal(t, []string{"http://mirrored-local-registry:5000"},
			registries.RegistryMirrors["localhost:5050"].MirrorEndpoints)
		assert.NotContains(t, registries.RegistryConfig, "ghcr.io")
	}

	require.Contains(t, worker.RegistryConfig, "registry.example.com")
	assert.Equal(t, "worker-user",
		worker.RegistryConfig["registry.example.com"].RegistryAuth.RegistryUsername)
	assert.NotContains(t, controlPlane.RegistryConfig, "registry.example.com")
}

const (
	noContainer = "The registry mirror for %s has no container"
	stopped     = "The registry mirror for %s is stopped. Start the container mirrored-%[1]s"
)

// mirrorCase is a registry mirror in the project files, and what a new node gets.
type mirrorCase struct {
	host    string
	project []string
	want    []string
	warning string
}

func mirrorCases() map[string]mirrorCase {
	return map[string]mirrorCase{
		"address without the name of the cluster": {
			host:    "ghcr.io",
			project: []string{"http://ghcr.io:5000"},
			want:    []string{"http://mirrored-ghcr.io:5000"},
		},
		"with a second address": {
			host:    "ghcr.io",
			project: []string{"http://ghcr.io:5000", "https://ghcr.io"},
			want:    []string{"http://mirrored-ghcr.io:5000", "https://ghcr.io"},
		},
		"not in the project files": {
			host: "ghcr.io", want: []string{"http://mirrored-ghcr.io:5000"},
		},
		"with the second address first": {
			host:    "ghcr.io",
			project: []string{"https://ghcr.io", "http://ghcr.io:5000"},
			want:    []string{"https://ghcr.io", "http://mirrored-ghcr.io:5000"},
		},
		"both forms of the address": {
			host: "ghcr.io",
			project: []string{
				"http://ghcr.io:5000", "https://ghcr.io", "http://mirrored-ghcr.io:5000",
			},
			want: []string{"http://mirrored-ghcr.io:5000", "https://ghcr.io"},
		},
		"container of an older KSail": {
			host: "registry.k8s.io", want: []string{"http://mirrored-registry.k8s.io:5000"},
		},
		"container that can be of another cluster": {host: "2-registry.k8s.io"},
		"registry with a port": {
			host: "registry.example.com:5000",
			want: []string{"http://mirrored-registry.example.com-5000:5000"},
		},
		"stopped container that is not used": {
			host:    "docker.io",
			project: []string{"https://mirror.example.com"},
			want:    []string{"https://mirror.example.com"},
		},
		"registry with a port in the project files": {
			host:    "registry.example.com:5000",
			project: []string{"http://registry.example.com-5000:5000"},
			want:    []string{"http://mirrored-registry.example.com-5000:5000"},
		},
		"own address of the user": {
			host:    "ghcr.io",
			project: []string{"https://mirror.example.com"},
			want:    []string{"https://mirror.example.com"},
		},
	}
}

// brokenMirrorCases are the mirrors that do not work.
func brokenMirrorCases() map[string]mirrorCase {
	return map[string]mirrorCase{
		"no container": {
			host:    "quay.io",
			project: []string{"http://quay.io:5000"},
			warning: noContainer,
		},
		"no container but a second address": {
			host:    "quay.io",
			project: []string{"http://quay.io:5000", "https://quay.io"},
			want:    []string{"https://quay.io"},
			warning: noContainer,
		},
		"stopped container": {
			host:    "docker.io",
			project: []string{"http://docker.io:5000"},
			want:    []string{"http://mirrored-docker.io:5000"},
			warning: stopped,
		},
		"container of another cluster": {
			host:    "gcr.io",
			project: []string{"http://gcr.io:5000"},
			warning: noContainer,
		},
	}
}

// The registry containers decide which mirrors of KSail a new node gets. The running node comes
// from an older KSail, so it has addresses without the name of the cluster, or no mirrors.
func TestAddedDockerNodeOnlyGetsMirrorsThatExist(t *testing.T) {
	t.Parallel()

	cases := mirrorCases()
	maps.Copy(cases, brokenMirrorCases())

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var patches []talosconfigmanager.Patch
			if test.project != nil {
				patches = append(patches, talosconfigmanager.Patch{
					Path: "mirrors", Scope: talosconfigmanager.PatchScopeCluster,
					Content: fmt.Appendf(nil,
						`machine: {registries: {mirrors: {"%s": {endpoints: [%s]}}}}`,
						test.host, strings.Join(test.project, ", ")),
				})
			}

			configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(patches)
			require.NoError(t, err)

			provisioner, output := syncWithRunning(t, "mirrored", configs, configs)

			for _, role := range []string{
				talosprovisioner.RoleWorker, talosprovisioner.RoleControlPlane,
			} {
				assert.NotContains(t, registriesOf(t, provisioner, role).RegistryMirrors,
					"registry.example.com-5000")

				var got []string
				if mirror := registriesOf(t, provisioner, role).RegistryMirrors[test.host]; mirror != nil {
					got = mirror.MirrorEndpoints
				}

				assert.Equal(t, test.want, got)
			}

			if test.warning == "" {
				assert.NotContains(t, output, "The registry mirror for "+test.host)
			} else {
				assert.Contains(t, output, fmt.Sprintf(test.warning, test.host))
			}
		})
	}
}

// An own address on one role does not take the mirror of KSail away from the other.
func TestAddedDockerNodeKeepsTheMirrorThatTheOtherRoleReplaces(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{
		{Path: "own", Scope: talosconfigmanager.PatchScopeControlPlane, Content: []byte(
			`machine: {registries: {mirrors: {ghcr.io: {endpoints: ["https://own.example.com"]}}}}`,
		)},
	})
	require.NoError(t, err)

	provisioner, _ := syncWithRunning(t, "mirrored", configs, configs)

	for role, want := range map[string]string{
		talosprovisioner.RoleControlPlane: "https://own.example.com",
		talosprovisioner.RoleWorker:       "http://mirrored-ghcr.io:5000",
	} {
		mirror := registriesOf(t, provisioner, role).RegistryMirrors["ghcr.io"]
		require.NotNil(t, mirror)
		assert.Equal(t, []string{want}, mirror.MirrorEndpoints)
	}
}

type dockerMirrorPlanCase struct {
	name                string
	running             []string
	project             []string
	projectSkipFallback bool
	wantRecreate        bool
}

const dockerMirrorPlanVersion = "v1.15.0"

func dockerMirrorPlanCases() []dockerMirrorPlanCase {
	const (
		remote   = "https://mirror.example.com"
		injected = "http://mirrored-quay.io:5000"
	)

	return []dockerMirrorPlanCase{
		{name: "add a mirror", project: []string{remote}, wantRecreate: true},
		{name: "add a Docker mirror", project: []string{"http://quay.io:5000"}, wantRecreate: true},
		{name: "remove a project mirror", running: []string{remote}, wantRecreate: true},
		{
			name: "change a mirror endpoint", running: []string{remote},
			project: []string{"https://other.example.com"}, wantRecreate: true,
		},
		{
			name:    "remove a project endpoint beside an injected mirror",
			running: []string{injected, remote}, wantRecreate: true,
		},
		{
			name:                "change the fallback policy",
			running:             []string{remote},
			project:             []string{remote},
			projectSkipFallback: true,
			wantRecreate:        true,
		},
		{name: "keep an injected mirror", running: []string{injected}},
		{name: "keep a local registry", running: []string{"http://mirrored-local-registry:5000"}},
		{
			name:    "recognize the generated mirror address",
			running: []string{injected}, project: []string{"http://quay.io:5000"},
		},
		{name: "keep a project mirror", running: []string{remote}, project: []string{remote}},
	}
}

func TestDockerMirrorChangesInUpdatePlan(t *testing.T) {
	t.Parallel()

	const clusterName = "mirrored"

	for _, testCase := range dockerMirrorPlanCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			running := dockerMirrorPlanConfig(t, clusterName, testCase.running, false)
			project := dockerMirrorPlanConfig(
				t,
				clusterName,
				testCase.project,
				testCase.projectSkipFallback,
			)
			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1}

			assertDockerMirrorUpdatePlan(
				t,
				clusterName,
				spec,
				project,
				running,
				testCase.wantRecreate,
			)
		})
	}
}

type createdDockerMirrorPlanCase struct {
	host, endpoint string
	flags          bool
	addHost        bool
	mixedRuntime   bool
	wantRecreate   bool
}

func TestDockerMirrorChangesInUpdatePlanForCreatedMirrors(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "mirrored"
		publicHost  = "quay.io"
		localHost   = "localhost:5050"
		remote      = "https://mirror.example.com"
	)

	for name, test := range map[string]createdDockerMirrorPlanCase{
		"keep a rewritten public mirror": {
			host: publicHost, endpoint: remote, flags: true,
		},
		"keep a rewritten local registry": {
			host: localHost, endpoint: "http://" + localHost,
		},
		"add a host alongside a rewritten mirror": {
			host: publicHost, endpoint: remote, addHost: true, wantRecreate: true,
		},
		"remove a direct endpoint from a mixed runtime": {
			host: publicHost, endpoint: remote, mixedRuntime: true, wantRecreate: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			checkCreatedDockerMirrorPlan(t, clusterName, localHost, test)
		})
	}
}

func checkCreatedDockerMirrorPlan(
	t *testing.T,
	clusterName, localHost string,
	test createdDockerMirrorPlanCase,
) {
	t.Helper()

	patch := dockerMirrorPlanPatch(test.host, test.endpoint, test.flags)
	running := dockerMirrorPlanConfigsWithPatches(t, clusterName, []talosconfigmanager.Patch{patch})

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1}
	if test.host == localHost {
		spec.LocalRegistry.Registry = localHost
	}

	applyCreatedDockerMirrorForPlan(t, clusterName, running, spec.LocalRegistry.Registry, test.host)

	if test.mixedRuntime {
		require.NoError(
			t,
			running.UpdateMirrorEndpoints(func(endpoints map[string][]string) {
				endpoints[test.host] = append(endpoints[test.host], "https://legacy.example.com")
			}),
		)
	}

	patches := []talosconfigmanager.Patch{patch}
	if test.addHost {
		patches = append(patches, dockerMirrorPlanPatch("ghcr.io", "https://ghcr.io", false))
	}

	project := dockerMirrorPlanConfigsWithPatches(t, clusterName, patches)
	assertDockerMirrorUpdatePlan(t, clusterName, spec, project, running, test.wantRecreate)
}

func dockerMirrorPlanPatch(host, endpoint string, flags bool) talosconfigmanager.Patch {
	return talosconfigmanager.Patch{
		Path:  host + ".yaml",
		Scope: talosconfigmanager.PatchScopeCluster,
		Content: fmt.Appendf(
			nil,
			`machine: {registries: {mirrors: {%q: {endpoints: [%q], skipFallback: %t, overridePath: %t}}}}`,
			host,
			endpoint,
			flags,
			flags,
		),
	}
}

func applyCreatedDockerMirrorForPlan(
	t *testing.T,
	clusterName string,
	running *talosconfigmanager.Configs,
	localRegistry, host string,
) {
	t.Helper()

	mirrors := registry.BuildTalosMirrorRegistries([]registry.MirrorSpec{{Host: host}}, clusterName)
	if localRegistry != "" {
		entry := registry.BuildLocalRegistryEntry(clusterName, localRegistry)
		mirrors = []talosconfigmanager.MirrorRegistry{{
			Host: entry.Host, Endpoints: []string{entry.Endpoint},
		}}
	}

	require.NoError(t, running.ApplyMirrorRegistries(mirrors))
	runtimeMirror := running.ControlPlane().RegistryMirrorConfigs()[host]
	require.NotNil(t, runtimeMirror)
	require.Len(t, runtimeMirror.Endpoints(), 1)
	assert.Equal(t, mirrors[0].Endpoints[0], runtimeMirror.Endpoints()[0].Endpoint())
	assert.False(t, runtimeMirror.Endpoints()[0].OverridePath())
	assert.False(t, runtimeMirror.SkipFallback())
}

func assertDockerMirrorUpdatePlan(
	t *testing.T,
	clusterName string,
	spec *v1alpha1.ClusterSpec,
	project, running *talosconfigmanager.Configs,
	wantRecreate bool,
) {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{{
			Names:  []string{"/" + clusterName + "-control-plane-1"},
			Image:  "ghcr.io/siderolabs/talos:" + dockerMirrorPlanVersion,
			Labels: map[string]string{"talos.type": "controlplane"},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					clusterName: {IPAddress: "192.0.2.1"},
				},
			},
		}}, nil,
	)
	provisioner := talosprovisioner.NewProvisioner(project, nil).
		WithDockerClient(client).
		WithNodeConfigFetcherForTest(func(context.Context, string) (talosconfig.Provider, error) {
			return running.ControlPlane(), nil
		})

	diff, err := provisioner.DiffConfig(t.Context(), clusterName, spec, spec.DeepCopy())
	require.NoError(t, err)

	plan, err := provisioner.Update(t.Context(), clusterName, spec, spec.DeepCopy(),
		clusterupdate.UpdateOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, diff.RecreateRequired, plan.RecreateRequired)

	if wantRecreate {
		require.Len(t, plan.RecreateRequired, 1)
		assert.Equal(t, "machine.registries.mirrors", plan.RecreateRequired[0].Field)
		assert.Contains(t, plan.RecreateRequired[0].Reason, "Recreate")

		_, err = provisioner.Update(t.Context(), clusterName, spec, spec.DeepCopy(),
			clusterupdate.UpdateOptions{})
		require.ErrorIs(t, err, clustererr.ErrRecreationRequired)
	} else {
		assert.Zero(t, plan.TotalChanges(), "unexpected changes: %+v", plan)
	}
}

func dockerMirrorPlanConfig(
	t *testing.T,
	clusterName string,
	endpoints []string,
	skipFallback bool,
) *talosconfigmanager.Configs {
	t.Helper()

	var patches []talosconfigmanager.Patch
	if len(endpoints) > 0 {
		patches = append(patches, talosconfigmanager.Patch{
			Path:  "mirrors.yaml",
			Scope: talosconfigmanager.PatchScopeCluster,
			Content: fmt.Appendf(nil,
				`machine: {registries: {mirrors: {quay.io: {endpoints: [%s], skipFallback: %t}}}}`,
				strings.Join(endpoints, ", "), skipFallback),
		})
	}

	return dockerMirrorPlanConfigsWithPatches(t, clusterName, patches)
}

func dockerMirrorPlanConfigsWithPatches(
	t *testing.T, clusterName string, patches []talosconfigmanager.Patch,
) *talosconfigmanager.Configs {
	t.Helper()

	contract, err := talosconfigmanager.ParseVersionContract(dockerMirrorPlanVersion)
	require.NoError(t, err)

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"",
		contract,
		patches,
	)
	require.NoError(t, err)

	configs, err = configs.WithName(clusterName)
	require.NoError(t, err)

	return configs
}

// syncWithRunning reads the running cluster the way update does before it adds a worker, and
// returns the provisioner with the configs that new nodes get, and the output. The
// registry container for docker.io is stopped.
func syncWithRunning(
	t *testing.T, clusterName string, project, running *talosconfigmanager.Configs,
) (*talosprovisioner.Provisioner, string) {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{
			{
				Names:  []string{"/mirrored-control-plane-1"},
				Labels: map[string]string{"talos.type": "controlplane"},
				NetworkSettings: &container.NetworkSettingsSummary{
					Networks: map[string]*network.EndpointSettings{
						clusterName: {IPAddress: "192.0.2.1"},
					},
				},
			},
		}, nil,
	).Once()
	client.EXPECT().ContainerList(mock.Anything, container.ListOptions{
		All: true, Filters: filters.NewArgs(filters.Arg("label", docker.RegistryLabelKey)),
	}).Return(
		registryContainers(clusterName), nil,
	).Once()

	var output bytes.Buffer

	provisioner := talosprovisioner.NewProvisioner(project, nil).
		WithDockerClient(client).
		WithLogWriter(&output).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running.ControlPlane(), nil
			},
		).
		WithAPIEndpointReachabilityCheckForTest(
			func(context.Context, string, time.Duration) error { return nil },
		)

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field: "cluster.workers", Category: clusterupdate.ChangeCategoryInPlace,
	})

	require.NoError(t, provisioner.SyncSecretsFromClusterForTest(
		t.Context(),
		clusterName,
		&v1alpha1.ClusterSpec{
			ControlPlanes: 1,
		},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		diff,
	))

	return provisioner, output.String()
}

func registryContainers(clusterName string) []container.Summary {
	return []container.Summary{
		registryContainer(clusterName, "ghcr.io", container.StateRunning),
		registryContainer(clusterName, "docker.io", container.StateExited),
		registryContainer("other", "gcr.io", container.StateRunning),
		registryContainer(clusterName, "registry.example.com-5000", container.StateRunning),
		{
			Names: []string{"/" + clusterName + "-registry.k8s.io"},
			State: container.StateRunning,
		},
		{
			Names: []string{"/" + clusterName + "-2-registry.k8s.io"},
			State: container.StateRunning,
		},
	}
}

func registryContainer(clusterName, host, state string) container.Summary {
	name := clusterName + "-" + host

	return container.Summary{
		Names: []string{"/" + name}, State: state,
		Labels: map[string]string{
			docker.RegistryLabelKey:        name,
			docker.RegistryClusterLabelKey: clusterName,
		},
	}
}

func registriesOf(
	t *testing.T, provisioner *talosprovisioner.Provisioner, role string,
) v1alpha1talos.RegistriesConfig {
	t.Helper()

	config := provisioner.ConfigForRoleForTest(role)
	require.NotNil(t, config)

	//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
	return config.RawV1Alpha1().MachineConfig.MachineRegistries
}
