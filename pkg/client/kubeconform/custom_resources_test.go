package kubeconform_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
)

func TestIsCustomResourceVersion(t *testing.T) {
	t.Parallel()

	for apiVersion, want := range map[string]bool{
		"v1":                              false,
		"apps/v1":                         false,
		"rbac.authorization.k8s.io/v1":    false,
		"flowcontrol.apiserver.k8s.io/v1": false,
		"gateway.networking.k8s.io/v1":    false,
		"":                                false,
		"kustomize.toolkit.fluxcd.io/v1":  true,
		"cluster.x-k8s.io/v1beta1":        true,
		"networking.example.com/v1":       true,
	} {
		if got := kubeconform.IsCustomResourceVersion(apiVersion); got != want {
			t.Errorf("IsCustomResourceVersion(%q) = %v; want %v", apiVersion, got, want)
		}
	}
}

// TestValidateBytesListKeepsEveryResource checks that a list mixing both kinds of
// resources sends each item to its own registry and still reports a bad item.
//
//nolint:paralleltest // seedSchemaCache mutates cache environment variables with t.Setenv.
func TestValidateBytesListKeepsEveryResource(t *testing.T) {
	seedSchemaCache(t, map[string]string{
		"https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/" +
			"master-standalone-strict/namespace-v1.json": `{"required": ["metadata"]}`,
		"https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/" +
			"master-standalone-strict/widgetthing-example-v1.json": `{"not": {}}`,
		"https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/" +
			"example.com/widgetthing_v1.json": `{"required": ["spec"]}`,
	})

	const list = `apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: Namespace
    metadata: {name: demo}
  - apiVersion: example.com/v1
    kind: WidgetThing
    metadata: {name: widget}
`

	client := kubeconform.NewClient()
	opts := &kubeconform.ValidationOptions{Strict: true}

	err := client.ValidateBytes(
		context.Background(),
		"list.yaml",
		[]byte(list+"    spec: {}\n"),
		opts,
	)
	if err != nil {
		t.Fatalf("valid list failed: %v", err)
	}

	err = client.ValidateBytes(context.Background(), "list.yaml", []byte(list), opts)
	if err == nil {
		t.Fatal("a list with an invalid custom resource passed")
	}
}
