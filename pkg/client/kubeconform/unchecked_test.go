package kubeconform_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const uncheckedManifests = `apiVersion: example.com/v1
kind: Widget
metadata:
  name: one
  namespace: shop
---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: two
  namespace: shop
---
apiVersion: example.com/v1
kind: Gadget
metadata:
  name: one
---
apiVersion: example.org/v1beta1
kind: Widget
metadata:
  name: one
---
apiVersion: example.org/v1beta1
kind: Chosen
metadata:
  name: one
`

// TestUncheckedNamesTypesWithoutASchema also covers the second run, which remembers the answers of
// the catalog instead of asking it again.
func TestUncheckedNamesTypesWithoutASchema(t *testing.T) {
	t.Parallel()

	catalog, client := newSchemaCatalog(t)
	cacheDirectory := t.TempDir()

	const want = "Not checked, because no schema was found (resources: 4, types: 3):\n" +
		"example.com/v1: Gadget (1), Widget (2)\n" +
		"example.org/v1beta1: Widget (1)"

	for _, run := range []string{"asked", "remembered"} {
		opts := ignoreMissing(cacheDirectory)
		opts.SkipKinds = []string{"Chosen"}
		opts.Unchecked = &kubeconform.UncheckedResources{}

		before := catalog.requests.Load()

		// The same resources in a base and in its overlay count once.
		for range 2 {
			err := client.ValidateBytes(
				context.Background(), "widgets.yaml", []byte(uncheckedManifests), opts,
			)
			require.NoError(t, err)
		}

		assert.Equal(t, want, opts.Unchecked.Summary(), run)

		if run == "remembered" {
			assert.Equal(
				t,
				before,
				catalog.requests.Load(),
				"the second run asked the catalog again",
			)
		}
	}
}

func TestUncheckedIsEmptyWhenEveryResourceHasASchema(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	writeSchemaFixture(t, directory+"/widgetthing_v1.json", currentWidgetSchema)

	opts := &kubeconform.ValidationOptions{
		SchemaLocations: []string{
			directory + "/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json",
		},
		SchemaLocationsOnly:  true,
		CacheDirectory:       t.TempDir(),
		IgnoreMissingSchemas: true,
		Unchecked:            &kubeconform.UncheckedResources{},
	}

	err := kubeconform.NewClient().ValidateBytes(
		context.Background(), "widget.yaml", []byte(widgetWithListener), opts,
	)
	require.NoError(t, err)
	assert.Empty(t, opts.Unchecked.Summary())
}
