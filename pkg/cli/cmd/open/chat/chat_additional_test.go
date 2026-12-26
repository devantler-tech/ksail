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

// TestValidatePathAccessRefusesEveryShape covers the ways a tool call can carry a path besides plain
// text at the top level.
func TestValidatePathAccessRefusesEveryShape(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	inside := filepath.Join(root, "assets")

	for name, args := range map[string]map[string]any{
		"list":                   {"bootstrap-assets": []any{inside, "/etc"}},
		"nested object":          {"input": map[string]any{"path": "/etc"}},
		"object in a list":       {"edits": []any{map[string]any{"file": "/etc"}}},
		"flag with equals sign":  {"args": []any{"x", "--bootstrap-assets=/etc"}},
		"flag and next word":     {"args": []any{"--bootstrap-assets", "/etc"}},
		"kubectl file":           {"filename": "/etc"},
		"several files":          {"filename": inside + ",/etc"},
		"name and file":          {"args": []any{"--from-file=name=/etc"}},
		"short flag and word":    {"args": []any{"-f", "/etc"}},
		"short flag with value":  {"args": []any{"-f/etc"}},
		"short flag with equals": {"args": []any{"-f=/etc"}},
		"short flags together":   {"args": []any{"-Rf", "/etc"}},
		"short flags and value":  {"args": []any{"-if/etc"}},
		"short kustomize flag":   {"args": []any{"-k", "/etc"}},
		"output to a file":       {"args": []any{"-o", "/etc"}},
		"flag after two dashes":  {"args": []any{"--name", "--", "--path=/etc"}},
		"plain argument":         {"args": []any{"/etc"}},
		"plain after a flag":     {"args": []any{"--force", "/etc"}},
		"plain after two dashes": {"args": []any{"--", "/etc"}},
		"quoted value":           {"filename": `"/etc"`},
		"quoted name and file":   {"args": []any{`--from-file="name=/etc"`}},
		"file address":           {"kustomize": "file:///etc"},
		"file address in args":   {"args": []any{"FILE:///etc"}},
		"certificate file":       {"oidc-ca-file": "/etc"},
		"old input flag":         {"args": []any{"--input=/etc"}},
		"old short input flag":   {"args": []any{"-i/etc"}},
		"after a kubeconfig":     {"args": []any{"--kubeconfig", "/tmp", "/etc"}},
		"kubeconfig as a value":  {"args": []any{"--name", "--kubeconfig", "/etc"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := chat.GetValidatePathAccess()(
				copilot.PreToolUseHookInput{ToolArgs: args}, root,
			)
			require.NoError(t, err)
			require.NotNil(t, output)
			assert.Equal(t, "deny", output.PermissionDecision)
			assert.Contains(t, output.PermissionDecisionReason, `"/etc"`)
		})
	}
}

// TestValidatePathAccessAllowsEveryShape covers paths inside the project, and values that look like
// paths but are not files of this computer.
func TestValidatePathAccessAllowsEveryShape(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// The letter before the last slash is also a short flag.
	inside := filepath.Join(root, "work", "assets")
	require.NoError(t, os.Mkdir(filepath.Dir(inside), 0o750))

	for name, args := range map[string]map[string]any{
		"inside: short flag":     {"args": []any{"-f", inside, "-f" + inside, "-f=" + inside}},
		"standard input":         {"filename": "-", "args": []any{"-f", "-"}},
		"address":                {"args": []any{"-f", "https://example.com/a.yaml"}},
		"output format":          {"args": []any{"-o", "jsonpath={..image}", "-ojson"}},
		"other short flags":      {"args": []any{"logs", "-f", "pod/web", "-nflux"}},
		"kubeconfig":             {"kubeconfig": "/etc", "args": []any{"--kubeconfig=/etc"}},
		"inside: list":           {"bootstrap-assets": []any{inside}},
		"inside: nested object":  {"input": map[string]any{"path": inside}},
		"inside: flag":           {"args": []any{"--path=" + inside, "--path"}},
		"other flag":             {"args": []any{"--message=/etc", inside}},
		"inside: plain":          {"args": []any{inside, "k8s", "pod/web", "oci://example.com/a"}},
		"inside: kubeconfig":     {"args": []any{"web", "--kubeconfig", "/etc"}},
		"input text":             {"input": "/etc"},
		"object under path name": {"target": map[string]any{"name": "/etc"}},
		"numbers and nothing":    {"args": []any{1, nil}, "path": []any{nil, 2, ""}},
		"inside: file address":   {"kustomize": "file://" + inside},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := chat.GetValidatePathAccess()(
				copilot.PreToolUseHookInput{ToolArgs: args}, root,
			)
			require.NoError(t, err)
			assert.Nil(t, output)
		})
	}
}

// TestValidatePathAccessReadsTheTextAsWritten runs in the project directory, as the chat does. "file:"
// and "~" can be part of an ordinary name.
//
//nolint:paralleltest // t.Chdir changes the working directory of the whole process.
func TestValidatePathAccessReadsTheTextAsWritten(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Symlink("/etc", "~"))
	require.NoError(t, os.Mkdir("assets", 0o750))

	for name, args := range map[string]map[string]any{
		"path":              {"path": "/etc/file:x"},
		"path that climbs":  {"path": "/etc/file:x/../y"},
		"climbs in args":    {"args": []any{"/etc/hosts/file:assets/.."}},
		"address with ref":  {"kustomize": "file:///etc?ref=file:a"},
		"file flag":         {"filename": "/etc/file:x"},
		"plain argument":    {"args": []any{"/etc/file:x"}},
		"two addresses":     {"args": []any{"file:///etc/file:x"}},
		"relative address":  {"kustomize": "file:../x"},
		"link called tilde": {"path": "~/x"},
		"old input flag":    {"args": []any{"-i", "--kubeconfig", "/etc/x"}},
	} {
		output, err := chat.GetValidatePathAccess()(
			copilot.PreToolUseHookInput{ToolArgs: args}, root,
		)
		require.NoError(t, err)
		assert.NotNil(t, output, name)
	}

	for name, args := range map[string]map[string]any{
		"path":             {"path": "assets/file:x"},
		"relative address": {"kustomize": "file:assets/x"},
		"plain argument":   {"args": []any{"assets/x"}},
	} {
		output, err := chat.GetValidatePathAccess()(
			copilot.PreToolUseHookInput{ToolArgs: args}, root,
		)
		require.NoError(t, err)
		assert.Nil(t, output, name)
	}
}

// After "--", a command that runs in a container names files of that container.
func TestValidatePathAccessSkipsOnlyContainerCommands(t *testing.T) {
	t.Parallel()

	const read, write = "workload_read", "workload_write"

	for name, test := range map[string]struct {
		tool, command string
		words         []any
		deny          bool
	}{
		"exec":                {write, "exec", []any{"web", "-it", "--", "tail", "-f", "/etc"}, false},
		"generated job":       {read, "gen_job", []any{"x", "--image=a", "--", "/etc"}, false},
		"file before":         {write, "exec", []any{"-f", "/etc", "--", "ls"}, true},
		"dashes as a value":   {write, "exec", []any{"-n", "--", "-f", "/etc"}, true},
		"other command":       {write, "import", []any{"--", "/etc"}, true},
		"other tool":          {"cluster_write", "exec", []any{"--", "/etc"}, true},
		"tool without a name": {"", "exec", []any{"--", "/etc"}, true},
		"kubeconfig word":     {read, "scan", []any{"--", "a", "--kubeconfig", "/etc"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A tool that does not know the key of the other one ignores it.
			output, err := chat.GetValidatePathAccess()(copilot.PreToolUseHookInput{
				ToolName: test.tool,
				ToolArgs: map[string]any{
					"command": "backup", "workload_command": test.command, "args": test.words,
				},
			}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, test.deny, output != nil)
		})
	}
}

// Percent signs in the address of a file must not hide the way out of the project.
func TestValidatePathAccessDecodesAFileAddress(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	output, err := chat.GetValidatePathAccess()(copilot.PreToolUseHookInput{
		ToolArgs: map[string]any{"kustomize": "file://" + root + "/%2e%2e/other"},
	}, root)
	require.NoError(t, err)
	require.NotNil(t, output)
	assert.Equal(t, "deny", output.PermissionDecision)
}

// A tilde stands for the home directory, in a file argument and in a plain one.
func TestValidatePathAccessReadsTheHomeDirectory(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	for _, args := range []map[string]any{
		{"schema-location": "~/schemas"},
		{"schema-location": []any{"default", "~/schemas"}},
		{"args": []any{"~/schemas"}},
		{"path": "~/schemas"},
	} {
		output, err := chat.GetValidatePathAccess()(
			copilot.PreToolUseHookInput{ToolArgs: args}, t.TempDir(),
		)
		require.NoError(t, err)
		require.NotNil(t, output)
		assert.Contains(t, output.PermissionDecisionReason, filepath.Join(home, "schemas"))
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
