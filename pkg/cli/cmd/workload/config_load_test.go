package workload_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkCommands are the commands that decide whether manifests are good enough.
func checkCommands() map[string]func() *cobra.Command {
	return map[string]func() *cobra.Command{
		"scan":     workload.NewScanCmd,
		"validate": workload.NewValidateCmd,
	}
}

// runInProject runs a check in a project with one valid manifest in k8s, and returns its error output.
func runInProject(
	t *testing.T,
	create func() *cobra.Command,
	prepare func(t *testing.T, configFile string),
	args ...string,
) (string, error) {
	t.Helper()

	project := t.TempDir()
	manifests := filepath.Join(project, "k8s")
	require.NoError(t, os.Mkdir(manifests, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(manifests, "namespace.yaml"), []byte(validNamespaceManifest), 0o600,
	))
	prepare(t, filepath.Join(project, "ksail.yaml"))
	t.Chdir(project)

	var stderr bytes.Buffer

	cmd := create()
	cmd.SetArgs(args)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&stderr)

	err := cmd.Execute()

	return stderr.String(), err
}

// writeConfig returns a prepare function that writes ksail.yaml with the given content.
func writeConfig(content string) func(t *testing.T, configFile string) {
	return func(t *testing.T, configFile string) {
		t.Helper()
		require.NoError(t, os.WriteFile(configFile, []byte(content), 0o600))
	}
}

// TestChecksStopWhenTheConfigCannotBeLoaded covers a check that passed because it ignored the
// threshold, rules and folder of a ksail.yaml that it could not load (#9268).
//
//nolint:paralleltest // Changes the working directory.
func TestChecksStopWhenTheConfigCannotBeLoaded(t *testing.T) {
	configs := map[string]func(t *testing.T, configFile string){
		"a YAML error": writeConfig(
			"spec:\n  workload:\n    scan:\n      complianceThreshold: 100\n  bad: [\n",
		),
		"a wrong value": writeConfig(
			"spec:\n  workload:\n    scan:\n      complianceThreshold: high\n",
		),
		"a link to a missing file": func(t *testing.T, configFile string) {
			t.Helper()
			require.NoError(t, os.Symlink("missing.yaml", configFile))
		},
		"a folder": func(t *testing.T, configFile string) {
			t.Helper()
			require.NoError(t, os.Mkdir(configFile, 0o750))
		},
	}

	for command, create := range checkCommands() {
		for name, prepare := range configs {
			for _, args := range [][]string{{}, {"k8s"}} {
				t.Run(command+" with "+name, func(t *testing.T) {
					_, err := runInProject(t, create, prepare, args...)

					require.ErrorContains(t, err, "load config")
					require.ErrorContains(t, err, "ksail.yaml")
				})
			}
		}
	}
}

// TestChecksReportMisspelledSettings covers a setting that has no effect because of its name.
//
//nolint:paralleltest // Changes the working directory.
func TestChecksReportMisspelledSettings(t *testing.T) {
	// The images command would otherwise fetch the metrics-server chart after
	// reporting the unknown key. This project needs no external charts.
	misspelled := writeConfig(
		"apiVersion: ksail.io/v1alpha1\nkind: Cluster\n" +
			"spec:\n  cluster:\n    metricsServer: Disabled\n" +
			"  workload:\n    scan:\n      complianceTreshold: 100\n",
	)

	commands := checkCommands()
	commands["images"] = workload.NewImagesCmd

	for command, create := range commands {
		t.Run(command, func(t *testing.T) {
			stderr, err := runInProject(t, create, misspelled)
			if command == "images" {
				require.NoError(t, err)
			}

			assert.Contains(t, stderr, "spec.workload.scan.complianceTreshold")
		})
	}
}
