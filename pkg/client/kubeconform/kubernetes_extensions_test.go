package kubeconform_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

const (
	referenceGrant = "apiVersion: gateway.networking.k8s.io/v1beta1\n" +
		"kind: ReferenceGrant\nmetadata: {name: demo}\n"
	networkPolicy = "apiVersion: networking.k8s.io/v1\n" +
		"kind: NetworkPolicy\nmetadata: {name: demo}\n"
	needsSpec = `{"required": ["spec"]}`
)

// newSchemaSources starts a registry and a catalog that have no schemas.
func newSchemaSources(t *testing.T) (*schemaCatalog, *schemaCatalog, *kubeconform.Client) {
	t.Helper()

	catalog, client := newSchemaCatalog(t)
	registry, registryClient := newSchemaCatalog(t)
	client.SetRegistryBaseURL(registryClient.CatalogBaseURL())

	return registry, catalog, client
}

func requireRequests(t *testing.T, source *schemaCatalog, want int32, name string) {
	t.Helper()
	require.Equal(t, want, source.requests.Load(), "requests to the "+name)
}

// goOffline makes both places refuse every further request.
func goOffline(sources ...*schemaCatalog) {
	for _, source := range sources {
		source.answer(http.StatusTooManyRequests, "")
	}
}

func TestExtensionSchemaComesFromTheCatalogAndIsSaved(t *testing.T) {
	t.Parallel()

	for name, ignore := range map[string]bool{"required": false, "optional": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry, catalog, client := newSchemaSources(t)
			catalog.answer(http.StatusOK, needsSpec)

			opts := ignoreMissing(t.TempDir())
			opts.IgnoreMissingSchemas = ignore

			for range 2 {
				err := client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts)
				require.ErrorContains(t, err, "spec")
				require.NoError(t, client.ValidateBytes(
					t.Context(), "a.yaml", []byte(referenceGrant+"spec: {}\n"), opts,
				))

				goOffline(registry, catalog)
			}

			requireRequests(t, registry, 0, "registry")
			requireRequests(t, catalog, 1, "catalog")
		})
	}
}

func TestExtensionWithoutAnySchemaIsNotRequestedAgain(t *testing.T) {
	t.Parallel()

	registry, catalog, client := newSchemaSources(t)
	opts := ignoreMissing(t.TempDir())

	for range 2 {
		require.NoError(t,
			client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts))
		goOffline(registry, catalog)
	}

	requireRequests(t, registry, 1, "registry")
	requireRequests(t, catalog, 1, "catalog")

	// Whoever needs every schema still asks, and still fails.
	registry.answer(http.StatusNotFound, "")
	catalog.answer(http.StatusNotFound, "")

	opts.IgnoreMissingSchemas = false

	require.ErrorContains(t,
		client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts),
		"could not find schema for ReferenceGrant")
	requireRequests(t, registry, 2, "registry")
	requireRequests(t, catalog, 2, "catalog")
}

// TestUnknownKubernetesGroupIsCheckedAgainstTheRegistry covers a group that is newer than
// this KSail version. Its type must be checked, now and from the cache.
func TestUnknownKubernetesGroupIsCheckedAgainstTheRegistry(t *testing.T) {
	t.Parallel()

	registry, catalog, client := newSchemaSources(t)
	registry.answer(http.StatusOK, needsSpec)

	directory := t.TempDir()
	manifest := []byte("apiVersion: brandnew.k8s.io/v1\nkind: Thing\nmetadata: {name: demo}\n")

	for range 2 {
		require.ErrorContains(t, client.ValidateBytes(
			t.Context(), "a.yaml", manifest, ignoreMissing(directory),
		), "spec")
	}

	requireRequests(t, registry, 1, "registry")
	requireRequests(t, catalog, 2, "catalog")
	require.Empty(t, missingRecords(t, directory))
}

func TestKubernetesOwnTypesAreNeverRememberedAsMissing(t *testing.T) {
	t.Parallel()

	registry, _, client := newSchemaSources(t)
	directory := t.TempDir()
	opts := ignoreMissing(directory)

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(networkPolicy), opts))
	require.Empty(t, missingRecords(t, directory))

	registry.answer(http.StatusOK, needsSpec)

	require.ErrorContains(t,
		client.ValidateBytes(t.Context(), "a.yaml", []byte(networkPolicy), opts), "spec")
	requireRequests(t, registry, 2, "registry")
}

func TestFailedRequestForAnExtensionIsNotRemembered(t *testing.T) {
	t.Parallel()

	for name, statuses := range map[string][2]int{
		"catalog refuses":  {http.StatusTooManyRequests, http.StatusNotFound},
		"catalog fails":    {http.StatusServiceUnavailable, http.StatusOK},
		"registry refuses": {http.StatusNotFound, http.StatusTooManyRequests},
		"registry fails":   {http.StatusNotFound, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry, catalog, client := newSchemaSources(t)
			catalog.answer(statuses[0], "")
			registry.answer(statuses[1], needsSpec)

			directory := t.TempDir()

			require.ErrorContains(t, client.ValidateBytes(
				t.Context(), "a.yaml", []byte(referenceGrant), ignoreMissing(directory),
			), "downloading schema")
			require.Empty(t, missingRecords(t, directory))
		})
	}
}

// TestUnreadableExtensionSchemaFailsAndIsNotRemembered covers an answer that is no schema,
// from either place. It does not prove that there is no schema.
func TestUnreadableExtensionSchemaFailsAndIsNotRemembered(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"catalog", "registry"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry, catalog, client := newSchemaSources(t)
			map[string]*schemaCatalog{"catalog": catalog, "registry": registry}[name].
				answer(http.StatusOK, "<html></html>")

			directory := t.TempDir()

			require.ErrorContains(t, client.ValidateBytes(
				t.Context(), "a.yaml", []byte(referenceGrant), ignoreMissing(directory),
			), "schema could not be loaded")
			require.Empty(t, missingRecords(t, directory))
		})
	}
}

// TestSavedExtensionSchemaWinsOverARecord covers a schema that another run saved after the
// record was written.
func TestSavedExtensionSchemaWinsOverARecord(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"catalog", "registry"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry, catalog, client := newSchemaSources(t)
			opts := ignoreMissing(t.TempDir())

			require.NoError(t,
				client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts))
			map[string]*schemaCatalog{"catalog": catalog, "registry": registry}[name].
				answer(http.StatusOK, needsSpec)

			required := *opts
			required.IgnoreMissingSchemas = false
			require.Error(t,
				client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), &required))
			require.ErrorContains(t,
				client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts), "spec")
		})
	}
}

// TestStrictExtensionRecordsStandAlone matters because the registry keeps strict and
// ordinary schemas in different folders.
func TestStrictExtensionRecordsStandAlone(t *testing.T) {
	t.Parallel()

	registry, _, client := newSchemaSources(t)
	opts := ignoreMissing(t.TempDir())

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts))
	registry.answer(http.StatusOK, needsSpec)

	opts.Strict = false

	require.ErrorContains(t,
		client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts), "spec")
}

// TestKubernetesGroups fails when a client-go update adds or removes a group, so that
// somebody looks at which groups are always asked for in the registry.
func TestKubernetesGroups(t *testing.T) {
	t.Parallel()

	dotted := slices.DeleteFunc(kubeconform.KubernetesGroups(), func(group string) bool {
		return !strings.Contains(group, ".")
	})
	slices.Sort(dotted)

	require.Equal(t, []string{
		"admissionregistration.k8s.io",
		"apiregistration.k8s.io",
		"authentication.k8s.io",
		"authorization.k8s.io",
		"certificates.k8s.io",
		"coordination.k8s.io",
		"discovery.k8s.io",
		"events.k8s.io",
		"flowcontrol.apiserver.k8s.io",
		"internal.apiserver.k8s.io",
		"networking.k8s.io",
		"node.k8s.io",
		"rbac.authorization.k8s.io",
		"resource.k8s.io",
		"scheduling.k8s.io",
		"storage.k8s.io",
		"storagemigration.k8s.io",
	}, slices.Compact(dotted))
}

func TestIsKubernetesExtensionVersion(t *testing.T) {
	t.Parallel()

	for apiVersion, want := range map[string]bool{
		"":                              false,
		"v1":                            false,
		"apps/v1":                       false,
		"networking.k8s.io/v1":          false,
		"apiregistration.k8s.io/v1":     false,
		"cluster.x-k8s.io/v1beta1":      false,
		"example.com/v1":                false,
		"gateway.networking.k8s.io/v1":  true,
		"snapshot.storage.k8s.io/v1":    true,
		"apiextensions.k8s.io/v1":       true,
		"apiextensions.k8s.io":          false,
		"notnetworking.k8s.io/v1alpha1": true,
	} {
		require.Equal(t, want, kubeconform.IsKubernetesExtensionVersion(apiVersion), apiVersion)
	}
}

//nolint:paralleltest // The refresh target comes from environment variables.
func TestSchemaRefreshForgetsExtensionsWithoutASchema(t *testing.T) {
	seedSchemaCache(t, nil)

	registry, catalog, client := newSchemaSources(t)
	directory := kubeconform.DefaultSchemaCacheDir()
	opts := ignoreMissing("")

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts))
	require.Len(t, missingRecords(t, directory), 1)

	refresh, err := kubeconform.NewSchemaRefresh()
	require.NoError(t, err)
	t.Cleanup(func() { _ = refresh.Close() })
	require.Empty(t, missingRecords(t, directory))

	// A schema that was published since then now applies.
	catalog.answer(http.StatusOK, needsSpec)
	require.ErrorContains(t,
		client.ValidateBytes(t.Context(), "a.yaml", []byte(referenceGrant), opts), "spec")
	requireRequests(t, registry, 1, "registry")
	requireRequests(t, catalog, 2, "catalog")
}
