package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
			Strategy struct {
				Matrix struct {
					Include []map[string]string `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/cd.yaml"), &workflow))

	var got []string

	for _, entry := range workflow.Jobs["cli-build"].Strategy.Matrix.Include {
		assert.Equal(t, entry["goos"]+"_"+entry["goarch"]+"_"+levels[entry["goarch"]], entry["target"])
		got = append(got, entry["target"])
	}

	assert.ElementsMatch(t, want, got)
	assert.Contains(t, readReleaseJobs(t)["goreleaser"].Needs, "cli-build")
}

// TestPrebuiltProgramMustMatchTheRelease runs the build wrapper the way the packaging job does.
func TestPrebuiltProgramMustMatchTheRelease(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")
	requireTestExecutable(t, "git")
	requireTestExecutable(t, "go")

	wrapper, err := filepath.Abs(filepath.Join("..", "..", "scripts", "go-instrumented.sh"))
	require.NoError(t, err)

	repo, prebuilt := t.TempDir(), t.TempDir()
	run := func(env []string, name string, args ...string) (string, error) {
		command := exec.CommandContext(t.Context(), name, args...)
		command.Dir = repo
		command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
		command.Env = append(command.Env, env...)
		output, runErr := command.CombinedOutput()

		return string(output), runErr
	}
	must := func(env []string, name string, args ...string) {
		output, runErr := run(env, name, args...)
		require.NoError(t, runErr, output)
	}
	commit := func(message string) {
		must(nil, "git", "-c", "user.name=t", "-c", "user.email=t@example.com",
			"-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", message)
	}

	// The wrapper also looks for the names of the two instrumentation hooks.
	source := "package main\n\nfunc main() {\n\tprintln(\"otelchttp/client.BeforeRoundTrip\", " +
		"\"otelcgrpc/client.BeforeNewClient\")\n}\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte(source), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/t\n\ngo 1.27\n"), 0o600))
	must(nil, "git", "init", "-q")
	must(nil, "git", "add", "main.go", "go.mod")
	commit("first")

	target := []string{"GOOS=windows", "GOARCH=arm64"}
	program := filepath.Join(prebuilt, "ksail-windows-arm64")
	must(target, "go", "build", "-buildvcs=true", "-o", program, ".")

	take := func(goarch string) (string, error) {
		return run(
			[]string{"GOOS=windows", "GOARCH=" + goarch, "KSAIL_PREBUILT_DIR=" + prebuilt},
			"bash", wrapper, "build", "-o", filepath.Join(t.TempDir(), "ksail.exe"), ".",
		)
	}

	output, err := take("arm64")
	require.NoError(t, err, output)

	_, err = take("amd64")
	require.Error(t, err, "a platform without a program must stop the release")

	require.NoError(t, os.Link(program, filepath.Join(prebuilt, "ksail-windows-amd64")))
	output, err = take("amd64")
	require.Error(t, err)
	assert.Contains(t, output, "was not built with GOARCH=amd64")

	commit("second")

	output, err = take("arm64")
	require.Error(t, err)
	assert.Contains(t, output, "was not built with vcs.revision=")
}
