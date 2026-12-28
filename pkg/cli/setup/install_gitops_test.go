package setup_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/stretchr/testify/assert"
)

//nolint:funlen // Table-driven test with comprehensive test cases.
func TestBuildArgoCDEnsureOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		clusterCfg         *v1alpha1.Cluster
		clusterName        string
		registryHost       string
		wantTargetRevision string
	}{
		{
			name: "local registry with default tag",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{},
					},
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
					},
				},
			},
			clusterName:        "test-cluster",
			wantTargetRevision: "dev",
		},
		{
			name: "local registry with custom workload tag",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{},
					},
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
						Tag:             "latest",
					},
				},
			},
			clusterName:        "test-cluster",
			wantTargetRevision: "latest",
		},
		{
			name: "external registry with default tag",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "ghcr.io/example/repo",
						},
					},
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
					},
				},
			},
			clusterName:        "test-cluster",
			wantTargetRevision: "dev",
		},
		{
			name: "external registry with registry-embedded tag",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "ghcr.io/example/repo:custom",
						},
					},
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
					},
				},
			},
			clusterName:        "test-cluster",
			wantTargetRevision: "custom",
		},
		{
			name: "workload tag takes priority over registry-embedded tag",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "ghcr.io/example/repo:custom",
						},
					},
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
						Tag:             "v1.0",
					},
				},
			},
			clusterName:        "test-cluster",
			wantTargetRevision: "v1.0",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			opts := setup.BuildArgoCDEnsureOptions(
				testCase.clusterCfg,
				testCase.clusterName,
				testCase.registryHost,
			)

			assert.Equal(t, testCase.wantTargetRevision, opts.TargetRevision)
			assert.Equal(t, "ksail", opts.ApplicationName)
			assert.Equal(t, ".", opts.SourcePath)
		})
	}
}

func TestBuildArgoCDEnsureOptions_UsesConfiguredClusterTokenEnvVar(t *testing.T) {
	t.Setenv("GHCR_PULL_TOKEN", "pull-token")

	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				LocalRegistry: v1alpha1.LocalRegistry{
					Registry: "user:push-token@ghcr.io/example/repo",
					//nolint:gosec // G101: this is an environment variable name, not a credential.
					Credentials: v1alpha1.RegistryCredentials{
						ClusterTokenEnvVar: "GHCR_PULL_TOKEN",
					},
				},
			},
		},
	}

	opts := setup.BuildArgoCDEnsureOptions(clusterCfg, "test-cluster", "")

	assert.Equal(t, "user", opts.Username)
	assert.Equal(t, "pull-token", opts.Password)
	assert.True(t, opts.PullOnlyCredentials)
}

func TestBuildArgoCDEnsureOptions_MarksCommonPullTokenWhenCLIOverrideDiffers(t *testing.T) {
	t.Setenv("KSAIL_TEST_REGISTRY_TOKEN", "pull-token")
	t.Setenv("KSAIL_TEST_REGISTRY_CLI_TOKEN", "push-token")

	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				LocalRegistry: v1alpha1.LocalRegistry{
					Registry: "user@registry.example.com/example/repo",
					//nolint:gosec // G101: these are environment variable names, not credentials.
					Credentials: v1alpha1.RegistryCredentials{
						TokenEnvVar:    "KSAIL_TEST_REGISTRY_TOKEN",
						CLITokenEnvVar: "KSAIL_TEST_REGISTRY_CLI_TOKEN",
					},
				},
			},
		},
	}

	opts := setup.BuildArgoCDEnsureOptions(clusterCfg, "test-cluster", "")

	assert.Equal(t, "pull-token", opts.Password)
	assert.True(t, opts.PullOnlyCredentials)
}

func TestBuildArgoCDEnsureOptions_IgnoresAmbientPullTokenForPublicRegistry(t *testing.T) {
	t.Setenv("GHCR_PULL_TOKEN", "ambient-pull-token")

	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				LocalRegistry: v1alpha1.LocalRegistry{
					Registry: "ghcr.io/example/public-repo",
				},
			},
		},
	}

	opts := setup.BuildArgoCDEnsureOptions(clusterCfg, "test-cluster", "")

	assert.Empty(t, opts.Username)
	assert.Empty(t, opts.Password)
	assert.False(t, opts.PullOnlyCredentials)
}

func TestBuildArgoCDEnsureOptionsExternalRegistryPort(t *testing.T) {
	t.Parallel()

	const host = "registry.example.com"

	for _, endpoint := range []struct {
		registry string
		wantHost string
	}{
		{host, host},
		{host + ":443", host},
		{host + ":5000", host + ":5000"},
	} {
		t.Run(endpoint.registry, func(t *testing.T) {
			t.Parallel()

			config := v1alpha1.NewCluster()
			config.Spec.Cluster.LocalRegistry.Registry = endpoint.registry + "/org/repo:staging"

			options := setup.BuildArgoCDEnsureOptions(config, "test-cluster", "")
			assert.Equal(t, "oci://"+endpoint.wantHost+"/org/repo", options.RepositoryURL)
			assert.Equal(t, "staging", options.TargetRevision)
		})
	}
}
