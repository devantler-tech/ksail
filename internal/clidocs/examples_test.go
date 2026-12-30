package clidocs_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/clidocs"
	"github.com/stretchr/testify/require"
)

func TestExamples(t *testing.T) {
	t.Parallel()

	const text = "ksail cluster list && ksail cluster bad-command --oops\n" +
		"  run: ksail   project init  --bad-flag=foo | ksail workload get pods\n" +
		"KEY='two words' ENV=local ksail open chat --model test\n" +
		"Use 'ksail workload validate' to check manifests.\n" +
		"  - run: \"ksail cluster list --provider Docker\"\n" +
		"$ ./ksail workload edit --editor \"code --wait\" \\\n  deployment/example\n" +
		"See `ksail --config ksail.yaml cluster info` and `ksail --version`.\n"

	require.Equal(t, [][]string{
		{"cluster", "list"},
		{"cluster", "bad-command", "--oops"},
		{"project", "init", "--bad-flag=foo"},
		{"workload", "get", "pods"},
		{"open", "chat", "--model", "test"},
		{"workload", "validate"},
		{"cluster", "list", "--provider", "Docker"},
		{"workload", "edit", "--editor", "value", "deployment/example"},
		{"--config", "ksail.yaml", "cluster", "info"},
		{"--version"},
	}, clidocs.Examples(text))
}
