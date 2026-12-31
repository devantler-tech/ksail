package kindprovisioner_test

import (
	"fmt"
	"strings"
	"testing"

	cmdrunner "github.com/devantler-tech/ksail/v7/pkg/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kinderrors "sigs.k8s.io/kind/pkg/errors"
	kindexec "sigs.k8s.io/kind/pkg/exec"
)

func TestCreateReportsSafeBootstrapDiagnostic(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		output string
		want   string
	}{
		{name: "dns", output: "lookup private.example: no such host", want: "dns-resolution"},
		{name: "tls", output: "x509: certificate is valid for private.example", want: "tls-verification"},
		{name: "timeout", output: "context deadline exceeded", want: "deadline"},
		{name: "refused", output: "dial tcp: connection refused", want: "connection-refused"},
		{name: "signature", output: "could not find a JWS signature", want: "bootstrap-signature"},
		{name: "unknown", output: "opaque upstream failure", want: "unclassified"},
		{
			name:   "bounded tail",
			output: strings.Repeat("x", 100_000) + "\ncontext deadline exceeded",
			want:   "deadline",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provisioner, _, runner := newProvisionerForTest(t)
			upstream := &kindexec.RunError{
				Command: []string{"docker", "exec", "worker", "kubeadm", "join"},
				Output:  []byte("sensitive-bootstrap-material\n" + testCase.output),
				Inner:   errCreateClusterFailed,
			}
			runner.On("Run").Return(
				cmdrunner.CommandResult{},
				fmt.Errorf("wrapped: %w", kinderrors.Wrap(upstream, "native Kind wrapper")),
			)

			err := provisioner.Create(t.Context(), "diagnostic-test")

			require.ErrorContains(t, err, "bootstrap diagnostics: "+testCase.want)
			assert.NotContains(t, err.Error(), "sensitive-bootstrap-material")
			assert.NotContains(t, err.Error(), "private.example")
			assert.Less(t, len(err.Error()), 1_000)

			var retained *kindexec.RunError

			require.ErrorAs(t, err, &retained, "retain the original typed failure")
			assert.Same(t, upstream, retained)
		})
	}
}

// A deadline alone does not say what kubeadm waited for.
func TestCreateNamesTheKubeadmStageThatFailed(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		output string
		want   string
	}{
		{
			name: "API server never healthy",
			output: "[control-plane-check] kube-scheduler is healthy after 2s\n" +
				"[control-plane-check] kube-apiserver is not healthy after 4m0s\n" +
				"error: error execution phase wait-control-plane: context deadline exceeded",
			want: "deadline, wait-control-plane-stage, kube-apiserver-unhealthy",
		},
		{
			name:   "stage inside a stage",
			output: "error execution phase addon/coredns: Post \"https://private.example:6443\": context deadline exceeded",
			want:   "deadline, addon-stage",
		},
		{
			name:   "stage whose name starts with another one",
			output: "error execution phase control-plane-join/etcd: failed",
			want:   "control-plane-join-stage",
		},
		{
			name:   "unknown stage",
			output: "error execution phase private.example: failed",
			want:   "unclassified",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provisioner, _, runner := newProvisionerForTest(t)
			runner.On("Run").Return(cmdrunner.CommandResult{}, &kindexec.RunError{
				Command: []string{"docker", "exec", "node", "kubeadm", "init"},
				Output:  []byte(testCase.output),
				Inner:   errCreateClusterFailed,
			})

			err := provisioner.Create(t.Context(), "diagnostic-test")

			require.ErrorContains(t, err, "(bootstrap diagnostics: "+testCase.want+")")
			assert.NotContains(t, err.Error(), "private.example")
		})
	}
}

// Kind asks Docker about its nodes too. A node that is gone needs another repair than a
// Docker that cannot be reached.
func TestCreateTellsAMissingNodeFromAnUnreachableDocker(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "node gone",
			output: "Error: No such object: nested-vanilla-control-plane",
			want:   "node-missing",
		},
		{
			name:   "node stopped",
			output: "Error response from daemon: container 0123 is not running",
			want:   "node-stopped",
		},
		{
			name:   "docker gone",
			output: "Cannot connect to the Docker daemon at tcp://private.example:2375. Is the docker daemon running?",
			want:   "docker-unreachable",
		},
		{
			name:   "docker gone, newer client",
			output: "failed to connect to the docker API at tcp://private.example:2375",
			want:   "docker-unreachable",
		},
		{
			name:   "connection lost",
			output: "error during connect: Get \"http://private.example/json\": unexpected EOF",
			want:   "docker-unreachable, connection-lost",
		},
		{
			name:   "two signs of the same cause",
			output: "error during connect: Cannot connect to the Docker daemon at tcp://private.example:2375.",
			want:   "docker-unreachable",
		},
		{name: "nothing printed", output: "", want: "unclassified"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provisioner, _, runner := newProvisionerForTest(t)
			runner.On("Run").Return(cmdrunner.CommandResult{}, &kindexec.RunError{
				Command: []string{"docker", "inspect", "worker"},
				Output:  []byte(testCase.output),
				Inner:   errCreateClusterFailed,
			})

			err := provisioner.Create(t.Context(), "diagnostic-test")

			require.ErrorContains(t, err, "(bootstrap diagnostics: "+testCase.want+")")
			assert.NotContains(t, err.Error(), "private.example")
		})
	}
}
