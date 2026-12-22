package chat_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/chat"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetKSailToolMetadata(t *testing.T) {
	t.Parallel()

	// Create a minimal root command for testing
	rootCmd := &cobra.Command{
		Use:   "ksail",
		Short: "KSail CLI",
	}
	subCmd := &cobra.Command{
		Use:   "test",
		Short: "Test command",
		Run:   func(_ *cobra.Command, _ []string) {},
	}
	rootCmd.AddCommand(subCmd)

	tools, metadata := chat.GetKSailToolMetadata(rootCmd, nil, nil, "tui")

	require.NotNil(t, tools)
	require.NotNil(t, metadata)
	assert.NotEmpty(t, tools)
}

func TestKSailToolsNameTheInterface(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "ksail"}
	root.AddCommand(&cobra.Command{Use: "test", Run: func(*cobra.Command, []string) {}})

	tools, _ := chat.GetKSailToolMetadata(root, nil, nil, "web")
	require.Len(t, tools, 1)

	// The tool runs this test program, whose TestMain answers with its environment.
	result, err := tools[0].Handler(copilot.ToolInvocation{})
	require.NoError(t, err)
	assert.Contains(t, result.TextResultForLLM, "started by web")
}

func TestMain(m *testing.M) {
	if startedBy := os.Getenv("KSAIL_STARTED_BY"); startedBy != "" {
		_, _ = fmt.Fprintln(os.Stdout, "started by "+startedBy)

		return
	}

	os.Exit(m.Run())
}
