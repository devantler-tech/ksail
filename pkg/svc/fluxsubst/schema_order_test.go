package fluxsubst_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/fluxsubst"
	"github.com/stretchr/testify/require"
	"github.com/yannh/kubeconform/pkg/cache"
)

// TestPlaceholderTypingAsksInTheOrderOfValidation gives both places a schema with another
// type, so the placeholder shows which one was used.
func TestPlaceholderTypingAsksInTheOrderOfValidation(t *testing.T) {
	t.Parallel()

	const (
		registry = "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/master-standalone/"
		catalog  = "https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/"
		number   = `{"properties":{"spec":{"properties":{"size":{"type":"integer"}}}}}`
		text     = `{"properties":{"spec":{"properties":{"size":{"type":"string"}}}}}`
	)

	for name, test := range map[string]struct {
		apiVersion, kind      string
		inRegistry, inCatalog string
		wantSize              string
	}{
		"an extension uses the catalog": {
			"gateway.networking.k8s.io/v1beta1", "ReferenceGrant",
			"referencegrant-gateway-v1beta1.json",
			"gateway.networking.k8s.io/referencegrant_v1beta1.json",
			"0",
		},
		"a type of Kubernetes uses the registry": {
			"networking.k8s.io/v1", "NetworkPolicy",
			"networkpolicy-networking-v1.json",
			"networking.k8s.io/networkpolicy_v1.json",
			"placeholder",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()
			store := cache.NewOnDiskCache(directory)
			require.NoError(t, store.Set(registry+test.inRegistry, []byte(text)))
			require.NoError(t, store.Set(catalog+test.inCatalog, []byte(number)))

			manifest := "apiVersion: " + test.apiVersion + "\nkind: " + test.kind + "\nspec:\n  size: "
			got := fluxsubst.ExpandFluxSubstitutionsWithOptions(
				[]byte(manifest+"${SIZE}\n"), fluxsubst.SchemaOptions{CacheDirectory: directory},
			)
			require.YAMLEq(t, manifest+test.wantSize+"\n", string(got))
		})
	}
}
