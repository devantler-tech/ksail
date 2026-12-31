// Package fluxinstaller_test provides unit tests for the flux installer package.
//
//nolint:err113,funlen // Tests use dynamic errors for mock behaviors and table-driven tests are naturally long
package fluxinstaller_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	fluxinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/flux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestBuildDockerConfigJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		registry       string
		username       string
		password       string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:     "basic credentials",
			registry: "ghcr.io",
			username: "user",
			password: "pass",
			wantContains: []string{
				`"auths"`,
				`"ghcr.io"`,
				`"username":"user"`,
				`"password":"pass"`,
				`"auth"`,
			},
		},
		{
			name:     "custom registry",
			registry: "registry.example.com:5000",
			username: "admin",
			password: "secret123",
			wantContains: []string{
				`"registry.example.com:5000"`,
				`"username":"admin"`,
				`"password":"secret123"`,
			},
		},
		{
			name:     "special characters in password",
			registry: "docker.io",
			username: "user@example.com",
			password: "p@ss:w0rd!",
			wantContains: []string{
				`"username":"user@example.com"`,
				`"password":"p@ss:w0rd!"`,
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			data, err := fluxinstaller.BuildDockerConfigJSON(
				testCase.registry,
				testCase.username,
				testCase.password,
			)
			require.NoError(t, err)
			require.NotEmpty(t, data)

			jsonStr := string(data)
			for _, want := range testCase.wantContains {
				assert.Contains(t, jsonStr, want)
			}

			for _, notWant := range testCase.wantNotContain {
				assert.NotContains(t, jsonStr, notWant)
			}
		})
	}
}

func TestBuildExternalRegistryURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		localRegistry  v1alpha1.LocalRegistry
		wantURL        string
		wantSecret     string
		wantTagContain string
	}{
		{
			name: "external registry without credentials",
			localRegistry: v1alpha1.LocalRegistry{
				Registry: "ghcr.io/example/repo",
			},
			wantURL:    "oci://ghcr.io/example/repo",
			wantSecret: "",
		},
		{
			name: "external registry with credentials",
			localRegistry: v1alpha1.LocalRegistry{
				Registry: "user:pass@ghcr.io/example/repo",
			},
			wantURL:    "oci://ghcr.io/example/repo",
			wantSecret: fluxinstaller.ExternalRegistrySecretName,
		},
		{
			name: "external registry with tag",
			localRegistry: v1alpha1.LocalRegistry{
				Registry: "user:pass@ghcr.io/example/repo:v1.0.0",
			},
			wantURL:        "oci://ghcr.io/example/repo",
			wantSecret:     fluxinstaller.ExternalRegistrySecretName,
			wantTagContain: "v1.0.0",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			url, secret, tag := fluxinstaller.BuildExternalRegistryURL(testCase.localRegistry)
			assert.Equal(t, testCase.wantURL, url)
			assert.Equal(t, testCase.wantSecret, secret)

			if testCase.wantTagContain != "" {
				assert.Equal(t, testCase.wantTagContain, tag)
			}
		})
	}
}

func TestBuildLocalRegistryURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		localRegistry v1alpha1.LocalRegistry
		clusterCfg    *v1alpha1.Cluster
		clusterName   string
		wantContains  []string
	}{
		{
			name:          "default local registry enabled",
			localRegistry: v1alpha1.LocalRegistry{},
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "k8s",
					},
				},
			},
			clusterName: "test-cluster",
			wantContains: []string{
				"oci://",
			},
		},
		{
			name:          "custom source directory",
			localRegistry: v1alpha1.LocalRegistry{},
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "manifests/kubernetes",
					},
				},
			},
			clusterName: "my-cluster",
			wantContains: []string{
				"oci://",
				"manifests-kubernetes",
			},
		},
		{
			name:          "empty source directory uses default",
			localRegistry: v1alpha1.LocalRegistry{},
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Workload: v1alpha1.WorkloadSpec{
						SourceDirectory: "",
					},
				},
			},
			clusterName:  "cluster",
			wantContains: []string{"oci://"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			url := fluxinstaller.BuildLocalRegistryURL(
				testCase.localRegistry,
				testCase.clusterCfg,
				testCase.clusterName,
				"", // no registryHostOverride
			)
			for _, want := range testCase.wantContains {
				assert.Contains(t, url, want)
			}
		})
	}
}

func TestBuildInstance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		clusterCfg  *v1alpha1.Cluster
		clusterName string
		wantName    string
		wantRef     string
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
			clusterName: "test-cluster",
			wantName:    "flux",
			wantRef:     "dev",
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
			clusterName: "test-cluster",
			wantName:    "flux",
			wantRef:     "latest",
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
			clusterName: "test-cluster",
			wantName:    "flux",
			wantRef:     "dev",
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
			clusterName: "test-cluster",
			wantName:    "flux",
			wantRef:     "custom",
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
			clusterName: "test-cluster",
			wantName:    "flux",
			wantRef:     "v1.0",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			instance, err := fluxinstaller.BuildInstance(
				testCase.clusterCfg,
				testCase.clusterName,
				"", // no registryHostOverride
			)
			require.NoError(t, err)
			require.NotNil(t, instance)

			// Verify TypeMeta is set (required for proper API server communication)
			assert.Equal(t, "fluxcd.controlplane.io/v1", instance.APIVersion)
			assert.Equal(t, "FluxInstance", instance.Kind)

			assert.Equal(t, testCase.wantName, instance.GetName())
			assert.Equal(t, "flux-system", instance.GetNamespace())
			assert.NotNil(t, instance.Spec.Sync)
			assert.Equal(t, "OCIRepository", instance.Spec.Sync.Kind)
			assert.NotEmpty(t, instance.Spec.Sync.URL)
			assert.Equal(t, testCase.wantRef, instance.Spec.Sync.Ref)
		})
	}
}

func TestBuildInstanceAddsFluxVerifyKustomizePatch(t *testing.T) {
	t.Parallel()

	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				LocalRegistry: v1alpha1.LocalRegistry{
					Registry: "ghcr.io/example/repo",
				},
			},
			Workload: v1alpha1.WorkloadSpec{
				SourceDirectory: "k8s",
				Flux: v1alpha1.FluxConfig{
					Verify: v1alpha1.FluxVerifySpec{
						Provider: providerCosign,
						MatchOIDCIdentity: []v1alpha1.FluxVerifyOIDCIdentity{
							{Issuer: "issuer", Subject: "subject"},
						},
					},
				},
			},
		},
	}

	instance, err := fluxinstaller.BuildInstance(clusterCfg, "test-cluster", "")
	require.NoError(t, err)

	encoded, err := json.Marshal(instance)
	require.NoError(t, err)

	var manifest struct {
		Spec struct {
			Kustomize *struct {
				Patches []struct {
					Target struct {
						Kind string `json:"kind"`
						Name string `json:"name"`
					} `json:"target"`
					Patch string `json:"patch"`
				} `json:"patches"`
			} `json:"kustomize"`
			Sync map[string]json.RawMessage `json:"sync"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(encoded, &manifest))
	require.NotNil(t, manifest.Spec.Kustomize)
	assert.NotContains(t, manifest.Spec.Sync, "kustomize")
	require.Len(t, manifest.Spec.Kustomize.Patches, 1)

	patch := manifest.Spec.Kustomize.Patches[0]
	assert.Equal(t, "OCIRepository", patch.Target.Kind)
	assert.Equal(t, "flux-system", patch.Target.Name)
	assert.Contains(t, patch.Patch, "path: /spec/verify")
	assert.Contains(t, patch.Patch, "provider: cosign")
	assert.Contains(t, patch.Patch, "issuer: issuer")
	assert.Contains(t, patch.Patch, "subject: subject")
}

func TestBuildRegistrySecret(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		clusterCfg *v1alpha1.Cluster
		wantName   string
	}{
		{
			name: "external registry with credentials",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "user:pass@ghcr.io/example/repo",
						},
					},
				},
			},
			wantName: fluxinstaller.ExternalRegistrySecretName,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			secret, err := fluxinstaller.BuildRegistrySecret(testCase.clusterCfg)
			require.NoError(t, err)
			require.NotNil(t, secret)

			assert.Equal(t, testCase.wantName, secret.Name)
			assert.Equal(t, "flux-system", secret.Namespace)
			assert.Contains(t, secret.Labels, "app.kubernetes.io/managed-by")
			assert.Equal(t, "ksail", secret.Labels["app.kubernetes.io/managed-by"])
			assert.NotEmpty(t, secret.Data[".dockerconfigjson"])
		})
	}
}

func TestBuildRegistrySecret_UsesConfiguredClusterTokenEnvVar(t *testing.T) {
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

	secret, err := fluxinstaller.BuildRegistrySecret(clusterCfg)
	require.NoError(t, err)

	var dockerConfig struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	require.NoError(t, json.Unmarshal(secret.Data[".dockerconfigjson"], &dockerConfig))

	auth := dockerConfig.Auths["ghcr.io"]
	assert.Equal(t, "user", auth.Username)
	assert.Equal(t, "pull-token", auth.Password)
	assert.Equal(
		t,
		"pull",
		secret.Annotations["ksail.io/credential-purpose"],
	)
}

func TestBuildRegistrySecret_MarksCommonPullTokenWhenCLIOverrideDiffers(t *testing.T) {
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

	secret, err := fluxinstaller.BuildRegistrySecret(clusterCfg)
	require.NoError(t, err)

	assert.Equal(t, "pull", secret.Annotations["ksail.io/credential-purpose"])
}

func TestIsTransientAPIError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{
			name:      "nil error",
			err:       nil,
			wantRetry: false,
		},
		{
			name:      "generic error",
			err:       errors.New("some error"),
			wantRetry: false,
		},
		{
			name:      "service unavailable",
			err:       apierrors.NewServiceUnavailable("service unavailable"),
			wantRetry: true,
		},
		{
			name:      "timeout error",
			err:       apierrors.NewTimeoutError("timeout", 1),
			wantRetry: true,
		},
		{
			name:      "too many requests",
			err:       apierrors.NewTooManyRequestsError("too many requests"),
			wantRetry: true,
		},
		{
			name: "conflict error",
			err: apierrors.NewConflict(
				schema.GroupResource{Group: "", Resource: "pods"},
				"test",
				errors.New("conflict"),
			),
			wantRetry: true,
		},
		{
			name:      "server could not find resource",
			err:       errors.New("the server could not find the requested resource"),
			wantRetry: true,
		},
		{
			name:      "no matches for kind",
			err:       errors.New("no matches for kind \"FluxInstance\" in version"),
			wantRetry: true,
		},
		{
			name:      "connection refused",
			err:       errors.New("connection refused"),
			wantRetry: true,
		},
		{
			name:      "connection reset",
			err:       errors.New("connection reset by peer"),
			wantRetry: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := fluxinstaller.IsTransientAPIError(testCase.err)
			assert.Equal(t, testCase.wantRetry, result)
		})
	}
}

func TestNormalizeFluxPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		kustomizationFile string
		expected          string
	}{
		{
			name:              "windows backslash path normalized",
			kustomizationFile: "clusters\\local",
			expected:          "./clusters/local",
		},
		{
			name:              "windows drive-letter coerced to root",
			kustomizationFile: "C:\\clusters\\local",
			expected:          "./",
		},
		{
			name:              "unix relative path with colon is allowed",
			kustomizationFile: "a:b/clusters",
			expected:          "./a:b/clusters",
		},
		{
			name:              "empty returns root",
			kustomizationFile: "",
			expected:          "./",
		},
		{
			name:              "dot returns root",
			kustomizationFile: ".",
			expected:          "./",
		},
		{
			name:              "dot-slash returns root",
			kustomizationFile: "./",
			expected:          "./",
		},
		{
			name:              "absolute path coerced to root",
			kustomizationFile: "/clusters/local",
			expected:          "./",
		},
		{
			name:              "parent traversal coerced to root",
			kustomizationFile: "../escape",
			expected:          "./",
		},
		{
			name:              "double-dot coerced to root",
			kustomizationFile: "..",
			expected:          "./",
		},
		{
			name:              "whitespace-only treated as root",
			kustomizationFile: "   ",
			expected:          "./",
		},
		{
			name:              "path with surrounding whitespace trimmed",
			kustomizationFile: "  clusters/local  ",
			expected:          "./clusters/local",
		},
		{
			name:              "subdirectory path",
			kustomizationFile: "clusters/local",
			expected:          "./clusters/local",
		},
		{
			name:              "nested path",
			kustomizationFile: "clusters/prod",
			expected:          "./clusters/prod",
		},
		{
			name:              "path with trailing slash is cleaned",
			kustomizationFile: "clusters/local/",
			expected:          "./clusters/local",
		},
		{
			name:              "path with dot prefix is preserved",
			kustomizationFile: "./clusters/local",
			expected:          "./clusters/local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := fluxinstaller.NormalizeFluxPath(tt.kustomizationFile)
			assert.Equal(t, tt.expected, path)
		})
	}
}

func TestPollUntilReady_Success(t *testing.T) {
	t.Parallel()

	callCount := 0
	checkFn := func() (bool, error) {
		callCount++
		if callCount >= 2 {
			return true, nil
		}

		return false, nil
	}

	err := fluxinstaller.PollUntilReady(
		context.Background(),
		5*time.Second,
		10*time.Millisecond,
		"test resource",
		checkFn,
	)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, callCount, 2)
}

func TestPollUntilReady_Timeout(t *testing.T) {
	t.Parallel()

	checkFn := func() (bool, error) {
		// Never ready, no error (simulate transient not-ready state)
		return false, nil
	}

	err := fluxinstaller.PollUntilReady(
		context.Background(),
		50*time.Millisecond,
		10*time.Millisecond,
		"test resource",
		checkFn,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.Contains(t, err.Error(), "test resource")
}

func TestPollUntilReady_ContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	checkFn := func() (bool, error) {
		return false, nil
	}

	err := fluxinstaller.PollUntilReady(
		ctx,
		5*time.Second,
		10*time.Millisecond,
		"test resource",
		checkFn,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
}

func TestPollUntilReady_ImmediateSuccess(t *testing.T) {
	t.Parallel()

	callCount := 0
	checkFn := func() (bool, error) {
		callCount++

		return true, nil
	}

	err := fluxinstaller.PollUntilReady(
		context.Background(),
		5*time.Second,
		10*time.Millisecond,
		"test resource",
		checkFn,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, callCount)
}

func TestBuildLocalRegistryURL_CustomPort(t *testing.T) {
	t.Parallel()

	localRegistry := v1alpha1.LocalRegistry{
		Registry: "localhost:8080",
	}

	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Workload: v1alpha1.WorkloadSpec{
				SourceDirectory: "k8s",
			},
		},
	}

	url := fluxinstaller.BuildLocalRegistryURL(localRegistry, clusterCfg, "test", "")

	// Should use the resolved host:port from the local registry ref
	assert.Contains(t, url, "oci://")
}

// mockFluxClient is a mock implementation of client.Client for testing.
type mockFluxClient struct {
	getFunc    func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
	listFunc   func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	createFunc func(ctx context.Context, obj client.Object, opts ...client.CreateOption) error
	updateFunc func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error
	deleteFunc func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
	patchFunc  func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error
}

func (m *mockFluxClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if m.getFunc != nil {
		return m.getFunc(ctx, key, obj, opts...)
	}

	return nil
}

func (m *mockFluxClient) List(
	ctx context.Context,
	list client.ObjectList,
	opts ...client.ListOption,
) error {
	if m.listFunc != nil {
		return m.listFunc(ctx, list, opts...)
	}

	return nil
}

func (m *mockFluxClient) Create(
	ctx context.Context,
	obj client.Object,
	opts ...client.CreateOption,
) error {
	if m.createFunc != nil {
		return m.createFunc(ctx, obj, opts...)
	}

	return nil
}

func (m *mockFluxClient) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	if m.updateFunc != nil {
		return m.updateFunc(ctx, obj, opts...)
	}

	return nil
}

func (m *mockFluxClient) Delete(
	ctx context.Context,
	obj client.Object,
	opts ...client.DeleteOption,
) error {
	if m.deleteFunc != nil {
		return m.deleteFunc(ctx, obj, opts...)
	}

	return nil
}

func (m *mockFluxClient) Patch(
	ctx context.Context,
	obj client.Object,
	patch client.Patch,
	opts ...client.PatchOption,
) error {
	if m.patchFunc != nil {
		return m.patchFunc(ctx, obj, patch, opts...)
	}

	return nil
}

func (m *mockFluxClient) DeleteAllOf(
	_ context.Context,
	_ client.Object,
	_ ...client.DeleteAllOfOption,
) error {
	return nil
}

func (m *mockFluxClient) Status() client.SubResourceWriter {
	return nil
}

func (m *mockFluxClient) SubResource(string) client.SubResourceClient {
	return nil
}

func (m *mockFluxClient) Scheme() *runtime.Scheme {
	return nil
}

func (m *mockFluxClient) RESTMapper() meta.RESTMapper {
	return nil
}

func (m *mockFluxClient) GroupVersionKindFor(_ runtime.Object) (schema.GroupVersionKind, error) {
	return schema.GroupVersionKind{}, nil
}

func (m *mockFluxClient) IsObjectNamespaced(_ runtime.Object) (bool, error) {
	return false, nil
}

func (m *mockFluxClient) Apply(
	_ context.Context,
	_ runtime.ApplyConfiguration,
	_ ...client.ApplyOption,
) error {
	return nil
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestWaitForFluxInstanceReady_Success(t *testing.T) {
	// Removed t.Parallel() to avoid test pollution with global mock
	mockClient := &mockFluxClient{
		getFunc: func(
			_ context.Context,
			_ client.ObjectKey,
			obj client.Object,
			_ ...client.GetOption,
		) error {
			instance, ok := obj.(*fluxinstaller.FluxInstance)
			require.True(t, ok, "expected FluxInstance type")

			instance.Status.Conditions = []metav1.Condition{
				{
					Type:   "Ready",
					Status: metav1.ConditionTrue,
				},
			}

			return nil
		},
	}

	// Mock the client factory
	restore := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return mockClient, nil
	})
	defer restore()

	ctx := context.Background()
	restConfig := &rest.Config{}

	err := fluxinstaller.WaitForFluxInstanceReady(ctx, restConfig)

	require.NoError(t, err)
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestWaitForFluxInstanceReady_ReadyFalse(t *testing.T) {
	// Removed t.Parallel() to avoid test pollution with global mock
	mockClient := &mockFluxClient{
		getFunc: func(
			_ context.Context,
			_ client.ObjectKey,
			obj client.Object,
			_ ...client.GetOption,
		) error {
			instance, ok := obj.(*fluxinstaller.FluxInstance)
			require.True(t, ok, "expected FluxInstance type")

			instance.Status.Conditions = []metav1.Condition{
				{
					Type:    "Ready",
					Status:  metav1.ConditionFalse,
					Reason:  "HealthCheckCanceled",
					Message: "New reconciliation triggered",
				},
			}

			return nil
		},
	}

	// Mock the client factory
	restore := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return mockClient, nil
	})
	defer restore()

	// Use a short timeout context for this test
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	restConfig := &rest.Config{}

	err := fluxinstaller.WaitForFluxInstanceReady(ctx, restConfig)

	// Ready=False is treated as transient, so we should get a timeout error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out waiting for resource to be ready")
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestGetCurrentFluxInstance(t *testing.T) {
	mockClient := &mockFluxClient{
		getFunc: func(
			_ context.Context,
			_ client.ObjectKey,
			obj client.Object,
			_ ...client.GetOption,
		) error {
			instance, ok := obj.(*fluxinstaller.FluxInstance)
			require.True(t, ok, "expected FluxInstance type")

			instance.Spec.Distribution.Version = "2.8.x"

			return nil
		},
	}

	restoreClient := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return mockClient, nil
	})
	defer restoreClient()

	restoreConfig := fluxinstaller.SetLoadRESTConfig(func(string, string) (*rest.Config, error) {
		return &rest.Config{}, nil
	})
	defer restoreConfig()

	instance, err := fluxinstaller.GetCurrentFluxInstance(context.Background(), "kubeconfig", "")

	require.NoError(t, err)
	require.NotNil(t, instance)
	assert.Equal(t, "2.8.x", instance.Spec.Distribution.Version)
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestGetCurrentFluxInstance_NotFound(t *testing.T) {
	mockClient := &mockFluxClient{
		getFunc: func(
			_ context.Context,
			_ client.ObjectKey,
			_ client.Object,
			_ ...client.GetOption,
		) error {
			return apierrors.NewNotFound(schema.GroupResource{}, "flux")
		},
	}

	restoreClient := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return mockClient, nil
	})
	defer restoreClient()

	restoreConfig := fluxinstaller.SetLoadRESTConfig(func(string, string) (*rest.Config, error) {
		return &rest.Config{}, nil
	})
	defer restoreConfig()

	instance, err := fluxinstaller.GetCurrentFluxInstance(context.Background(), "kubeconfig", "")

	require.NoError(t, err)
	assert.Nil(t, instance)
}

// TestGetCurrentFluxInstance_ForwardsContext verifies that the kube context is
// forwarded to the REST config builder, so drift detection queries the cluster
// pinned in spec.cluster.connection.context rather than the ambient
// current-context.
//
//nolint:paralleltest // Cannot run in parallel due to global mock
func TestGetCurrentFluxInstance_ForwardsContext(t *testing.T) {
	var gotContext string

	restoreConfig := fluxinstaller.SetLoadRESTConfig(func(_, context string) (*rest.Config, error) {
		gotContext = context

		return nil, errors.New("stub: stop before building client")
	})
	defer restoreConfig()

	_, err := fluxinstaller.GetCurrentFluxInstance(context.Background(), "kubeconfig", "admin@prod")

	require.Error(t, err)
	assert.Equal(t, "admin@prod", gotContext)
}

// TestGetCurrentSyncRef_ForwardsContext verifies that GetCurrentSyncRef threads
// the kube context through to the REST config builder.
//
//nolint:paralleltest // Cannot run in parallel due to global mock
func TestGetCurrentSyncRef_ForwardsContext(t *testing.T) {
	var gotContext string

	restoreConfig := fluxinstaller.SetLoadRESTConfig(func(_, context string) (*rest.Config, error) {
		gotContext = context

		return nil, errors.New("stub: stop before building client")
	})
	defer restoreConfig()

	_, err := fluxinstaller.GetCurrentSyncRef(context.Background(), "kubeconfig", "admin@prod")

	require.Error(t, err)
	assert.Equal(t, "admin@prod", gotContext)
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestWaitForFluxInstanceReady_NotFound(t *testing.T) {
	// Removed t.Parallel() to avoid test pollution with global mock
	callCount := 0
	mockClient := &mockFluxClient{
		getFunc: func(
			_ context.Context,
			_ client.ObjectKey,
			obj client.Object,
			_ ...client.GetOption,
		) error {
			callCount++
			if callCount < 2 {
				return apierrors.NewNotFound(schema.GroupResource{}, "flux")
			}

			instance, ok := obj.(*fluxinstaller.FluxInstance)
			require.True(t, ok, "expected FluxInstance type")

			instance.Status.Conditions = []metav1.Condition{
				{
					Type:   "Ready",
					Status: metav1.ConditionTrue,
				},
			}

			return nil
		},
	}

	// Mock the client factory
	restore := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return mockClient, nil
	})
	defer restore()

	ctx := context.Background()
	restConfig := &rest.Config{}

	err := fluxinstaller.WaitForFluxInstanceReady(ctx, restConfig)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, callCount, 2, "should have retried at least 2 times")
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestWaitForFluxInstanceReady_ClientCreationError(t *testing.T) {
	// Removed t.Parallel() to avoid test pollution with global mock
	callCount := 0
	// Mock the client factory to fail initially then succeed
	restore := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		callCount++
		if callCount < 2 {
			return nil, errors.New("client creation failed")
		}

		return &mockFluxClient{
			getFunc: func(
				_ context.Context,
				_ client.ObjectKey,
				obj client.Object,
				_ ...client.GetOption,
			) error {
				instance, ok := obj.(*fluxinstaller.FluxInstance)
				require.True(t, ok, "expected FluxInstance type")

				instance.Status.Conditions = []metav1.Condition{
					{
						Type:   "Ready",
						Status: metav1.ConditionTrue,
					},
				}

				return nil
			},
		}, nil
	})
	defer restore()

	ctx := context.Background()
	restConfig := &rest.Config{}

	err := fluxinstaller.WaitForFluxInstanceReady(ctx, restConfig)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, callCount, 2, "should have retried client creation at least 2 times")
}

//nolint:paralleltest // Cannot run in parallel due to global mock
func TestWaitForFluxReady_DiagnosticsIncludedOnTimeout(t *testing.T) {
	const wantDiagFragment = "source-controller: CrashLoopBackOff"

	// Mock flux resources client: always return Ready=False so the call times out.
	restoreFlux := fluxinstaller.SetNewFluxResourcesClient(func(*rest.Config) (any, error) {
		return &mockFluxClient{
			getFunc: func(
				_ context.Context,
				_ client.ObjectKey,
				obj client.Object,
				_ ...client.GetOption,
			) error {
				instance, ok := obj.(*fluxinstaller.FluxInstance)
				require.True(t, ok, "expected FluxInstance type")

				instance.Status.Conditions = []metav1.Condition{
					{
						Type:    "Ready",
						Status:  metav1.ConditionFalse,
						Reason:  "HealthCheckFailed",
						Message: "source-controller unhealthy",
					},
				}

				return nil
			},
		}, nil
	})
	defer restoreFlux()

	// Mock loadRESTConfig to return a dummy config without hitting the filesystem.
	restoreLoad := fluxinstaller.SetLoadRESTConfig(func(_, _ string) (*rest.Config, error) {
		return &rest.Config{}, nil
	})
	defer restoreLoad()

	// Mock diagnoseFluxPodFailures to return a canned diagnostic string.
	restoreDiag := fluxinstaller.SetDiagnoseFluxPodFailures(
		func(_ context.Context, _ *rest.Config) string {
			return "\nFailing pods in flux-system namespace:\n  " + wantDiagFragment
		},
	)
	defer restoreDiag()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	err := fluxinstaller.WaitForFluxReady(ctx, "", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed waiting for FluxInstance to be ready")
	assert.Contains(t, err.Error(), "source-controller")
	assert.Contains(t, err.Error(), "CrashLoopBackOff")
}
