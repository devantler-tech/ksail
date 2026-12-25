package chat_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/open/chat"
	"github.com/devantler-tech/ksail/v7/pkg/toolgen"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsExitCommand verifies that all exit commands are recognised.
func TestIsExitCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input    string
		expected bool
	}{
		{"exit", true},
		{"Exit", true},
		{"EXIT", true},
		{"quit", true},
		{"Quit", true},
		{"q", true},
		{"Q", true},
		{"/exit", true},
		{"/quit", true},
		{"/Exit", true},
		{"/Quit", true},
		{"hello", false},
		{"", false},
		{"exits", false},
		{"quitting", false},
	}

	isExit := chat.GetIsExitCommand()

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.expected, isExit(tc.input))
		})
	}
}

// TestGetToolName verifies tool name extraction from session events.
func TestGetToolName(t *testing.T) {
	t.Parallel()

	getToolName := chat.GetToolNameFn()

	t.Run("returns tool name when present", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{
			Data: &copilot.ToolExecutionStartData{
				ToolName: "my-tool",
			},
		}

		assert.Equal(t, "my-tool", getToolName(event))
	})

	t.Run("returns unknown when nil", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{}

		assert.Equal(t, "unknown", getToolName(event))
	})
}

// TestFormatArgsMap verifies argument formatting.
func TestFormatArgsMap(t *testing.T) {
	t.Parallel()

	formatArgs := chat.GetFormatArgsMap()

	t.Run("empty map returns empty string", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, formatArgs(nil))
		assert.Empty(t, formatArgs(map[string]any{}))
	})

	t.Run("single arg formatted", func(t *testing.T) {
		t.Parallel()

		result := formatArgs(map[string]any{"name": "test"})
		assert.Equal(t, "name=test", result)
	})

	t.Run("multiple args sorted", func(t *testing.T) {
		t.Parallel()

		result := formatArgs(map[string]any{
			"zzz":  "last",
			"aaa":  "first",
			"name": "middle",
		})
		assert.Equal(t, "aaa=first, name=middle, zzz=last", result)
	})
}

// TestGetToolArgs verifies tool arguments extraction from session events.
func TestGetToolArgs(t *testing.T) {
	t.Parallel()

	getToolArgs := chat.GetToolArgsFn()

	t.Run("nil arguments returns empty", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{}
		assert.Empty(t, getToolArgs(event))
	})

	t.Run("non-map arguments returns empty", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{
			Data: &copilot.ToolExecutionStartData{Arguments: "string-arg"},
		}
		assert.Empty(t, getToolArgs(event))
	})

	t.Run("empty map returns empty", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{
			Data: &copilot.ToolExecutionStartData{Arguments: map[string]any{}},
		}
		assert.Empty(t, getToolArgs(event))
	})

	t.Run("map args formatted with parentheses", func(t *testing.T) {
		t.Parallel()

		event := copilot.SessionEvent{
			Data: &copilot.ToolExecutionStartData{
				Arguments: map[string]any{"name": "cluster"},
			},
		}
		result := getToolArgs(event)
		assert.Equal(t, " (name=cluster)", result)
	})
}

// TestInjectConfirmFlags verifies confirmation-skip flag injection.
func TestInjectConfirmFlags(t *testing.T) {
	t.Parallel()

	injectConfirm := chat.GetInjectConfirmFlags()

	t.Run("injects flags into existing args", func(t *testing.T) {
		t.Parallel()

		invocation := copilot.ToolInvocation{
			Arguments: map[string]any{"name": "test"},
		}
		result := injectConfirm(invocation, []string{forceFlagName})
		args, ok := result.Arguments.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, args[forceFlagName])
		assert.Equal(t, "test", args["name"])
	})

	t.Run("injects flags into nil args", func(t *testing.T) {
		t.Parallel()

		invocation := copilot.ToolInvocation{Arguments: nil}
		result := injectConfirm(invocation, []string{forceFlagName})
		args, ok := result.Arguments.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, args[forceFlagName])
	})

	t.Run("injects flags into non-map args", func(t *testing.T) {
		t.Parallel()

		invocation := copilot.ToolInvocation{Arguments: "string"}
		result := injectConfirm(invocation, []string{forceFlagName})
		args, ok := result.Arguments.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, args[forceFlagName])
	})

	t.Run("no flags leaves invocation untouched", func(t *testing.T) {
		t.Parallel()

		invocation := copilot.ToolInvocation{
			Arguments: map[string]any{"name": "test"},
		}
		result := injectConfirm(invocation, nil)
		args, ok := result.Arguments.(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, args, forceFlagName)
		assert.Equal(t, "test", args["name"])
	})
}

// TestConfirmFlagsForInvocation verifies annotation-based confirm-flag resolution.
//
//nolint:funlen // table-driven test
func TestConfirmFlagsForInvocation(t *testing.T) {
	t.Parallel()

	confirmFlagsFor := chat.GetConfirmFlagsForInvocation()

	consolidatedTool := toolgen.ToolDefinition{
		Name:            clusterWriteTool,
		IsConsolidated:  true,
		SubcommandParam: clusterCommandParam,
		Subcommands: map[string]*toolgen.SubcommandDef{
			deleteSubcommand: {
				Name: deleteSubcommand,
				Flags: map[string]*toolgen.FlagDef{
					forceFlagName: {Name: forceFlagName, Type: booleanTypeName, ConfirmFlag: true},
				},
			},
			initSubcommand: {
				Name: initSubcommand,
				Flags: map[string]*toolgen.FlagDef{
					// init's force means "overwrite files" — not annotated.
					forceFlagName: {Name: forceFlagName, Type: booleanTypeName},
				},
			},
		},
	}

	tests := []struct {
		name     string
		metadata map[string]toolgen.ToolDefinition
		toolName string
		args     any
		expected []string
	}{
		{
			name:     "nil metadata returns none",
			metadata: nil,
			toolName: "tool",
			args:     map[string]any{},
			expected: nil,
		},
		{
			name:     "missing tool returns none",
			metadata: map[string]toolgen.ToolDefinition{},
			toolName: "missing",
			args:     map[string]any{},
			expected: nil,
		},
		{
			name: "non-consolidated tool returns its confirm flags",
			metadata: map[string]toolgen.ToolDefinition{
				"tool": {Name: "tool", ConfirmFlags: []string{forceFlagName}},
			},
			toolName: "tool",
			args:     map[string]any{},
			expected: []string{forceFlagName},
		},
		{
			name: "non-consolidated tool without confirm flags returns none",
			metadata: map[string]toolgen.ToolDefinition{
				"tool": {Name: "tool"},
			},
			toolName: "tool",
			args:     map[string]any{},
			expected: nil,
		},
		{
			name:     "consolidated tool resolves per subcommand",
			metadata: map[string]toolgen.ToolDefinition{clusterWriteTool: consolidatedTool},
			toolName: clusterWriteTool,
			args:     map[string]any{clusterCommandParam: deleteSubcommand},
			expected: []string{forceFlagName},
		},
		{
			name:     "consolidated tool skips unannotated subcommand flag",
			metadata: map[string]toolgen.ToolDefinition{clusterWriteTool: consolidatedTool},
			toolName: clusterWriteTool,
			args:     map[string]any{clusterCommandParam: initSubcommand},
			expected: nil,
		},
		{
			name:     "consolidated tool without subcommand param returns none",
			metadata: map[string]toolgen.ToolDefinition{clusterWriteTool: consolidatedTool},
			toolName: clusterWriteTool,
			args:     "not-a-map",
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			invocation := copilot.ToolInvocation{Arguments: tc.args}
			assert.Equal(t, tc.expected, confirmFlagsFor(tc.metadata, tc.toolName, invocation))
		})
	}
}

// TestValidatePathAccess verifies path sandboxing logic.
//
//nolint:funlen // Table-driven test coverage is naturally long.
func TestValidatePathAccess(t *testing.T) {
	t.Parallel()

	validate := chat.GetValidatePathAccess()
	root := t.TempDir()

	// Create a file in the root to make paths resolvable
	innerDir := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(innerDir, 0o750))

	t.Run("empty root allows everything", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"path": "/etc/passwd"},
		}
		output, err := validate(input, "")
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("no args returns nil", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{ToolArgs: nil}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("non-map args returns nil", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{ToolArgs: "string"}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("empty args returns nil", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{ToolArgs: map[string]any{}}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("path within root allowed", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"path": filepath.Join(root, "sub", "file.txt")},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("path outside root denied", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"path": "/etc/passwd"},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		require.NotNil(t, output)
		assert.Equal(t, "deny", output.PermissionDecision)
		assert.Contains(t, output.PermissionDecisionReason, "outside the project directory")
	})

	t.Run("filePath key also checked", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"filePath": "/etc/passwd"},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		require.NotNil(t, output)
		assert.Equal(t, "deny", output.PermissionDecision)
	})

	t.Run("bootstrap asset directory also checked", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"command": "create", "bootstrap-assets": "/etc"},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		require.NotNil(t, output)
		assert.Equal(t, "deny", output.PermissionDecision)
	})

	t.Run("non-path args ignored", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"name": "test"},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("empty path value ignored", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"path": ""},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})

	t.Run("non-string path value ignored", func(t *testing.T) {
		t.Parallel()

		input := copilot.PreToolUseHookInput{
			ToolArgs: map[string]any{"path": 42},
		}
		output, err := validate(input, root)
		require.NoError(t, err)
		assert.Nil(t, output)
	})
}

// TestValidatePathAccessChecksEveryShape covers the ways a tool call can carry a path besides
// plain text at the top level.
func TestValidatePathAccessChecksEveryShape(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	inside := filepath.Join(root, "assets")

	for name, test := range map[string]struct {
		args map[string]any
		deny bool
	}{
		"list":                   {map[string]any{"bootstrap-assets": []any{inside, "/etc"}}, true},
		"nested object":          {map[string]any{"input": map[string]any{"path": "/etc"}}, true},
		"object in a list":       {map[string]any{"edits": []any{map[string]any{"file": "/etc"}}}, true},
		"flag with equals sign":  {map[string]any{"args": []any{"x", "--bootstrap-assets=/etc"}}, true},
		"flag and next word":     {map[string]any{"args": []any{"--bootstrap-assets", "/etc"}}, true},
		"kubectl file":           {map[string]any{"filename": "/etc"}, true},
		"several files":          {map[string]any{"filename": inside + ",/etc"}, true},
		"name and file":          {map[string]any{"args": []any{"--from-file=name=/etc"}}, true},
		"short flag and word":    {map[string]any{"args": []any{"-f", "/etc"}}, true},
		"short flag with value":  {map[string]any{"args": []any{"-f/etc"}}, true},
		"short flag with equals": {map[string]any{"args": []any{"-f=/etc"}}, true},
		"short flags together":   {map[string]any{"args": []any{"-Rf", "/etc"}}, true},
		"short kustomize flag":   {map[string]any{"args": []any{"-k", "/etc"}}, true},
		"output to a file":       {map[string]any{"args": []any{"-o", "/etc"}}, true},
		"inside: short flag":     {map[string]any{"args": []any{"-f", inside, "-f" + inside}}, false},
		"standard input":         {map[string]any{"filename": "-", "args": []any{"-f", "-"}}, false},
		"address":                {map[string]any{"args": []any{"-f", "https://example.com/a.yaml"}}, false},
		"output format":          {map[string]any{"args": []any{"-o", "jsonpath={..image}", "-ojson"}}, false},
		"other short flags":      {map[string]any{"args": []any{"logs", "-f", "pod/web", "-nflux"}}, false},
		"kubeconfig":             {map[string]any{"kubeconfig": "/etc", "args": []any{"--kubeconfig=/etc"}}, false},
		"flag after two dashes":  {map[string]any{"args": []any{"--name", "--", "--path=/etc"}}, true},
		"inside: list":           {map[string]any{"bootstrap-assets": []any{inside}}, false},
		"inside: nested object":  {map[string]any{"input": map[string]any{"path": inside}}, false},
		"inside: flag":           {map[string]any{"args": []any{"--path=" + inside, "--path"}}, false},
		"other flag":             {map[string]any{"args": []any{"--message=/etc", "/etc"}}, false},
		"object under path name": {map[string]any{"target": map[string]any{"name": "/etc"}}, false},
		"numbers and nothing":    {map[string]any{"args": []any{1, nil}, "path": []any{nil, 2, ""}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := chat.GetValidatePathAccess()(
				copilot.PreToolUseHookInput{ToolArgs: test.args}, root,
			)
			require.NoError(t, err)

			if !test.deny {
				assert.Nil(t, output)

				return
			}

			require.NotNil(t, output)
			assert.Equal(t, "deny", output.PermissionDecision)
			assert.Contains(t, output.PermissionDecisionReason, `"/etc"`)
		})
	}
}

// TestBuildPreToolUseHook verifies that the hook builder creates a working hook.
func TestBuildPreToolUseHook(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	hook := chat.BuildPreToolUseHook(root)

	require.NotNil(t, hook)

	// Test that the hook denies outside paths
	input := copilot.PreToolUseHookInput{
		ToolArgs: map[string]any{"path": "/etc/passwd"},
	}
	output, err := hook(input, copilot.HookInvocation{})
	require.NoError(t, err)
	require.NotNil(t, output)
	assert.Equal(t, "deny", output.PermissionDecision)
}
