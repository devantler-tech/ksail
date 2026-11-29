package workload_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
)

// tenantNamespaceRule rejects a ConfigMap outside the tenant namespace, which
// only a Flux targetNamespace gives the base.
const tenantNamespaceRule = `rules:
  - name: in-tenant-namespace
    expression: >-
      object.kind != "ConfigMap" ||
      (has(object.metadata.namespace) && object.metadata.namespace == "tenant")
    message: "ConfigMaps belong in the tenant namespace"
    severity: error
`

const tenantNamespaceFailure = "in-tenant-namespace"

// judgedTree applies the apps base through a Flux Kustomization with extra under
// its spec. Every file in overrides replaces or adds to the tree.
func judgedTree(t *testing.T, extra string, overrides map[string]string) string {
	t.Helper()

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "apps", extra,
		),
		"apps/kustomization.yaml": kustomizationOf("configmap.yaml"),
		"apps/configmap.yaml":     configMap("app-settings"),
	}

	maps.Copy(files, overrides)

	return writeTree(t, files)
}

// runJudgedValidate validates root against tenantNamespaceRule without Helm
// rendering or a schema registry.
func runJudgedValidate(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()

	return runValidate(t, append([]string{
		root, "--skip-helm-render", "--rules", writeRulesFile(t, tenantNamespaceRule),
		"--schema-location-mode", "only", "--schema-location", t.TempDir(),
	}, args...)...)
}

// A base that breaks a CEL rule only before its Flux composition is applied is
// judged on the composed output alone, with and without the Kyverno pass
// (devantler-tech/ksail#8589).
func TestValidateFluxBoundFolderIsJudgedComposed(t *testing.T) {
	t.Parallel()

	const inTenant = "  targetNamespace: tenant\n"

	include := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "../../apps"),
	}

	tests := map[string]struct {
		extra     string
		overrides map[string]string
		want      string
	}{
		"composed output passes":  {extra: inTenant},
		"without the composition": {want: "apps: build failed"},
		"composed output fails too": {
			extra: "  targetNamespace: other\n", want: "ConfigMap/other/app-settings",
		},
		"an entry also includes the folder": {
			extra: inTenant, overrides: include, want: "apps: build failed",
		},
		"a file the folder does not list": {
			extra:     inTenant,
			want:      "apps/stray.yaml",
			overrides: stray(),
		},
		"an uncomposed folder fails": {
			extra:     inTenant,
			want:      "plain: build failed",
			overrides: otherTree(),
		},
	}

	for name, test := range tests {
		for _, kyverno := range []string{"true", "false"} {
			t.Run(name+" kyverno="+kyverno, func(t *testing.T) {
				t.Parallel()

				root := judgedTree(t, test.extra, test.overrides)

				_, err := runJudgedValidate(t, root, "--kyverno-policies="+kyverno)
				if test.want == "" {
					require.NoError(t, err)

					return
				}

				require.ErrorContains(t, err, tenantNamespaceFailure)
				require.ErrorContains(t, err, test.want)
			})
		}
	}
}

// stray adds a manifest no kustomization lists, so nothing composes it.
func stray() map[string]string {
	return map[string]string{"apps/stray.yaml": configMap("stray")}
}

// otherTree adds a second folder bound without a composition.
func otherTree() map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "plain.yaml"),
		"clusters/prod/plain.yaml":         fluxKustomization("plain", "flux-system", "plain", ""),
		"plain/kustomization.yaml":         kustomizationOf("configmap.yaml"),
		"plain/configmap.yaml":             configMap("plain"),
	}
}

// Two Kustomizations that compose the folder differently leave it unjudged by
// either, so its own output keeps its checks even without the Kyverno pass.
func TestValidateFluxAmbiguousFolderKeepsItsOwnChecks(t *testing.T) {
	t.Parallel()

	root := judgedTree(t, "  targetNamespace: tenant\n", map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "again.yaml"),
		"clusters/prod/again.yaml": fluxKustomization(
			"again", "flux-system", "apps", "  targetNamespace: other\n",
		),
	})

	_, err := runJudgedValidate(t, root, "--kyverno-policies=false")
	require.ErrorContains(t, err, tenantNamespaceFailure)
}

// A base that breaks a rule on its own still reaches admission once its composed
// output passes, so a policy the composed output breaks is reported.
func TestValidateFluxBoundFolderReachesKyverno(t *testing.T) {
	t.Parallel()

	root := judgedTree(t, "  targetNamespace: tenant\n  serviceAccountName: tenant\n",
		map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "apps.yaml"),
			"clusters/prod/policy.yaml":        onlyFluxControllerPolicy,
		})

	_, err := runJudgedValidate(t, root, "--kyverno-policies")
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "ConfigMap/tenant/app-settings")
	require.NotErrorIs(t, err, workload.ErrCELRuleViolation)
}

// A bound folder without any composition is built as confined to its source as
// Flux builds it: a file outside the source fails, a sibling inside it does not.
func TestValidateFluxBoundFolderIsConfinedToItsSource(t *testing.T) {
	t.Parallel()

	const outside = "../../outside/configmap.yaml"

	for _, test := range []struct {
		name, resource, file string
		fails                bool
	}{
		{"outside the source", outside, "../outside/configmap.yaml", true},
		{"a sibling inside it", "../shared/configmap.yaml", "shared/configmap.yaml", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), "tree")

			for name, content := range map[string]string{
				"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
				"clusters/prod/apps.yaml":          fluxKustomization("apps", "flux-system", "apps", ""),
				"apps/kustomization.yaml":          kustomizationOf(test.resource),
				test.file:                          configMap("shared"),
			} {
				path := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}

			_, err := runBindingValidate(t, root)
			if !test.fails {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, "apply Flux Kustomization flux-system/apps")
		})
	}
}

type uncertainCase struct {
	extra string
	files map[string]string
}

// unrenderedFlux adds a Flux Kustomization no folder renders, applying path.
func unrenderedFlux(path string) map[string]string {
	return map[string]string{
		"clusters/other/apps.yaml": fluxKustomization("apps", "flux-system", path, ""),
	}
}

// uncertainCases are trees in which some way the cluster applies the folder, or a
// file it lists, is not known.
func uncertainCases() map[string]uncertainCase {
	const inTenant = "  targetNamespace: tenant\n"

	second := func(path, extra string) map[string]string {
		return map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "second.yaml"),
			"clusters/prod/second.yaml": fluxKustomization(
				"second",
				"flux-system",
				path,
				extra,
			),
		}
	}

	const remote = "  kubeConfig:\n    secretRef:\n      name: remote\n"

	nested := second("stuff", remote)
	nested["clusters/prod/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "stuff/apps", inTenant,
	)
	nested["stuff/apps/kustomization.yaml"] = kustomizationOf("configmap.yaml")
	nested["stuff/apps/configmap.yaml"] = configMap("app-settings")

	// The file the base tree leaves in apps breaks no rule in these cases.
	const quiet = "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: other\n"

	nested["apps/configmap.yaml"] = quiet

	shared := second("shared", remote)
	shared["apps/kustomization.yaml"] = kustomizationOf("../shared/configmap.yaml")
	shared["shared/configmap.yaml"] = configMap("shared")
	shared["apps/configmap.yaml"] = quiet

	outside := map[string]string{
		"apps/kustomization.yaml": kustomizationOf("../values/configmap.yaml"),
		"values/configmap.yaml":   configMap("shared"),
		"apps/configmap.yaml":     quiet,
	}

	return map[string]uncertainCase{
		"a generated parent cannot be reproduced": {files: nested},
		"a shared file's other folder cannot":     {files: shared},
		"a listed file outside the folder":        {files: outside},
		"a second Kustomization does not decode":  {files: second("apps", "  force: 5\n")},
		"an unrendered Kustomization applies it":  {files: unrenderedFlux("./apps")},
		"an unrendered one applies its parent":    {files: unrenderedFlux("./")},
		"an unrendered path holds a variable":     {files: unrenderedFlux("./${folder}")},
	}
}

// embeddedCases are trees where the document that applies the folder otherwise is
// not a plain, unrendered Flux Kustomization.
func embeddedCases() map[string]uncertainCase {
	return map[string]uncertainCase{
		"an unrendered parent drops the composition": {
			files: patchingParent("clusters/other", "apps", "remove", "targetNamespace", ""),
		},
		"an unrendered parent changes the path": {
			files: patchingParent("clusters/other", "other", "replace", "path", "value: ./apps"),
		},
		"a rendered parent patches a FluxInstance": {files: patchedInstance()},
		"a parent does not compose":                {files: brokenParent()},
		"a base patches in the path":               {files: rerouted()},
		"a listed and patched one is applied as is": {
			files: patchedFrom("clusters/other/apps.yaml", "../other/apps.yaml"),
		},
		"a patched base is applied as is":      {files: patchedBase()},
		"its parent is also applied unpatched": {files: patchedParent()},
		"one applies a folder inside it":       {files: unrenderedFlux("./apps/sub")},
		"a List holds one": {
			files: wrapped("apiVersion: v1\nkind: List\nitems:\n  - "),
		},
		"a ResourceSet holds one": {files: wrapped(
			"apiVersion: fluxcd.controlplane.io/v1\nkind: ResourceSet\nspec:\n  resources:\n    - ",
		)},
		"a FluxInstance syncs it": {
			files: map[string]string{
				"clusters/other/instance.yaml": "apiVersion: fluxcd.controlplane.io/v1\n" +
					"kind: FluxInstance\nmetadata:\n  name: flux\nspec:\n  sync:\n    path: ./apps\n",
			},
		},
		"its source holds a variable":    {files: variableSource()},
		"the Kustomization is suspended": {extra: "  suspend: true\n"},
	}
}

// The folder keeps its own checks whenever some way the tree applies it is not
// known, with and without the Kyverno pass: leaving a check out then would hide a
// violation the cluster receives.
func TestValidateFluxFolderKeepsItsOwnChecksWhenUncertain(t *testing.T) {
	t.Parallel()

	const inTenant = "  targetNamespace: tenant\n"

	cases := uncertainCases()
	maps.Copy(cases, embeddedCases())

	for name, test := range cases {
		for _, kyverno := range []string{"true", "false"} {
			t.Run(name+" kyverno="+kyverno, func(t *testing.T) {
				t.Parallel()

				root := judgedTree(t, inTenant+test.extra, test.files)

				_, err := runJudgedValidate(t, root, "--kyverno-policies="+kyverno)
				require.ErrorContains(t, err, tenantNamespaceFailure)
			})
		}
	}

	t.Run("control: an unrendered Kustomization applies another folder", func(t *testing.T) {
		t.Parallel()

		files := unrenderedFlux("./clusters/prod")

		_, err := runJudgedValidate(t, judgedTree(t, inTenant, files))
		require.NoError(t, err)
	})
}

// namespacePatch is the kustomize patch that gives the Flux Kustomization its
// targetNamespace.
const namespacePatch = "patches:\n  - target:\n      kind: Kustomization\n" +
	"    patch: |-\n      - op: add\n        path: /spec/targetNamespace\n        value: tenant\n"

// patchedFrom renders the Kustomization in file, which applies apps uncomposed,
// with its targetNamespace patched on.
func patchedFrom(file, resource string) map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf(resource) + namespacePatch,
		file:                               fluxKustomization("apps", "flux-system", "./apps", ""),
	}
}

// patchedBase applies an included base through a Kustomization of its own too.
func patchedBase() map[string]string {
	files := patchedFrom("clusters/base/apps.yaml", "../base")
	files["clusters/base/kustomization.yaml"] = kustomizationOf("apps.yaml")
	files["clusters/boot/base.yaml"] = fluxKustomization(
		"base", "flux-system", "./clusters/base", "",
	)

	return files
}

// patchedParent has one parent patch the child that applies apps, and another that
// nothing renders apply the same folder unpatched.
func patchedParent() map[string]string {
	const patch = "  patches:\n    - target:\n        kind: Kustomization\n      patch: |-\n" +
		"        - op: add\n          path: /spec/targetNamespace\n          value: tenant\n"

	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("parent.yaml"),
		"clusters/prod/parent.yaml": fluxKustomization(
			"parent",
			"flux-system",
			"./parent",
			patch,
		),
		"clusters/other/parent.yaml": fluxKustomization(
			"parent",
			"flux-system",
			"./parent",
			"",
		),
		"parent/kustomization.yaml": kustomizationOf("apps.yaml"),
		"parent/apps.yaml":          fluxKustomization("apps", "flux-system", "./apps", ""),
	}
}

// wrapped embeds an uncomposed Kustomization for apps in another object.
func wrapped(object string) map[string]string {
	return map[string]string{"clusters/other/wrapped.yaml": object +
		`{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: apps}, ` +
		`spec: {path: ./apps, sourceRef: {kind: GitRepository, name: flux-system}}}` + "\n"}
}

// variableSource names its source through a Flux variable.
func variableSource() map[string]string {
	files := unrenderedFlux("./apps")
	for name, content := range files {
		files[name] = strings.Replace(
			content, "    name: flux-system\n", "    name: ${source:=flux-system}\n", 1,
		)
	}

	return files
}

// rerouted is patchedBase with apps named only by the base's own patch, so no file
// says which folder the Kustomization applies.
func rerouted() map[string]string {
	files := patchedBase()
	files["clusters/base/apps.yaml"] = fluxKustomization("apps", "flux-system", "./elsewhere", "")
	files["clusters/base/kustomization.yaml"] = kustomizationOf("apps.yaml") +
		"patches:\n  - target:\n      kind: Kustomization\n" +
		"    patch: |-\n      - op: replace\n        path: /spec/path\n        value: ./apps\n"

	return files
}

// brokenParent binds a parent whose patch cannot be applied, so what it applies is
// not known.
func brokenParent() map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "parent.yaml"),
		"clusters/prod/parent.yaml": fluxKustomization(
			"parent",
			"flux-system",
			"./parent",
			"  patches:\n    - target:\n        kind: ServiceAccount\n      patch: \"not: [valid\"\n",
		),
		"parent/kustomization.yaml": kustomizationOf("account.yaml"),
		"parent/account.yaml":       "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: other\n",
	}
}

// patchingParent has a Kustomization in cluster patch the child its folder renders,
// which applies the folder named child with the composition apps needs.
func patchingParent(cluster, child, operation, field, value string) map[string]string {
	return map[string]string{
		cluster + "/parent.yaml": fluxKustomization("parent", "flux-system", "./parent",
			"  patches:\n    - target:\n        kind: Kustomization\n      patch: |-\n"+
				"        - op: "+operation+"\n          path: /spec/"+field+"\n          "+value+"\n"),
		"parent/kustomization.yaml": kustomizationOf("child.yaml"),
		"parent/child.yaml": fluxKustomization("apps", "flux-system", "./"+child,
			"  targetNamespace: tenant\n"),
		"other/kustomization.yaml": kustomizationOf("configmap.yaml"),
		"other/configmap.yaml":     "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: other\n",
	}
}

// Control: a parent planning composes is compared by planning, so a patch that keeps
// the child's composition leaves the folder judged composed.
func TestValidateFluxRenderedPatchingParentIsCompared(t *testing.T) {
	t.Parallel()

	files := patchingParent("clusters/prod", "apps", "replace", "interval", "value: 5m")
	files["clusters/prod/kustomization.yaml"] = kustomizationOf("apps.yaml", "parent.yaml")

	_, err := runJudgedValidate(t, judgedTree(t, "  targetNamespace: tenant\n", files))
	require.NoError(t, err)
}

// A patch is the same in the file and in the output that renders it, also when it
// ends the file as a literal block: a bound folder and a rendered parent that patch
// this way are still judged composed.
func TestValidateFluxTrailingBlockPatchIsTheSame(t *testing.T) {
	t.Parallel()

	const patches = "  patches:\n    - target:\n        kind: "

	for name, files := range map[string]map[string]string{
		"the Kustomization": {
			"clusters/prod/apps.yaml": fluxKustomization("apps", "flux-system", "./apps",
				patches+"ConfigMap\n      patch: |\n        - op: add\n"+
					"          path: /metadata/namespace\n          value: tenant\n"),
		},
		"its rendered parent": {
			"clusters/prod/kustomization.yaml": kustomizationOf("parent.yaml"),
			"clusters/prod/parent.yaml": fluxKustomization("parent", "flux-system", "./parent",
				patches+"Kustomization\n      patch: |\n        - op: add\n"+
					"          path: /spec/retryInterval\n          value: 5m\n"),
			"parent/kustomization.yaml": kustomizationOf("child.yaml"),
			"parent/child.yaml": fluxKustomization("apps", "flux-system", "./apps",
				"  targetNamespace: tenant\n"),
		},
	} {
		for _, kyverno := range []string{"true", "false"} {
			t.Run(name+" kyverno="+kyverno, func(t *testing.T) {
				t.Parallel()

				root := judgedTree(t, "  targetNamespace: tenant\n", files)

				_, err := runJudgedValidate(t, root, "--kyverno-policies="+kyverno)
				require.NoError(t, err)
			})
		}
	}
}

// patchedInstance has a rendered parent point a FluxInstance at apps, which only
// the parent's composed output shows.
func patchedInstance() map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "parent.yaml"),
		"clusters/prod/parent.yaml": fluxKustomization("parent", "flux-system", "./parent",
			"  patches:\n    - target:\n        kind: FluxInstance\n      patch: |-\n"+
				"        - op: replace\n          path: /spec/sync/path\n          value: ./apps\n"),
		"parent/kustomization.yaml": kustomizationOf("instance.yaml"),
		"parent/instance.yaml": "apiVersion: fluxcd.controlplane.io/v1\nkind: FluxInstance\n" +
			"metadata:\n  name: flux\nspec:\n  sync:\n    path: ./elsewhere\n",
	}
}
