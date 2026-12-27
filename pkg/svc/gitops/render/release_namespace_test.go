package render_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/render"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// expandChart renders helmRelease with a chart whose template output is manifest.
func expandChart(t *testing.T, helmRelease, manifest string) []render.Document {
	t.Helper()

	result, err := render.Expand(
		context.Background(),
		joinDocs(helmRelease),
		render.Options{Resolver: fakeResolver{
			render: func(_ *helmv2.HelmRelease, _ render.SourceIndex) (string, error) {
				return manifest, nil
			},
		}},
	)
	require.NoError(t, err)
	assert.Empty(t, result.Degradations)

	return result.Documents
}

// declaredNamespace is the metadata.namespace in the document's own YAML, and
// whether the document declares one.
func declaredNamespace(t *testing.T, document render.Document) (any, bool) {
	t.Helper()

	var object map[string]any

	require.NoError(t, yaml.Unmarshal(document.Bytes, &object))

	metadata, ok := object["metadata"].(map[string]any)
	require.True(t, ok, "%s has no metadata", document.Kind)

	namespace, declared := metadata["namespace"]

	return namespace, declared
}

// A chart that leaves out metadata.namespace is installed into the release's
// namespace, so its rendered objects carry that namespace.
func TestExpandGivesChartObjectsTheReleaseNamespace(t *testing.T) {
	t.Parallel()

	for _, object := range []struct{ apiVersion, kind string }{
		{"v1", "ConfigMap"},
		{"v1", "PersistentVolumeClaim"},
		{"v1", "Secret"},
		{"v1", "Service"},
		{"v1", "ServiceAccount"},
		{"apps/v1", "DaemonSet"},
		{"apps/v1", "Deployment"},
		{"apps/v1", "StatefulSet"},
		{"autoscaling/v2", "HorizontalPodAutoscaler"},
		{"batch/v1", "CronJob"},
		{"batch/v1", "Job"},
		{"networking.k8s.io/v1", "Ingress"},
		{"networking.k8s.io/v1", "NetworkPolicy"},
		{"policy/v1", "PodDisruptionBudget"},
		{"rbac.authorization.k8s.io/v1", "Role"},
		{"rbac.authorization.k8s.io/v1", "RoleBinding"},
	} {
		documents := expandChart(t, helmReleaseYAML,
			"apiVersion: "+object.apiVersion+"\nkind: "+object.kind+"\nmetadata:\n  name: web\n")
		require.Len(t, documents, 1)

		namespace, _ := declaredNamespace(t, documents[0])
		assert.Equal(t, "flux-system", namespace, object.kind)
		assert.Equal(t, "flux-system", documents[0].Namespace, object.kind)
	}
}

// The release namespace is the HelmRelease's targetNamespace when it sets one.
func TestExpandGivesChartObjectsTheTargetNamespace(t *testing.T) {
	t.Parallel()

	documents := expandChart(t, helmReleaseYAML+"\n  targetNamespace: apps",
		"apiVersion: v1\nkind: Service\nmetadata:\n  name: web\n")
	require.Len(t, documents, 1)

	namespace, _ := declaredNamespace(t, documents[0])
	assert.Equal(t, "apps", namespace)
}

// A namespace that reads as a number stays a string, as the API server requires.
func TestExpandQuotesTheReleaseNamespace(t *testing.T) {
	t.Parallel()

	documents := expandChart(t, helmReleaseYAML+"\n  targetNamespace: \"2027\"",
		"apiVersion: v1\nkind: Service\nmetadata:\n  name: web\n")
	require.Len(t, documents, 1)

	namespace, _ := declaredNamespace(t, documents[0])
	assert.Equal(t, "2027", namespace)
}

// A chart object keeps the namespace it declares, and keeps its bytes.
func TestExpandKeepsTheNamespaceAChartDeclares(t *testing.T) {
	t.Parallel()

	manifest := "apiVersion: v1\nkind: Service\nmetadata:\n  name: web\n  namespace: other\n"
	documents := expandChart(t, helmReleaseYAML, manifest)
	require.Len(t, documents, 1)
	assert.Equal(t, "other", documents[0].Namespace)
	assert.YAMLEq(t, manifest, string(documents[0].Bytes))
}

// Kinds without a namespace, and custom kinds whose scope nothing in the render
// tells, never get one.
func TestExpandAddsNoNamespaceToOtherKinds(t *testing.T) {
	t.Parallel()

	for _, object := range []struct{ apiVersion, kind string }{
		{"v1", "Namespace"},
		{"v1", "PersistentVolume"},
		{"rbac.authorization.k8s.io/v1", "ClusterRole"},
		{"rbac.authorization.k8s.io/v1", "ClusterRoleBinding"},
		{"apiextensions.k8s.io/v1", "CustomResourceDefinition"},
		{"admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration"},
		{"networking.k8s.io/v1", "IngressClass"},
		{"example.com/v1", "Widget"},
		// A custom kind that shares its name with a built-in one.
		{"example.com/v1", "Service"},
	} {
		documents := expandChart(t, helmReleaseYAML,
			"apiVersion: "+object.apiVersion+"\nkind: "+object.kind+"\nmetadata:\n  name: web\n")
		require.Len(t, documents, 1)

		_, declared := declaredNamespace(t, documents[0])
		assert.False(t, declared, "%s %s", object.apiVersion, object.kind)
		assert.Empty(t, documents[0].Namespace, "%s %s", object.apiVersion, object.kind)
	}
}

// An object in the stream itself is not the release's, so it stays as it is.
func TestExpandLeavesStreamObjectsWithoutANamespace(t *testing.T) {
	t.Parallel()

	documents := expandChart(t,
		helmReleaseYAML+"\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web", "")
	require.Len(t, documents, 1)
	assert.Empty(t, documents[0].Namespace)

	_, declared := declaredNamespace(t, documents[0])
	assert.False(t, declared)
}

// Setting the namespace changes nothing else in the object.
func TestExpandKeepsTheRestOfTheObject(t *testing.T) {
	t.Parallel()

	const data = "\ndata:\n  port: \"8080\"\n  script: |\n    #!/bin/sh\n    echo hi\n"

	documents := expandChart(
		t,
		helmReleaseYAML,
		"# Source: app/templates/config.yaml\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web"+data,
	)
	require.Len(t, documents, 1)
	assert.YAMLEq(t,
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n  namespace: flux-system"+data,
		string(documents[0].Bytes))
}

// A chart that writes an empty namespace leaves it to Helm as well.
func TestExpandFillsAnEmptyNamespace(t *testing.T) {
	t.Parallel()

	for _, empty := range []string{"namespace:", "namespace: null", `namespace: ""`} {
		documents := expandChart(t, helmReleaseYAML,
			"apiVersion: v1\nkind: Service\nmetadata:\n  "+empty+"\n  name: web\n")
		require.Len(t, documents, 1)

		namespace, _ := declaredNamespace(t, documents[0])
		assert.Equal(t, "flux-system", namespace, empty)
	}
}
