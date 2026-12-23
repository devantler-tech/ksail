package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestReleaseBuildsEveryPlatformOnce compares the CLI build jobs with the platforms GoReleaser
// packages: a platform without a job would only fail once a release is under way.
func TestReleaseBuildsEveryPlatformOnce(t *testing.T) {
	t.Parallel()

	var config struct {
		Builds []struct {
			Goos   []string            `yaml:"goos"`
			Goarch []string            `yaml:"goarch"`
			Ignore []map[string]string `yaml:"ignore"`
		} `yaml:"builds"`
	}

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".goreleaser.yaml"), &config))
	require.Len(t, config.Builds, 1)

	build := config.Builds[0]
	// GoReleaser adds its default processor level to each target.
	levels := map[string]string{"amd64": "v1", "arm64": "v8.0"}

	var want []string

	for _, goos := range build.Goos {
		for _, goarch := range build.Goarch {
			ignored := slices.ContainsFunc(build.Ignore, func(pair map[string]string) bool {
				return pair["goos"] == goos && pair["goarch"] == goarch
			})
			if !ignored {
				want = append(want, goos+"_"+goarch+"_"+levels[goarch])
			}
		}
	}

	var workflow struct {
		Jobs map[string]struct {
			Outputs  map[string]string `yaml:"outputs"`
			Strategy struct {
				Matrix struct {
					Include []map[string]string `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/cd.yaml"), &workflow))

	entries := workflow.Jobs["cli-build"].Strategy.Matrix.Include
	got := make([]string, 0, len(entries))

	for _, entry := range entries {
		goarch := entry["goarch"]
		assert.Equal(t, entry["goos"]+"_"+goarch+"_"+levels[goarch], entry["target"])
		got = append(got, entry["target"])

		platform := entry["goos"] + "-" + goarch
		assert.Equal(
			t,
			"${{ steps.digest.outputs."+platform+" }}",
			workflow.Jobs["cli-build"].Outputs[platform],
		)
	}

	assert.ElementsMatch(t, want, got)
	assert.Contains(t, readReleaseJobs(t)["goreleaser"].Needs, "cli-build")
}

// TestReleaseRefusesASwappedProgram runs the digest check of the packaging job.
func TestReleaseRefusesASwappedProgram(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("the release runs on Linux and uses its GNU tools")
	}

	step := findHarnessStep(t, readReleaseJobs(t)["goreleaser"].Steps, "🔒 Verify the programs")
	require.False(t, step.ContinueOnError)

	const built = "5feceb66ffc86f38d952786c6d696c79c2dbc239dd4e91b46729d73a27fb57e9" // sha256 of "0"

	for _, test := range []struct {
		name, digests string
		files         map[string]string
		valid         bool
	}{
		{"built", `{"linux-amd64":"` + built + `"}`, map[string]string{"ksail-linux-amd64": "0"}, true},
		{"swapped", `{"linux-amd64":"` + built + `"}`, map[string]string{"ksail-linux-amd64": "1"}, false},
		{"missing program", `{"linux-amd64":"` + built + `"}`, nil, false},
		{"missing digest", `{}`, map[string]string{"ksail-linux-amd64": "0"}, false},
		{
			"extra program", `{"linux-amd64":"` + built + `"}`,
			map[string]string{"ksail-linux-amd64": "0", "ksail-linux-arm64": "0"},
			false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			temp := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(temp, "cli-build"), 0o700))

			for name, content := range test.files {
				require.NoError(
					t,
					os.WriteFile(filepath.Join(temp, "cli-build", name), []byte(content), 0o600),
				)
			}

			command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
			command.Stdin = strings.NewReader(step.Run)
			command.Env = slices.Concat(
				os.Environ(),
				[]string{"RUNNER_TEMP=" + temp, "DIGESTS=" + test.digests},
			)

			output, err := command.CombinedOutput()
			assert.Equal(t, test.valid, err == nil, string(output))
		})
	}
}

// TestPrebuiltProgramMustMatchTheRelease runs the build wrapper the way the packaging job does.
func TestPrebuiltProgramMustMatchTheRelease(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"bash", "git", "go"} {
		requireTestExecutable(t, name)
	}

	repo, prebuilt := newProgramRepo(t), t.TempDir()
	program := filepath.Join(prebuilt, "ksail-windows-arm64")
	output, err := runInRepo(t, repo, []string{"GOOS=windows", "GOARCH=arm64"},
		"go", "build", "-buildvcs=true", "-o", program, ".")
	require.NoError(t, err, output)

	output, err = takePrebuilt(t, repo, prebuilt, "arm64")
	require.NoError(t, err, output)

	_, err = takePrebuilt(t, repo, prebuilt, "amd64")
	require.Error(t, err, "a platform without a program must stop the release")

	require.NoError(t, os.Link(program, filepath.Join(prebuilt, "ksail-windows-amd64")))

	output, err = takePrebuilt(t, repo, prebuilt, "amd64")
	require.Error(t, err)
	assert.Contains(t, output, "was not built with GOARCH=amd64")

	commitProgram(t, repo)

	output, err = takePrebuilt(t, repo, prebuilt, "arm64")
	require.Error(t, err)
	assert.Contains(t, output, "was not built with vcs.revision=")
}

// newProgramRepo commits a small program that names the two instrumentation hooks the wrapper
// looks for.
func newProgramRepo(t *testing.T) string {
	t.Helper()

	repo := t.TempDir()

	for name, content := range map[string]string{
		"go.mod": "module example.com/t\n\ngo 1.27\n",
		"main.go": "package main\n\nfunc main() {\n\tprintln(\"otelchttp/client.BeforeRoundTrip\", " +
			"\"otelcgrpc/client.BeforeNewClient\")\n}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600))
	}

	for _, args := range [][]string{{"init", "-q"}, {"add", "main.go", "go.mod"}} {
		output, err := runInRepo(t, repo, nil, "git", args...)
		require.NoError(t, err, output)
	}

	commitProgram(t, repo)

	return repo
}

// commitProgram adds a commit, so a program built before it belongs to another commit.
func commitProgram(t *testing.T, repo string) {
	t.Helper()

	output, err := runInRepo(
		t,
		repo,
		nil,
		"git",
		"-c",
		"user.name=t",
		"-c",
		"user.email=t@example.com",
		"-c",
		"commit.gpgsign=false",
		"commit",
		"-q",
		"--allow-empty",
		"-m",
		"change",
	)
	require.NoError(t, err, output)
}

// takePrebuilt asks the wrapper for the prebuilt Windows program of one architecture.
func takePrebuilt(t *testing.T, repo, prebuilt, goarch string) (string, error) {
	t.Helper()

	wrapper, err := filepath.Abs(filepath.Join("..", "..", "scripts", "go-instrumented.sh"))
	require.NoError(t, err)

	return runInRepo(t, repo,
		[]string{"GOOS=windows", "GOARCH=" + goarch, "KSAIL_PREBUILT_DIR=" + prebuilt},
		"bash", wrapper, "build", "-o", filepath.Join(t.TempDir(), "ksail.exe"), ".")
}

// runInRepo runs one command in the test repository and returns everything it printed.
func runInRepo(
	t *testing.T,
	repo string,
	env []string,
	name string,
	args ...string,
) (string, error) {
	t.Helper()

	//nolint:gosec // G204: the callers above name fixed commands and test folders.
	command := exec.CommandContext(t.Context(), name, args...)
	command.Dir = repo
	command.Env = slices.Concat(
		os.Environ(),
		[]string{"CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off"},
		env,
	)

	output, err := command.CombinedOutput()

	return string(output), err
}
