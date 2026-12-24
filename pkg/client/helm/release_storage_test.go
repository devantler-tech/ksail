package helm_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/fake"
)

func newReleaseMetadataClient(t *testing.T, objects ...runtime.Object) metadata.Interface {
	t.Helper()

	scheme := fake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))

	return fake.NewSimpleMetadataClient(scheme, objects...)
}

func TestFetchReleaseStorageMetadataSelectsLatestIncarnation(t *testing.T) {
	t.Parallel()

	clientset := newReleaseMetadataClient(t,
		&metav1.PartialObjectMetadata{
			APIVersion: "v1", Kind: "Secret",
			Name: "sh.helm.release.v1.controller.v1", Namespace: "kube-system",
			UID:    types.UID("old-uid"),
			Labels: map[string]string{"name": "controller", "owner": "helm", "version": "1"},
		},
		&metav1.PartialObjectMetadata{
			APIVersion: "v1", Kind: "Secret",
			Name: "sh.helm.release.v1.controller.v2", Namespace: "kube-system",
			UID:    types.UID("current-uid"),
			Labels: map[string]string{"name": "controller", "owner": "helm", "version": "2"},
		},
	)

	stored, err := helm.FetchReleaseStorageMetadata(
		context.Background(), clientset, "secret", "kube-system", "name=controller,owner=helm",
	)

	require.NoError(t, err)
	assert.Equal(t, "current-uid", stored.Identity)
	assert.Equal(t, "2", stored.Labels["version"])
	assert.ElementsMatch(t, []string{"old-uid", "current-uid"}, stored.HistoryIdentities)
}

func TestFetchReleaseStorageMetadataReportsMissingRelease(t *testing.T) {
	t.Parallel()

	_, err := helm.FetchReleaseStorageMetadata(
		context.Background(), newReleaseMetadataClient(t), "secret", "kube-system",
		"name=missing,owner=helm",
	)

	require.ErrorIs(t, err, helm.ErrNoReleaseStorage)
}

func TestFetchReleaseStorageMetadataNormalizesDriver(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		driver string
		want   string
	}{
		"configmap mixed case and whitespace":     {driver: " ConfigMap ", want: "configmap-uid"},
		"secret plural mixed case and whitespace": {driver: " SECRETS ", want: "secret-uid"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientset := newReleaseMetadataClient(t,
				&metav1.PartialObjectMetadata{
					APIVersion: "v1", Kind: "Secret",
					Name: "sh.helm.release.v1.controller.v1", Namespace: "kube-system",
					UID: types.UID("secret-uid"),
					Labels: map[string]string{
						"name": "controller", "owner": "helm", "version": "1",
					},
				},
				&metav1.PartialObjectMetadata{
					APIVersion: "v1", Kind: "ConfigMap",
					Name: "sh.helm.release.v1.controller.v1", Namespace: "kube-system",
					UID: types.UID("configmap-uid"),
					Labels: map[string]string{
						"name": "controller", "owner": "helm", "version": "1",
					},
				},
			)

			stored, err := helm.FetchReleaseStorageMetadata(
				context.Background(),
				clientset,
				test.driver,
				"kube-system",
				"name=controller,owner=helm",
			)

			require.NoError(t, err)
			assert.Equal(t, test.want, stored.Identity)
		})
	}
}

func TestFetchReleaseStorageMetadataExcludesKeepHistoryReplacement(t *testing.T) {
	t.Parallel()

	clientset := newReleaseMetadataClient(t,
		&metav1.PartialObjectMetadata{
			APIVersion: "v1", Kind: "Secret",
			Name: "sh.helm.release.v1.controller.v1", Namespace: "kube-system",
			UID: types.UID("persisted-owned-uid"),
			Labels: map[string]string{
				"name": "controller", "owner": "helm", "version": "1", "status": "superseded",
			},
		},
		&metav1.PartialObjectMetadata{
			APIVersion: "v1", Kind: "Secret",
			Name: "sh.helm.release.v1.controller.v2", Namespace: "kube-system",
			UID: types.UID("uninstalled-uid"),
			Labels: map[string]string{
				"name": "controller", "owner": "helm", "version": "2", "status": "superseded",
			},
		},
		&metav1.PartialObjectMetadata{
			APIVersion: "v1", Kind: "Secret",
			Name: "sh.helm.release.v1.controller.v3", Namespace: "kube-system",
			UID: types.UID("replacement-uid"),
			Labels: map[string]string{
				"name": "controller", "owner": "helm", "version": "3", "status": "deployed",
			},
		},
	)

	stored, err := helm.FetchReleaseStorageMetadata(
		context.Background(), clientset, "secret", "kube-system", "name=controller,owner=helm",
	)

	require.NoError(t, err)
	assert.ElementsMatch(
		t,
		[]string{"persisted-owned-uid", "uninstalled-uid", "replacement-uid"},
		stored.HistoryIdentities,
	)
}

func TestFetchReleaseStorageMetadataRejectsUnsupportedDriver(t *testing.T) {
	t.Parallel()

	_, err := helm.FetchReleaseStorageMetadata(
		context.Background(), newReleaseMetadataClient(t), "sql", "kube-system",
		"name=controller,owner=helm",
	)

	require.ErrorContains(t, err, "cannot provide a Kubernetes release identity")
}
