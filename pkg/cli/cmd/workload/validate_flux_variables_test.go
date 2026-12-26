package workload_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// variablesFrom is a postBuild that reads the variables source of kind.
func variablesFrom(kind string) string {
	return "  postBuild:\n    substituteFrom:\n      - kind: " + kind + "\n        name: variables\n"
}

// variablesSource is a ConfigMap or Secret named variables in flux-system that
// defines keys, a YAML block such as "data:\n  region: eu\n".
func variablesSource(kind, keys string) string {
	return "apiVersion: v1\nkind: " + kind +
		"\nmetadata:\n  name: variables\n  namespace: flux-system\n" + keys
}

// scriptDeployment is a Deployment whose container runs script; metadata is
// appended to its metadata.
func scriptDeployment(script, metadata string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata:
  name: sign-in
  namespace: web
` + metadata + `spec:
  selector:
    matchLabels: {app: sign-in}
  template:
    metadata:
      labels: {app: sign-in}
    spec:
      containers:
        - name: main
          image: ghcr.io/example/sign-in:1.0.0
          args:
            - sh
            - -c
            - '` + script + `'
`
}

// variableTree is a cluster folder that delivers a ConfigMap defining region and
// applies the apps folder's Deployment, which runs script, with postBuild.
func variableTree(script, postBuild string) map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("variables.yaml", "apps.yaml"),
		"clusters/prod/variables.yaml":     variablesSource("ConfigMap", "data:\n  region: eu\n"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "./apps", postBuild,
		),
		"apps/kustomization.yaml": kustomizationOf("deployment.yaml"),
		"apps/deployment.yaml":    scriptDeployment(script, ""),
	}
}

// runVariablesValidate validates files offline, without the Kyverno pass.
func runVariablesValidate(t *testing.T, files map[string]string) (string, error) {
	t.Helper()

	return runValidate(t, writeTree(t, files), "--skip-helm-render",
		"--schema-location-mode", "only", "--schema-location", t.TempDir())
}

const seedScript = `seed=1; echo ${seed}`

func TestValidateReportsUndefinedFluxVariable(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		postBuild string
		overrides map[string]string
	}{
		"folder applied as it is on disk": {postBuild: variablesFrom("ConfigMap")},
		"folder composed by Flux": {
			postBuild: "  targetNamespace: web\n" + variablesFrom("ConfigMap"),
		},
		"inline variables only": {postBuild: "  postBuild:\n    substitute:\n      region: eu\n"},
		"substitution always runs": {
			postBuild: "  postBuild:\n    substituteStrategy: Always\n",
		},
		"encrypted Secret in the tree": {
			postBuild: variablesFrom("Secret"),
			overrides: map[string]string{
				"clusters/prod/variables.yaml": variablesSource(
					"Secret",
					"stringData:\n  region: ENC[AES256_GCM,data:x,iv:x,tag:x,type:str]\nsops:\n  version: 3.9.0\n",
				),
			},
		},
		"defined only for another cluster": {
			postBuild: variablesFrom("ConfigMap"),
			overrides: map[string]string{
				"clusters/local/kustomization.yaml": kustomizationOf("variables.yaml", "apps.yaml"),
				"clusters/local/variables.yaml": variablesSource(
					"ConfigMap", "data:\n  seed: x\n",
				),
				"clusters/local/apps.yaml": fluxKustomization(
					"apps", "flux-system", "./apps", variablesFrom("ConfigMap"),
				),
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := variableTree(seedScript, test.postBuild)
			maps.Copy(files, test.overrides)

			_, err := runVariablesValidate(t, files)
			require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
			require.ErrorContains(t, err, "${seed}")
			require.ErrorContains(t, err, "Deployment web/sign-in")
			require.ErrorContains(t, err, "spec.template.spec.containers[0].args[2]")
			require.ErrorContains(t, err, "flux-system/apps")
			assert.NotContains(t, err.Error(), "clusters/local")
		})
	}
}

// Every undefined variable is named in one run, and one that Flux evaluates
// inside another's default counts.
func TestValidateReportsEveryUndefinedFluxVariable(t *testing.T) {
	t.Parallel()

	_, err := runVariablesValidate(t, variableTree(
		`echo ${seed} ${region} ${other} ${region:-${nested}}`, variablesFrom("ConfigMap"),
	))
	require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
	require.ErrorContains(t, err, "${seed}")
	require.ErrorContains(t, err, "${other}")
	require.ErrorContains(t, err, "${nested}")
	assert.NotContains(t, err.Error(), "${region}")
}

// Flux fails the build on shell syntax it cannot parse as a substitution.
func TestValidateReportsUnparsableFluxSubstitution(t *testing.T) {
	t.Parallel()

	_, err := runVariablesValidate(t, variableTree(
		`echo ${list[0]}`, variablesFrom("ConfigMap"),
	))
	require.ErrorIs(t, err, workload.ErrInvalidFluxSubstitution)
	require.ErrorContains(t, err, "Deployment web/sign-in")
}

func TestValidateAcceptsFluxVariables(t *testing.T) {
	t.Parallel()

	optOut := "  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n"

	tests := map[string]struct {
		script    string
		postBuild string
		overrides map[string]string
	}{
		"defined":           {script: `echo ${region}`, postBuild: variablesFrom("ConfigMap")},
		"escaped":           {script: `echo $${seed}`, postBuild: variablesFrom("ConfigMap")},
		"default":           {script: `echo ${seed:-x}`, postBuild: variablesFrom("ConfigMap")},
		"assigned default":  {script: `echo ${seed:=x}`, postBuild: variablesFrom("ConfigMap")},
		"empty default":     {script: `echo ${seed:=}`, postBuild: variablesFrom("ConfigMap")},
		"without postBuild": {script: seedScript},
		"substitution without variables": {
			script: seedScript, postBuild: "  postBuild:\n    substitute: {}\n",
		},
		"suspended": {
			script: seedScript, postBuild: "  suspend: true\n" + variablesFrom("ConfigMap"),
		},
		"opted out": {
			script:    seedScript,
			postBuild: variablesFrom("ConfigMap"),
			overrides: map[string]string{
				"apps/deployment.yaml": scriptDeployment(seedScript, optOut),
			},
		},
		"defined by an encrypted Secret": {
			script:    seedScript,
			postBuild: variablesFrom("Secret"),
			overrides: map[string]string{
				"clusters/prod/variables.yaml": variablesSource(
					"Secret",
					"data:\n  seed: ENC[AES256_GCM,data:x,iv:x,tag:x,type:str]\nsops:\n  version: 3.9.0\n",
				),
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := variableTree(test.script, test.postBuild)
			maps.Copy(files, test.overrides)

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.NotContains(t, output, "could not check")
		})
	}
}

// A source counts when another Flux Kustomization of the same cluster applies it.
func TestValidateFindsFluxVariablesAnotherKustomizationApplies(t *testing.T) {
	t.Parallel()

	files := variableTree(seedScript, variablesFrom("ConfigMap"))
	files["clusters/prod/kustomization.yaml"] = kustomizationOf("bootstrap.yaml", "apps.yaml")
	files["clusters/prod/bootstrap.yaml"] = fluxKustomization(
		"bootstrap", "flux-system", "./bootstrap", "",
	)
	files["bootstrap/kustomization.yaml"] = kustomizationOf("variables.yaml")
	files["bootstrap/variables.yaml"] = variablesSource("ConfigMap", "data:\n  seed: x\n")

	output, err := runVariablesValidate(t, files)
	require.NoError(t, err)
	assert.NotContains(t, output, "could not check")

	files["bootstrap/variables.yaml"] = variablesSource("ConfigMap", "data:\n  region: eu\n")

	_, err = runVariablesValidate(t, files)
	require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
}

// A source that is not in the tree may define anything, so nothing fails; the
// variables left unchecked are named instead.
func TestValidateNotesFluxVariablesItCannotCheck(t *testing.T) {
	t.Parallel()

	onlyLocalSecret := variableTree(seedScript, variablesFrom("Secret"))
	onlyLocalSecret["clusters/local/kustomization.yaml"] = kustomizationOf("variables.yaml")
	onlyLocalSecret["clusters/local/variables.yaml"] = variablesSource(
		"Secret", "stringData:\n  region: eu\n",
	)

	tests := map[string]map[string]string{
		"missing Secret": variableTree(seedScript, variablesFrom("Secret")),
		"missing optional Secret": variableTree(
			seedScript, variablesFrom("Secret")+"        optional: true\n",
		),
		"Secret only in another cluster's folder": onlyLocalSecret,
	}

	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.Contains(t, output, "could not check")
			assert.Contains(t, output, "seed")
			assert.Contains(t, output, "Secret flux-system/variables")
		})
	}
}

// sharedBaseTree has a base Kustomization that the prod overlay completes with
// overlayPatch before the cluster receives it.
func sharedBaseTree(overlayPatch string) map[string]string {
	files := variableTree(`echo ${cluster}`, "")
	delete(files, "clusters/prod/variables.yaml")
	files["clusters/base/kustomization.yaml"] = kustomizationOf("apps.yaml")
	files["clusters/base/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "./apps", "  postBuild:\n    substitute:\n      region: eu\n",
	)
	delete(files, "clusters/prod/apps.yaml")
	files["clusters/prod/kustomization.yaml"] = kustomizationOf("../base") + overlayPatch

	return files
}

// A base is never applied by itself, so only what an overlay makes of it counts.
func TestValidateChecksFluxVariablesOfOverlaysNotBases(t *testing.T) {
	t.Parallel()

	output, err := runVariablesValidate(t, sharedBaseTree(`patches:
  - patch: |
      apiVersion: kustomize.toolkit.fluxcd.io/v1
      kind: Kustomization
      metadata:
        name: apps
        namespace: flux-system
      spec:
        postBuild:
          substitute:
            cluster: prod
`))
	require.NoError(t, err)
	assert.NotContains(t, output, "could not check")

	_, err = runVariablesValidate(t, sharedBaseTree(""))
	require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
	require.ErrorContains(t, err, "(from clusters/prod)")
}

// Flux applies nothing for a suspended Kustomization, its children included.
func TestValidateIgnoresFluxVariablesBelowSuspendedKustomization(t *testing.T) {
	t.Parallel()

	tree := func(spec string) map[string]string {
		files := variableTree(seedScript, "  postBuild:\n    substitute:\n      region: eu\n")
		files["old/kustomization.yaml"] = kustomizationOf("apps.yaml")
		files["old/apps.yaml"] = files["clusters/prod/apps.yaml"]
		files["clusters/prod/apps.yaml"] = fluxKustomization("old", "flux-system", "./old", spec)

		return files
	}

	_, err := runVariablesValidate(t, tree("  suspend: true\n"))
	require.NoError(t, err)

	_, err = runVariablesValidate(t, tree(""))
	require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
}

// Syntax Flux cannot parse fails whatever a missing source holds, once Flux
// substitutes at all.
func TestValidateReportsUnparsableFluxSubstitutionWithMissingSource(t *testing.T) {
	t.Parallel()

	const script = `echo ${list[0]}`

	_, err := runVariablesValidate(t, variableTree(
		script, variablesFrom("Secret")+"    substitute:\n      region: eu\n",
	))
	require.ErrorIs(t, err, workload.ErrInvalidFluxSubstitution)

	output, err := runVariablesValidate(t, variableTree(script, variablesFrom("Secret")))
	require.NoError(t, err)
	assert.Contains(t, output, "invalid Flux substitution")
	assert.Contains(t, output, "Secret flux-system/variables")
}

// The cluster may hold other keys than a source that Flux merges or never applies,
// also when another folder delivers a plain copy of it.
func TestValidateNotesFluxVariablesOfPartialSource(t *testing.T) {
	t.Parallel()

	annotated := func(annotation string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: variables\n" +
			"  namespace: flux-system\n  annotations:\n" +
			"    kustomize.toolkit.fluxcd.io/" + annotation + "\ndata:\n  region: eu\n"
	}

	tests := map[string]struct {
		annotation string
		script     string
		unchecked  string
	}{
		"merged":         {"ssa: Merge", seedScript, "defines seed:"},
		"ignored":        {"ssa: Ignore", `echo ${region}`, "defines region:"},
		"created once":   {"ssa: IfNotPresent", `echo ${region}`, "defines region:"},
		"not reconciled": {"reconcile: disabled", `echo ${region}`, "defines region:"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := variableTree(test.script, variablesFrom("ConfigMap"))
			files["clusters/prod/variables.yaml"] = annotated(test.annotation)

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.Contains(t, output, test.unchecked)
		})
	}

	for name, merged := range map[string]string{"first": "clusters/prod", "last": "bootstrap"} {
		t.Run("merged copy "+name, func(t *testing.T) {
			t.Parallel()

			files := variableTree(seedScript, variablesFrom("ConfigMap"))
			files["clusters/prod/kustomization.yaml"] = kustomizationOf(
				"variables.yaml", "bootstrap.yaml", "apps.yaml",
			)
			files["clusters/prod/bootstrap.yaml"] = fluxKustomization(
				"bootstrap", "flux-system", "./bootstrap", "",
			)
			files["bootstrap/kustomization.yaml"] = kustomizationOf("variables.yaml")
			files["bootstrap/variables.yaml"] = files["clusters/prod/variables.yaml"]
			files[merged+"/variables.yaml"] = annotated("ssa: Merge")

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.Contains(t, output, "defines seed:")
		})
	}
}

// Two clusters that compose one folder differently leave it unbound, which must
// not look like a pass.
func TestValidateNotesFluxVariablesOfUnboundFolder(t *testing.T) {
	t.Parallel()

	files := variableTree(seedScript, "  targetNamespace: web\n"+variablesFrom("ConfigMap"))
	files["clusters/local/kustomization.yaml"] = kustomizationOf("variables.yaml", "apps.yaml")
	files["clusters/local/variables.yaml"] = files["clusters/prod/variables.yaml"]
	files["clusters/local/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "./apps", "  targetNamespace: local\n"+variablesFrom("ConfigMap"),
	)

	output, err := runVariablesValidate(t, files)
	require.NoError(t, err)
	assert.Contains(t, output, "could not check every Flux variable")
}

// fluxInstance is a FluxInstance that installs version, with patches appended to
// its spec.
func fluxInstance(version, patches string) string {
	return `apiVersion: fluxcd.controlplane.io/v1
kind: FluxInstance
metadata:
  name: flux
  namespace: flux-system
spec:
  distribution:
    version: "` + version + `"
    registry: ghcr.io/fluxcd
` + patches
}

const lenientPatch = `  kustomize:
    patches:
      - target: {kind: Deployment, name: kustomize-controller}
        patch: |
          - op: add
            path: /spec/template/spec/containers/0/args/-
            value: --feature-gates=StrictPostBuildSubstitutions=false
`

// Flux before 2.9 applies undefined variables, and later ones can be told to.
func TestValidateWarnsAboutUndefinedVariablesFluxApplies(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		instance string
		lenient  bool
	}{
		"minor before strict": {instance: fluxInstance("2.8.x", ""), lenient: true},
		"exact before strict": {instance: fluxInstance("v2.8.1", ""), lenient: true},
		"range before strict": {
			instance: fluxInstance(">=2.7.0 <2.9.0", ""),
			lenient:  true,
		},
		"one patch":                   {instance: fluxInstance("~v2.8.3", ""), lenient: true},
		"no version at all":           {instance: fluxInstance("newest", "")},
		"range into strict":           {instance: fluxInstance(">=2.7.0 <2.9.1", "")},
		"range without an end":        {instance: fluxInstance(">=2.7.0", "")},
		"one of two ranges is strict": {instance: fluxInstance("2.8.x || 2.12.x", "")},
		"switched off":                {instance: fluxInstance("2.x", lenientPatch), lenient: true},
		"first strict":                {instance: fluxInstance("2.9.x", "")},
		"two-digit minor":             {instance: fluxInstance("2.10.x", "")},
		"latest":                      {instance: fluxInstance("2.x", "")},
		"switched off in a comment": {instance: fluxInstance("2.x", strings.Replace(
			lenientPatch, "value: ", "value: --log-level=info # ", 1,
		))},
		"switched off elsewhere": {instance: fluxInstance("2.x", strings.Replace(
			lenientPatch, "kustomize-controller", "helm-controller", 1,
		))},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := variableTree(seedScript, variablesFrom("ConfigMap"))
			files["clusters/prod/kustomization.yaml"] = kustomizationOf(
				"variables.yaml", "apps.yaml", "flux.yaml",
			)
			files["clusters/prod/flux.yaml"] = test.instance

			output, err := runVariablesValidate(t, files)
			if !test.lenient {
				require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)

				return
			}

			require.NoError(t, err)
			assert.Contains(t, output, "refers to ${seed}")
			assert.Contains(t, output, "replaces it with nothing")
		})
	}
}

// ksail.yaml pins Flux when the repository has no FluxInstance. Syntax Flux cannot
// parse fails on every version.
//
//nolint:paralleltest // t.Chdir cannot be combined with t.Parallel.
func TestValidateReadsPinnedFluxVersionForVariables(t *testing.T) {
	validate := func(script string) (string, error) {
		files := map[string]string{"ksail.yaml": `apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: test
spec:
  workload:
    sourceDirectory: k8s
    flux:
      distributionVersion: 2.8.x
`}
		for path, content := range variableTree(script, variablesFrom("ConfigMap")) {
			files["k8s/"+path] = content
		}

		t.Chdir(writeTree(t, files))

		return runValidate(t, "k8s", "--skip-helm-render",
			"--schema-location-mode", "only", "--schema-location", t.TempDir())
	}

	output, err := validate(seedScript)
	require.NoError(t, err)
	assert.Contains(t, output, "replaces it with nothing")

	_, err = validate(`echo ${list[0]}`)
	require.ErrorIs(t, err, workload.ErrInvalidFluxSubstitution)
}

// A folder two clusters patch differently is applied by both, never as it is on
// disk, so what the patches define there is not reported as undefined.
func TestValidateIgnoresFluxVariablesInUnboundFolderOnDisk(t *testing.T) {
	t.Parallel()

	files := variableTree(`echo ${cluster}`, "")
	delete(files, "clusters/prod/variables.yaml")
	files["layer/kustomization.yaml"] = kustomizationOf("apps.yaml")
	files["layer/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "./apps", "  postBuild:\n    substitute:\n      region: eu\n",
	)

	for _, cluster := range []string{"local", "prod"} {
		files["clusters/"+cluster+"/kustomization.yaml"] = kustomizationOf("apps.yaml")
		files["clusters/"+cluster+"/apps.yaml"] = fluxKustomization(
			"layer", "flux-system", "./layer", `  patches:
    - patch: |
        apiVersion: kustomize.toolkit.fluxcd.io/v1
        kind: Kustomization
        metadata:
          name: apps
          namespace: flux-system
        spec:
          postBuild:
            substitute:
              cluster: `+cluster+"\n",
		)
	}

	output, err := runVariablesValidate(t, files)
	require.NoError(t, err)
	assert.Contains(t, output, "could not check every Flux variable")
}
