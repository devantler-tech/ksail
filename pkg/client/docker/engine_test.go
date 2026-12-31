package docker_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetDockerClient(t *testing.T) {
	t.Parallel()

	client, err := docker.GetDockerClient()
	if err != nil {
		if client != nil {
			t.Fatalf("expected nil client on error, got %v", client)
		}

		return
	}

	if client == nil {
		t.Fatalf("expected client when no error returned")
	}
}

func TestGetDockerClient_InvalidEnv(t *testing.T) {
	t.Setenv("DOCKER_HOST", "://")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	client, err := docker.GetDockerClient()
	if err == nil {
		t.Fatal("expected error for malformed DOCKER_HOST")
	}

	if client != nil {
		t.Fatalf("expected nil client when creation fails, got %v", client)
	}
}

//nolint:paralleltest // subtests set the process environment.
func TestCLIHasServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker CLI fixture requires a POSIX shell")
	}

	const probe = `#!/bin/sh
[ "$DOCKER_CONTEXT" = ksail-test-context ] || exit 2
[ "$#" -eq 3 ] && [ "$1" = version ] && [ "$2" = --format ] && [ "$3" = '{{.Server.Version}}' ] || exit 2
`

	for _, testCase := range []struct {
		name     string
		response string
		want     bool
	}{
		{name: "server version", response: `printf '27.1.1\n'`, want: true},
		{name: "blank server version", response: `printf ' \n\t'`},
		{name: "failed command", response: `printf '27.1.1\n'; exit 1`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			binDir := t.TempDir()
			t.Setenv("PATH", binDir)
			t.Setenv("DOCKER_CONTEXT", "ksail-test-context")

			require.NoError(
				t,
				//nolint:gosec // Owner execute is required for the fixture.
				os.WriteFile(filepath.Join(binDir, "docker"), []byte(probe+testCase.response+"\n"), 0o700),
			)

			assert.Equal(t, testCase.want, docker.CLIHasServer(t.Context()))
		})
	}
}
