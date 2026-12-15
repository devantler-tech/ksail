package helmutil_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/helmutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestNewBase(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	repo := &helm.RepositoryEntry{Name: "test-repo", URL: "https://example.com/charts"}
	spec := &helm.ChartSpec{ReleaseName: "test", ChartName: "test-repo/test", Namespace: "default"}

	base := helmutil.NewBase("test", client, 5*time.Minute, repo, spec)

	assert.NotNil(t, base)
}

func TestBaseInstallSuccess(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(nil, nil)
	client.EXPECT().
		AddRepository(mock.Anything, mock.Anything, mock.Anything).
		Return(nil)
	client.EXPECT().
		InstallOrUpgradeChart(mock.Anything, mock.Anything).
		Return(nil, nil)

	mutated, err := base.InstallWithResult(context.Background())

	require.NoError(t, err)
	assert.True(t, mutated)
}

func TestBaseWithLocalChartSkipsRepository(t *testing.T) {
	t.Parallel()

	const (
		routesKey  = "env.HCLOUD_NETWORK_ROUTES_ENABLED.value"
		routesOn   = `"true"`
		routesOff  = `"false"`
		imageKey   = "image.pullPolicy"
		imageValue = `"IfNotPresent"`
	)

	existing := map[string]string{routesKey: routesOn, imageKey: imageValue}
	cases := []struct {
		name      string
		overrides map[string]string
		want      map[string]string
	}{
		{
			name: "empty overrides",
			want: existing,
		},
		{
			name:      "add an override",
			overrides: map[string]string{"replicaCount": "2"},
			want: map[string]string{
				routesKey:      routesOn,
				imageKey:       imageValue,
				"replicaCount": "2",
			},
		},
		{
			name:      "replace an existing value",
			overrides: map[string]string{routesKey: routesOff},
			want:      map[string]string{routesKey: routesOff, imageKey: imageValue},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			assertLocalChartValues(t, existing, testCase.overrides, testCase.want)
		})
	}
}

func assertLocalChartValues(t *testing.T, existing, overrides, want map[string]string) {
	t.Helper()

	const localChart = "/fixture/vendor.tgz"

	client := helm.NewMockInterface(t)
	repo := &helm.RepositoryEntry{Name: "test-repo", URL: "https://example.com/charts"}
	original := helm.ChartSpec{
		ReleaseName: "test-release",
		Namespace:   "test-namespace",
		ChartName:   "test-repo/test",
		RepoURL:     repo.URL,
		SetJSONVals: existing,
	}
	spec := original
	spec.SetJSONVals = maps.Clone(original.SetJSONVals)
	base := helmutil.NewBase("test", client, 2*time.Minute, repo, &spec)

	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, spec.ReleaseName, spec.Namespace).
		Return(nil, nil)
	client.EXPECT().
		InstallOrUpgradeChart(mock.Anything, mock.MatchedBy(func(chart *helm.ChartSpec) bool {
			return chart.ChartName == localChart && chart.RepoURL == "" &&
				maps.Equal(chart.SetJSONVals, want)
		})).
		Return(nil, nil)

	require.NoError(t, base.WithLocalChart(localChart, overrides).Install(t.Context()))
	require.Equal(t, original, spec)
}

func TestBaseInstallProceedsWhenNoReleaseSecrets(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(nil, helm.ErrNoReleaseStorage)
	client.EXPECT().
		AddRepository(mock.Anything, mock.Anything, mock.Anything).
		Return(nil)
	client.EXPECT().
		InstallOrUpgradeChart(mock.Anything, mock.Anything).
		Return(nil, nil)

	err := base.Install(context.Background())

	require.NoError(t, err)
}

func TestBaseInstallSkipsWhenFluxManaged(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(map[string]string{
			"name":                             "test-release",
			"owner":                            "helm",
			"helm.toolkit.fluxcd.io/name":      "my-helmrelease",
			"helm.toolkit.fluxcd.io/namespace": "flux-system",
		}, nil)

	// AddRepository and InstallOrUpgradeChart should NOT be called.
	mutated, err := base.InstallWithResult(context.Background())

	require.NoError(t, err)
	assert.False(t, mutated)
}

func TestBaseInstallSkipsWhenArgoCDManaged(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(map[string]string{
			"name":                          "test-release",
			"owner":                         "helm",
			"argocd.argoproj.io/managed-by": "argocd",
		}, nil)

	err := base.Install(context.Background())

	require.NoError(t, err)
}

func TestBaseInstallProceedsWhenNotManaged(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(map[string]string{
			"name":    "test-release",
			"owner":   "helm",
			"version": "1",
		}, nil)
	client.EXPECT().
		AddRepository(mock.Anything, mock.Anything, mock.Anything).
		Return(nil)
	client.EXPECT().
		InstallOrUpgradeChart(mock.Anything, mock.Anything).
		Return(nil, nil)

	err := base.Install(context.Background())

	require.NoError(t, err)
}

func TestBaseInstallOwnershipCheckError(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(nil, assert.AnError)

	err := base.Install(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "check release ownership for test")
}

func TestBaseInstallRepoError(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(nil, nil)
	client.EXPECT().
		AddRepository(mock.Anything, mock.Anything, mock.Anything).
		Return(assert.AnError)

	err := base.Install(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to add test-repo repository")
}

func TestBaseInstallChartError(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "test-release", "test-namespace").
		Return(nil, nil)
	client.EXPECT().
		AddRepository(mock.Anything, mock.Anything, mock.Anything).
		Return(nil)
	client.EXPECT().
		InstallOrUpgradeChart(mock.Anything, mock.Anything).
		Return(nil, assert.AnError)

	err := base.Install(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "installing test chart")
}

func TestBaseUninstallSuccess(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		UninstallRelease(mock.Anything, "test-release", "test-namespace").
		Return(nil)

	err := base.Uninstall(context.Background())

	require.NoError(t, err)
}

func TestBaseUninstallError(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		UninstallRelease(mock.Anything, "test-release", "test-namespace").
		Return(assert.AnError)

	err := base.Uninstall(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to uninstall test release")
}

func TestBaseImagesSuccess(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	manifest := "spec:\n  containers:\n    - image: nginx:1.25\n    - image: redis:7.0\n"
	client.EXPECT().
		TemplateChart(mock.Anything, mock.Anything).
		Return(manifest, nil)

	images, err := base.Images(context.Background())

	require.NoError(t, err)
	assert.Contains(t, images, "docker.io/library/nginx:1.25")
	assert.Contains(t, images, "docker.io/library/redis:7.0")
}

func TestBaseImagesTemplateError(t *testing.T) {
	t.Parallel()

	base, client := newBaseWithDefaults(t)
	client.EXPECT().
		TemplateChart(mock.Anything, mock.Anything).
		Return("", assert.AnError)

	images, err := base.Images(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "template chart")
	assert.Nil(t, images)
}

func TestImagesFromChartSuccess(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	spec := &helm.ChartSpec{ChartName: "test-repo/test", Namespace: "default"}
	manifest := "spec:\n  containers:\n    - image: ghcr.io/fluxcd/source-controller:v1.5.0\n"
	client.EXPECT().
		TemplateChart(mock.Anything, spec).
		Return(manifest, nil)

	images, err := helmutil.ImagesFromChart(context.Background(), client, spec)

	require.NoError(t, err)
	assert.Equal(t, []string{"ghcr.io/fluxcd/source-controller:v1.5.0"}, images)
}

func TestImagesFromChartTemplateError(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	spec := &helm.ChartSpec{ChartName: "test-repo/test", Namespace: "default"}
	client.EXPECT().
		TemplateChart(mock.Anything, spec).
		Return("", assert.AnError)

	images, err := helmutil.ImagesFromChart(context.Background(), client, spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "template chart test-repo/test")
	assert.Nil(t, images)
}

func newBaseWithDefaults(t *testing.T) (*helmutil.Base, *helm.MockInterface) {
	t.Helper()

	client := helm.NewMockInterface(t)
	repo := &helm.RepositoryEntry{Name: "test-repo", URL: "https://example.com/charts"}
	spec := &helm.ChartSpec{
		ReleaseName: "test-release",
		ChartName:   "test-repo/test",
		Namespace:   "test-namespace",
	}

	base := helmutil.NewBase("test", client, 2*time.Minute, repo, spec)

	return base, client
}
