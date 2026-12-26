package workload_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	uncheckedVariables = "could not check the Flux variables in"
	plainFileWarning   = uncheckedVariables + " apps: Flux Kustomization flux-system/apps is in " +
		"clusters/prod/apps.yaml, which no kustomization.yaml includes"
	inlineRegion = "  postBuild:\n    substitute:\n      region: eu\n"
)

// fromSource makes manifest, a Flux Kustomization, read the source named name.
func fromSource(manifest, name string) string {
	return strings.Replace(manifest, "    name: flux-system\n", "    name: "+name+"\n", 1)
}

// A cluster folder of plain files is only delivered by something outside the tree,
// so its variables are not checked, which must not look like a pass.
func TestValidateNotesFluxVariablesOfPlainFiles(t *testing.T) {
	t.Parallel()

	withKustomization := variableTree(seedScript, inlineRegion)
	delete(withKustomization, "clusters/prod/kustomization.yaml")

	withoutAny := variableTree(seedScript, inlineRegion)
	delete(withoutAny, "clusters/prod/kustomization.yaml")
	delete(withoutAny, "apps/kustomization.yaml")

	tests := map[string]map[string]string{
		"applied folder has a kustomization": withKustomization,
		"no kustomization in the tree":       withoutAny,
	}

	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.Contains(t, output, plainFileWarning)
		})
	}
}

func TestValidateNotesFluxVariablesOfAnotherSource(t *testing.T) {
	t.Parallel()

	files := variableTree(seedScript, inlineRegion)
	files["clusters/prod/apps.yaml"] = fromSource(files["clusters/prod/apps.yaml"], "fleet")

	output, err := runVariablesValidate(t, files)
	require.NoError(t, err)
	assert.Contains(t, output, uncheckedVariables+" apps: Flux Kustomization flux-system/apps "+
		"(from clusters/prod) reads OCIRepository flux-system/fleet, and only "+
		"flux-system/flux-system is known to be this repository")
}

// The warning is only for variables that Flux would substitute from this tree and
// that nothing else checks.
func TestValidateDoesNotNoteFluxVariablesWithoutReason(t *testing.T) {
	t.Parallel()

	apps := func(path, extra string) string {
		return fluxKustomization("apps", "flux-system", path, extra)
	}

	tests := map[string]func(files map[string]string){
		"no substitution": func(files map[string]string) {
			delete(files, "clusters/prod/kustomization.yaml")
			files["clusters/prod/apps.yaml"] = apps("./apps", "")
		},
		"suspended": func(files map[string]string) {
			delete(files, "clusters/prod/kustomization.yaml")
			files["clusters/prod/apps.yaml"] = apps("./apps", "  suspend: true\n"+inlineRegion)
		},
		"left out of the kustomization next to it": func(files map[string]string) {
			files["clusters/prod/kustomization.yaml"] = kustomizationOf("variables.yaml")
		},
		"included from another folder": func(files map[string]string) {
			delete(files, "clusters/prod/kustomization.yaml")
			files["clusters/kustomization.yaml"] = kustomizationOf("prod/apps.yaml")
		},
		"folder that Flux generates a kustomization for": func(files map[string]string) {
			delete(files, "clusters/prod/kustomization.yaml")
			files["root/kustomization.yaml"] = kustomizationOf("prod.yaml")
			files["root/prod.yaml"] = fluxKustomization("prod", "flux-system", "./clusters", "")
		},
		"another source and a folder that is not here": func(files map[string]string) {
			files["clusters/prod/apps.yaml"] = fromSource(apps("./deploy", inlineRegion), "tenant")
		},
		"root of another source": func(files map[string]string) {
			files["clusters/prod/apps.yaml"] = fromSource(apps("./", inlineRegion), "tenant")
		},
	}

	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := variableTree("echo ${region}", inlineRegion)
			change(files)

			output, err := runVariablesValidate(t, files)
			require.NoError(t, err)
			assert.NotContains(t, output, uncheckedVariables)
		})
	}
}

// A folder that Flux generates a kustomization for is still checked itself.
func TestValidateReportsUndefinedFluxVariableBelowGeneratedFolder(t *testing.T) {
	t.Parallel()

	files := variableTree(seedScript, inlineRegion)
	delete(files, "clusters/prod/kustomization.yaml")
	files["root/kustomization.yaml"] = kustomizationOf("prod.yaml")
	files["root/prod.yaml"] = fluxKustomization("prod", "flux-system", "./clusters", "")

	output, err := runVariablesValidate(t, files)
	require.ErrorIs(t, err, workload.ErrUndefinedFluxVariable)
	assert.NotContains(t, output, uncheckedVariables)
}
