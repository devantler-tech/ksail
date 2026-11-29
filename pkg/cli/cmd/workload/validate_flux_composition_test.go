package workload_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// releaseTeamLabelPolicy rejects a HelmRelease without a team label.
const releaseTeamLabelPolicy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team
spec:
  validationFailureAction: Enforce
  rules:
    - name: team-label
      match:
        any:
          - resources:
              kinds:
                - HelmRelease
      validate:
        message: "HelmReleases need a team label"
        pattern:
          metadata:
            labels:
              team: "?*"
`

// commonMetadataTree applies the podinfo base through a Flux Kustomization
// with extra under its spec, against the team-label policy.
func commonMetadataTree(t *testing.T, extra string) string {
	t.Helper()

	return writeTree(t, map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "apps.yaml"),
		"clusters/prod/policy.yaml":        releaseTeamLabelPolicy,
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "./apps/podinfo", extra,
		),
		"apps/podinfo/kustomization.yaml": kustomizationOf("helmrelease.yaml"),
		"apps/podinfo/helmrelease.yaml":   podinfoRelease,
	})
}

// kustomize-controller sets spec.commonMetadata on every applied object after
// the build, so a policy selecting on those labels sees them (devantler-tech/ksail#8561).
func TestValidateFluxBindingCommonMetadataIsApplied(t *testing.T) {
	t.Parallel()

	_, err := runBindingValidate(t, commonMetadataTree(t,
		"  commonMetadata:\n    labels:\n      team: platform\n"))
	require.NoError(t, err, "the label commonMetadata sets meets the policy")
}

// Negative control: without commonMetadata the same HelmRelease fails.
func TestValidateFluxBindingWithoutCommonMetadataFails(t *testing.T) {
	t.Parallel()

	_, err := runBindingValidate(t, commonMetadataTree(t, ""))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, `policy "require-team" rule "team-label" failed`)
}

// A spec field validation does not reproduce fails the binding by name instead
// of being approximated: kubeConfig applies to another cluster.
func TestValidateFluxBindingUnmodelledFieldIsNamed(t *testing.T) {
	t.Parallel()

	_, err := runBindingValidate(t, commonMetadataTree(t,
		"  kubeConfig:\n    secretRef:\n      name: remote\n"))
	require.ErrorIs(t, err, workload.ErrFluxFieldNotModelled)
	require.ErrorContains(t, err, "flux-system/apps sets spec.kubeConfig")
}

// nestedTree has a parent Flux Kustomization applying a folder that holds a
// child Kustomization with extra under its spec; the child applies a ConfigMap.
func nestedTree(t *testing.T, extra string) string {
	t.Helper()

	return writeTree(t, map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "tenants.yaml"),
		"clusters/prod/policy.yaml":        onlyFluxControllerPolicy,
		"clusters/prod/tenants.yaml": fluxKustomization(
			"tenants", "flux-system", "tenants", "",
		),
		"tenants/kustomization.yaml": kustomizationOf("tenant.yaml"),
		"tenants/tenant.yaml":        fluxKustomization("tenant", "tenant-a", "tenant", extra),
		"tenant/kustomization.yaml":  kustomizationOf("configmap.yaml"),
		"tenant/configmap.yaml":      configMap("tenant-settings"),
	})
}

// A child Kustomization rendered by a bound folder binds its own folder: with
// a serviceAccountName it applies as the tenant, so a platform-only rule
// rejects it.
func TestValidateFluxBindingNestedChildIsBound(t *testing.T) {
	t.Parallel()

	_, err := runBindingValidate(t, nestedTree(t, "  serviceAccountName: tenant-a\n"))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "ConfigMap/tenant-settings")
	require.ErrorContains(t, err, "applied by Flux Kustomization tenant-a/tenant")
	require.ErrorContains(t, err, "as system:serviceaccount:tenant-a:tenant-a")
}

// Negative control: without a serviceAccountName the child applies as Flux's
// own controller and the platform-only rule admits it.
func TestValidateFluxBindingNestedChildWithoutAccountIsPlatform(t *testing.T) {
	t.Parallel()

	_, err := runBindingValidate(t, nestedTree(t, ""))
	require.NoError(t, err)
}

// A ClusterPolicy in a folder Flux generates a kustomization for is part of
// what the cluster admits, so it applies to every other bound folder.
func TestValidateFluxBindingGeneratedPolicyIsShared(t *testing.T) {
	t.Parallel()

	root := writeTree(t, map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("policies.yaml", "tenant.yaml"),
		"clusters/prod/policies.yaml": fluxKustomization(
			"policies", "flux-system", "policies", "",
		),
		"clusters/prod/tenant.yaml": fluxKustomization("tenant", "tenant-a", "tenant",
			"  serviceAccountName: tenant-a\n"),
		"policies/policy.yaml":      onlyFluxControllerPolicy,
		"tenant/kustomization.yaml": kustomizationOf("configmap.yaml"),
		"tenant/configmap.yaml":     configMap("tenant-settings"),
	})

	_, err := runBindingValidate(t, root)
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, `policy "platform-only-configmaps"`)
	require.ErrorContains(t, err, "ConfigMap/tenant-settings")
}

// forbiddenNamespaceRule rejects anything in the "forbidden" namespace.
const forbiddenNamespaceRule = `rules:
  - name: no-forbidden-namespace
    expression: '!has(object.metadata.namespace) || object.metadata.namespace != "forbidden"'
    message: "nothing may run in the forbidden namespace"
    severity: error
`

// The composed output of a bound folder faces the same CEL checks as the
// folder's own output: a targetNamespace that breaks a rule fails validation.
func TestValidateFluxBindingComposedOutputFacesCELRules(t *testing.T) {
	t.Parallel()

	tree := func(extra string) string {
		return writeTree(t, map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
			"clusters/prod/apps.yaml": fluxKustomization(
				"apps",
				"flux-system",
				"apps",
				extra,
			),
			"apps/kustomization.yaml": kustomizationOf("configmap.yaml"),
			"apps/configmap.yaml":     configMap("app-settings"),
		})
	}

	validate := func(root string) error {
		_, err := runBindingValidate(t, root)
		if err != nil {
			return err
		}

		_, err = runValidate(t, root, "--kyverno-policies", "--skip-helm-render",
			"--rules", writeRulesFile(t, forbiddenNamespaceRule),
			"--schema-location-mode", "only", "--schema-location", t.TempDir())

		return err
	}

	err := validate(tree("  targetNamespace: forbidden\n"))
	require.ErrorContains(t, err, "no-forbidden-namespace")
	require.ErrorContains(t, err, "ConfigMap/forbidden/app-settings")

	require.NoError(
		t,
		validate(tree("  targetNamespace: allowed\n")),
		"the control namespace passes",
	)
}

// A base policy an overlay strengthens reaches the cluster only as the overlay
// composes it, so the raw base never stands in for the strengthened policy that
// every other bound folder faces.
func TestValidateFluxBindingOverlayPolicyReplacesItsBase(t *testing.T) {
	t.Parallel()

	tree := func(overlayAction string) string {
		return writeTree(t, map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("policies.yaml", "tenant.yaml"),
			"clusters/prod/policies.yaml": fluxKustomization(
				"policies", "flux-system", "policies/prod", "",
			),
			"clusters/prod/tenant.yaml": fluxKustomization("tenant", "tenant-a", "tenant",
				"  serviceAccountName: tenant-a\n"),
			"policies/base/kustomization.yaml": kustomizationOf("policy.yaml"),
			"policies/base/policy.yaml": strings.Replace(
				onlyFluxControllerPolicy, "Enforce", "Audit", 1,
			),
			"policies/prod/kustomization.yaml": kustomizationOf("../base") +
				"patches:\n  - target:\n      kind: ClusterPolicy\n" +
				"    patch: |-\n      - op: replace\n        path: /spec/validationFailureAction\n" +
				"        value: " + overlayAction + "\n",
			"tenant/kustomization.yaml": kustomizationOf("configmap.yaml"),
			"tenant/configmap.yaml":     configMap("tenant-settings"),
		})
	}

	_, err := runBindingValidate(t, tree("Enforce"))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, `policy "platform-only-configmaps"`)

	_, err = runBindingValidate(t, tree("Audit"))
	require.NoError(t, err, "control: the overlay keeps the base in Audit")
}

// An entry that renders its own Flux Kustomization with a patch that cannot be
// applied never settles: the failed render drops the binding, which the next
// round restores. The patch error is reported with the settling error rather
// than discarded, so the actionable cause stays visible.
func TestValidateFluxBindingUnsettledKeepsCompositionError(t *testing.T) {
	t.Parallel()

	tree := writeTree(t, map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "self.yaml"),
		"clusters/prod/policy.yaml":        releaseTeamLabelPolicy,
		"clusters/prod/self.yaml": fluxKustomization(
			"self", "flux-system", "./clusters/prod",
			"  patches:\n    - target:\n        kind: ConfigMap\n      patch: \"not: [valid\"\n",
		),
	})

	_, err := runBindingValidate(t, tree)
	require.ErrorIs(t, err, workload.ErrFluxBindingsDoNotSettle)
	require.ErrorContains(t, err, "apply Flux Kustomization flux-system/self")
	require.ErrorContains(t, err, "unable to parse SM or JSON patch")
}

// literalMetadataPolicy admits a kind only when the note annotation is the
// literal, unsubstituted token. The token is spelled out with a JMESPath join:
// the policy's own text is substituted like any other document.
func literalMetadataPolicy(kind string) string {
	return `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-literal-note
spec:
  validationFailureAction: Enforce
  rules:
    - name: literal-note
      match:
        any:
          - resources:
              kinds:
                - ` + kind + `
      validate:
        message: "the note must stay literal"
        deny:
          conditions:
            any:
              - key: "{{ request.object.metadata.annotations.note || '' }}"
                operator: NotEquals
                value: "{{ join('', ['$', '{note}']) }}"
`
}

// literalMetadata is a commonMetadata annotation whose value holds a
// substitution token.
const literalMetadata = "  commonMetadata:\n    annotations:\n      note: ${note}\n"

// optOut marks a manifest as left alone by the Flux substitution of the
// Kustomization that applies it.
func optOut(manifest string) string {
	return strings.Replace(manifest, "metadata:\n",
		"metadata:\n  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n", 1)
}

// kustomize-controller substitutes variables while building and sets
// commonMetadata when applying, so a token in a commonMetadata value that
// reaches the child Kustomization stays literal (devantler-tech/ksail#8590).
func TestValidateFluxBindingCommonMetadataIsNotSubstituted(t *testing.T) {
	t.Parallel()

	tree := func(t *testing.T, mark func(string) string) string {
		t.Helper()

		return writeTree(t, map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "apps.yaml"),
			"clusters/prod/policy.yaml":        literalMetadataPolicy("ConfigMap"),
			"clusters/prod/apps.yaml": mark(fluxKustomization(
				"apps", "flux-system", "./apps", literalMetadata,
			)),
			"apps/kustomization.yaml": kustomizationOf("configmap.yaml"),
			"apps/configmap.yaml":     configMap("app-settings"),
		})
	}

	t.Run("the token reaches the policy unexpanded", func(t *testing.T) {
		t.Parallel()

		_, err := runBindingValidate(t, tree(t, optOut))
		require.NoError(t, err)
	})

	t.Run("control: the parent's own substitution expands it", func(t *testing.T) {
		t.Parallel()

		_, err := runBindingValidate(t, tree(t, func(manifest string) string { return manifest }))
		require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	})
}

// With Helm rendering on, commonMetadata reaches the documents the
// Kustomization applies, unsubstituted, and never a chart's rendered objects:
// helm-controller applies those (devantler-tech/ksail#8590).
func TestValidateFluxBindingCommonMetadataSkipsRenderedCharts(t *testing.T) {
	t.Parallel()

	validate := func(t *testing.T, policy string) error {
		t.Helper()

		root := writeTree(t, map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "apps.yaml"),
			"clusters/prod/policy.yaml":        policy,
			"clusters/prod/apps.yaml": optOut(fluxKustomization(
				"apps", "flux-system", "./apps", literalMetadata,
			)),
			"apps/kustomization.yaml": kustomizationOf("ocirepository.yaml", "helmrelease.yaml"),
		})
		writeKustomizationFiles(t, filepath.Join(root, "apps"), localChartURL(t, "validchart"))

		_, err := runValidate(t, root, "--kyverno-policies",
			"--schema-location-mode", "only", "--schema-location", t.TempDir())

		return err
	}

	t.Run("a document the Kustomization applies has the literal value", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, validate(t, literalMetadataPolicy("OCIRepository")))
	})

	t.Run("the chart's ConfigMap does not have the annotation", func(t *testing.T) {
		t.Parallel()

		err := validate(t, literalMetadataPolicy("ConfigMap"))
		require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
		require.ErrorContains(t, err, "ConfigMap/")
	})
}

// Setting commonMetadata leaves every other value as it was: an entry of the
// wrong type stays visible to the schema check, and a literal block at the end
// of the document keeps its final newline (devantler-tech/ksail#8590).
func TestWithCommonMetadataKeepsOtherValues(t *testing.T) {
	t.Parallel()

	data := `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  labels:
    version: 1
    team: old
  annotations:
    enabled: true
data:
  text: |
    line`

	out, err := workload.WithCommonMetadata([]byte(data), map[string]any{
		"spec": map[string]any{"commonMetadata": map[string]any{
			"labels":      map[string]any{"team": "platform", "quoted": "true"},
			"annotations": map[string]any{"note": "x"},
		}},
	})
	require.NoError(t, err)

	var object map[string]any

	require.NoError(t, yaml.Unmarshal(out, &object))
	require.Equal(t, map[string]any{
		"name":        "settings",
		"labels":      map[string]any{"version": float64(1), "team": "platform", "quoted": "true"},
		"annotations": map[string]any{"enabled": true, "note": "x"},
	}, object["metadata"])
	require.Equal(t, map[string]any{"text": "line\n"}, object["data"])
}

// A commonMetadata value stays a string whatever it replaces, and an empty or
// missing field is filled (devantler-tech/ksail#8590).
func TestWithCommonMetadataSetsStrings(t *testing.T) {
	t.Parallel()

	shapes := []string{
		"", "    k: old\n", "    k: 1\n", "    k: true\n", "    k:\n", "    k: \"old\"\n",
		"    k: |\n      old\n", "    other: kept\n",
		" {}\n", " null\n", "absent",
	}

	for _, field := range []string{"labels", "annotations"} {
		for _, shape := range shapes {
			for _, value := range []string{"yes", "on", "y", "true", "1", "~", "", "a: b", "${x}", "l\n"} {
				name := fmt.Sprintf("%s/%q/%q", field, shape, value)
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					metadata := "  " + field + ":\n" + shape
					if strings.HasPrefix(shape, " {") || strings.HasPrefix(shape, " n") {
						metadata = "  " + field + ":" + shape
					}

					if shape == "absent" {
						metadata = ""
					}

					data := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n" + metadata

					out, err := workload.WithCommonMetadata([]byte(data), map[string]any{
						"spec": map[string]any{"commonMetadata": map[string]any{
							field: map[string]any{"k": value},
						}},
					})
					require.NoError(t, err, data)

					var object struct {
						Metadata map[string]any `json:"metadata"`
					}

					require.NoError(t, yaml.Unmarshal(out, &object))

					want := map[string]any{"k": value}
					if strings.Contains(shape, "other") {
						want["other"] = "kept"
					}

					require.Equal(t, want, object.Metadata[field], "%s%q", data, value)
				})
			}
		}
	}
}
