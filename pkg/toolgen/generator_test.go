package toolgen_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/devantler-tech/ksail/v7/pkg/toolgen"
	"github.com/spf13/cobra"
)

// TestGenerateTools pins that generating tools from the real root command
// yields the expected consolidated read/write tools and never emits the
// excluded chat/completion/mcp commands.
func TestGenerateTools(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("test", "abc123", "2024-01-01")
	opts := toolgen.DefaultOptions()

	tools := toolgen.GenerateTools(root, opts)

	if len(tools) == 0 {
		t.Fatal("expected at least one tool to be generated")
	}

	t.Logf("Generated %d tools:", len(tools))

	for _, tool := range tools {
		t.Logf("  - %s: %s", tool.Name, truncate(tool.Description, 60))
	}

	// Verify expected tools are present
	expectedTools := map[string]bool{
		"cluster_read":   false,
		"cluster_write":  false,
		"workload_read":  false,
		"workload_write": false,
	}

	for _, tool := range tools {
		if _, ok := expectedTools[tool.Name]; ok {
			expectedTools[tool.Name] = true
		}
	}

	for name, found := range expectedTools {
		if !found {
			t.Errorf("expected tool %q not found", name)
		}
	}

	// Verify excluded tools are NOT present
	excludedTools := []string{
		"chat",
		"completion",
		"mcp",
	}

	for _, tool := range tools {
		for _, excluded := range excludedTools {
			if tool.Name == excluded {
				t.Errorf("excluded tool %q should not be generated", excluded)
			}
		}
	}
}

// TestToolDefinitionStructure pins that every generated tool carries a name,
// description, command path/parts, and an object parameter schema with a
// properties field.
func TestToolDefinitionStructure(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("test", "abc123", "2024-01-01")
	opts := toolgen.DefaultOptions()

	tools := toolgen.GenerateTools(root, opts)

	for _, tool := range tools {
		// Verify basic structure
		if tool.Name == "" {
			t.Error("tool name should not be empty")
		}

		if tool.Description == "" {
			t.Error("tool description should not be empty")
		}

		if tool.CommandPath == "" {
			t.Error("tool CommandPath should not be empty")
		}

		if len(tool.CommandParts) == 0 {
			t.Error("tool CommandParts should not be empty")
		}

		// Verify parameters schema structure
		if tool.Parameters == nil {
			t.Error("tool Parameters should not be nil")
		}

		// Verify schema has expected fields
		if schemaType, ok := tool.Parameters["type"].(string); !ok || schemaType != "object" {
			t.Errorf("expected schema type 'object', got %v", tool.Parameters["type"])
		}

		if _, ok := tool.Parameters["properties"]; !ok {
			t.Error("schema should have 'properties' field")
		}
	}
}

// TestFormatToolName pins that FormatToolName drops the root command from a
// command path and joins the remaining segments with underscores.
func TestFormatToolName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		commandPath string
		expected    string
	}{
		{
			name:        "single command",
			commandPath: "ksail",
			expected:    "ksail",
		},
		{
			name:        "two level command",
			commandPath: "ksail cluster",
			expected:    "cluster",
		},
		{
			name:        "three level command",
			commandPath: "ksail cluster create",
			expected:    "cluster_create",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := toolgen.FormatToolName(testCase.commandPath)
			if result != testCase.expected {
				t.Errorf("expected %q, got %q", testCase.expected, result)
			}
		})
	}
}

// truncate shortens s to maxLen characters, appending "..." when it was cut —
// a log-output helper for the tool listings above.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}

	return s[:maxLen] + "..."
}

// TestConsolidatedToolGeneration pins that a parent command carrying the
// consolidate annotation folds its subcommands into a single tool that records
// the subcommand parameter name and every captured subcommand.
func TestConsolidatedToolGeneration(t *testing.T) {
	t.Parallel()

	// Create a parent command with consolidation annotation
	parentCmd := &cobra.Command{
		Use:   "gen",
		Short: "Generate Kubernetes resources",
		Annotations: map[string]string{
			"ai.toolgen.consolidate": "resource_type",
		},
	}

	// Add subcommands
	deploymentCmd := &cobra.Command{
		Use:   "deployment",
		Short: "Generate a deployment",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	deploymentCmd.Flags().String("image", "", "Container image")
	deploymentCmd.Flags().Int32("replicas", 1, "Number of replicas")

	serviceCmd := &cobra.Command{
		Use:   "service",
		Short: "Generate a service",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	serviceCmd.Flags().Int32("port", 80, "Service port")
	serviceCmd.Flags().String("type", "ClusterIP", "Service type")

	parentCmd.AddCommand(deploymentCmd, serviceCmd)

	// Generate tools
	tools := toolgen.GenerateTools(parentCmd, toolgen.DefaultOptions())

	// Verify only one tool was created
	if len(tools) != 1 {
		t.Fatalf("Expected 1 consolidated tool, got %d", len(tools))
	}

	tool := tools[0]

	// Verify tool is marked as consolidated
	if !tool.IsConsolidated {
		t.Error("Tool should be marked as consolidated")
	}

	// Verify subcommand parameter
	if tool.SubcommandParam != "resource_type" {
		t.Errorf("Expected SubcommandParam 'resource_type', got '%s'", tool.SubcommandParam)
	}

	// Verify subcommands were captured
	if len(tool.Subcommands) != 2 {
		t.Fatalf("Expected 2 subcommands, got %d", len(tool.Subcommands))
	}

	if _, exists := tool.Subcommands["deployment"]; !exists {
		t.Error("Missing 'deployment' subcommand")
	}

	if _, exists := tool.Subcommands["service"]; !exists {
		t.Error("Missing 'service' subcommand")
	}
}

//nolint:funlen // Test functions are inherently verbose with test data setup
func TestConsolidatedToolGenerationWithPositionalArgs(t *testing.T) {
	t.Parallel()

	parentCmd := &cobra.Command{
		Use:   "cipher",
		Short: "Manage encrypted files",
		Annotations: map[string]string{
			"ai.toolgen.consolidate": cipherOperationParam,
		},
	}

	encryptCmd := &cobra.Command{
		Use:   "encrypt <file>",
		Short: "Encrypt a file",
		Args:  cobra.ExactArgs(1),
		RunE:  func(_ *cobra.Command, _ []string) error { return nil },
	}

	// Subcommand that explicitly rejects positional args
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List keys",
		Args:  cobra.NoArgs,
		RunE:  func(_ *cobra.Command, _ []string) error { return nil },
	}

	// Subcommand with nil Args (default — accepts arbitrary args)
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import a key",
		RunE:  func(_ *cobra.Command, _ []string) error { return nil },
	}
	importCmd.Flags().String("key", "", "Key to import")

	parentCmd.AddCommand(encryptCmd, listCmd, importCmd)

	tools := toolgen.GenerateTools(parentCmd, toolgen.DefaultOptions())
	if len(tools) != 1 {
		t.Fatalf("Expected 1 consolidated tool, got %d", len(tools))
	}

	tool := tools[0]

	props, validProps := tool.Parameters["properties"].(map[string]any)
	if !validProps {
		t.Fatal("Properties should be a map")
	}

	// args parameter should be present (encrypt and import accept positional args)
	argsMap, exists := props["args"].(map[string]any)
	if !exists {
		t.Fatal("Expected 'args' parameter in schema")
	}

	if argsMap["type"] != "array" {
		t.Errorf("Expected args type 'array', got %v", argsMap["type"])
	}

	// Verify AcceptsArgs tracking
	if !tool.Subcommands["encrypt"].AcceptsArgs {
		t.Error("encrypt should have AcceptsArgs=true")
	}

	if tool.Subcommands["list"].AcceptsArgs {
		t.Error("list (cobra.NoArgs) should have AcceptsArgs=false")
	}

	if !tool.Subcommands["import"].AcceptsArgs {
		t.Error("import (nil Args) should have AcceptsArgs=true")
	}
}

//nolint:funlen // Test functions are inherently verbose with test data setup
func TestConsolidatedToolSchema(t *testing.T) {
	t.Parallel()

	// Create a parent command with subcommands
	parentCmd := &cobra.Command{
		Use:   "rollout",
		Short: "Manage rollouts",
		Annotations: map[string]string{
			"ai.toolgen.consolidate": "action",
		},
	}

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart a deployment",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	restartCmd.Flags().String("namespace", "", "Namespace")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show rollout status",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	statusCmd.Flags().String("namespace", "", "Namespace")
	statusCmd.Flags().Bool("watch", false, "Watch for changes")

	parentCmd.AddCommand(restartCmd, statusCmd)

	// Generate tools
	tools := toolgen.GenerateTools(parentCmd, toolgen.DefaultOptions())
	tool := tools[0]

	// Verify parameters schema
	params := tool.Parameters

	// Check that action parameter exists with enum
	properties, validType := params["properties"].(map[string]any)
	if !validType {
		t.Fatal("Properties should be a map")
	}

	actionProp, exists := properties["action"]
	if !exists {
		t.Fatal("Expected 'action' parameter in schema")
	}

	actionMap, isMap := actionProp.(map[string]any)
	if !isMap {
		t.Fatal("Action property should be a map")
	}

	// Verify enum values
	enum, exists := actionMap["enum"]
	if !exists {
		t.Fatal("Expected enum in action parameter")
	}

	enumSlice, isSlice := enum.([]string)
	if !isSlice {
		t.Fatal("Enum should be a string slice")
	}

	if len(enumSlice) != 2 {
		t.Errorf("Expected 2 enum values, got %d", len(enumSlice))
	}

	// Verify flags are merged
	if _, exists := properties["namespace"]; !exists {
		t.Error("Expected 'namespace' flag in schema")
	}

	if _, exists := properties["watch"]; !exists {
		t.Error("Expected 'watch' flag in schema")
	}

	// Verify conditional flag annotation
	watchProp, _ := properties["watch"].(map[string]any)

	watchDesc, _ := watchProp["description"].(string)
	if watchDesc == "" {
		t.Error("Expected description for watch flag")
	}

	// Watch flag should indicate it only applies to status
	// (since it's not in restart)
}

// TestToolCountReduction pins the point of consolidation: 17 subcommands
// collapse into 1 tool with the annotation and expand back to 17 without it.
func TestToolCountReduction(t *testing.T) {
	t.Parallel()

	// Create a consolidated gen command with multiple subcommands
	genCmd := &cobra.Command{
		Use:   "gen",
		Short: "Generate resources",
		Annotations: map[string]string{
			"ai.toolgen.consolidate": "resource_type",
		},
	}

	// Add 17 subcommands (like the real gen command)
	subcommandNames := []string{
		"clusterrole", "clusterrolebinding", "configmap", "cronjob",
		"deployment", "helmrelease", "ingress", "job", "namespace",
		"poddisruptionbudget", "priorityclass", "quota", "role",
		"rolebinding", "secret", "service", "serviceaccount",
	}

	for _, name := range subcommandNames {
		subCmd := &cobra.Command{
			Use:   name,
			Short: "Generate " + name,
			RunE: func(_ *cobra.Command, _ []string) error {
				return nil
			},
		}
		genCmd.AddCommand(subCmd)
	}

	// Generate tools with consolidation
	consolidatedTools := toolgen.GenerateTools(genCmd, toolgen.DefaultOptions())

	// Generate tools without consolidation (by removing annotation)
	genCmd.Annotations = nil
	unconsolidatedTools := toolgen.GenerateTools(genCmd, toolgen.DefaultOptions())

	// Verify reduction
	if len(consolidatedTools) != 1 {
		t.Errorf("Expected 1 consolidated tool, got %d", len(consolidatedTools))
	}

	if len(unconsolidatedTools) != 17 {
		t.Errorf("Expected 17 unconsolidated tools, got %d", len(unconsolidatedTools))
	}

	reduction := len(unconsolidatedTools) - len(consolidatedTools)
	if reduction != 16 {
		t.Errorf("Expected reduction of 16 tools, got %d", reduction)
	}
}

// TestArrayParametersHaveItems pins that every array parameter in the
// generated schemas carries a typed items definition, as JSON Schema consumers
// require.
func TestArrayParametersHaveItems(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("test", "abc123", "2024-01-01")
	opts := toolgen.DefaultOptions()

	tools := toolgen.GenerateTools(root, opts)

	for _, tool := range tools {
		validateArrayParameters(t, tool)
	}
}

// validateArrayParameters checks that all array parameters have proper items definitions.
func validateArrayParameters(t *testing.T, tool toolgen.ToolDefinition) {
	t.Helper()

	properties, ok := tool.Parameters["properties"].(map[string]any)
	if !ok {
		return
	}

	for paramName, prop := range properties {
		propMap, ok := prop.(map[string]any)
		if !ok {
			continue
		}

		propType, _ := propMap["type"].(string)
		if propType == "array" {
			validateArrayItems(t, tool.Name, paramName, propMap)
		}
	}
}

// validateArrayItems verifies that an array parameter has valid items configuration.
func validateArrayItems(t *testing.T, toolName, paramName string, propMap map[string]any) {
	t.Helper()

	items, hasItems := propMap["items"]
	if !hasItems {
		t.Errorf("tool %q: array parameter %q missing 'items' property", toolName, paramName)

		return
	}

	itemsMap, ok := items.(map[string]any)
	if !ok {
		t.Errorf("tool %q: parameter %q 'items' should be a map", toolName, paramName)

		return
	}

	itemType, hasType := itemsMap["type"]
	if !hasType {
		t.Errorf("tool %q: parameter %q 'items' missing 'type' property", toolName, paramName)

		return
	}

	if itemType != "string" && itemType != "integer" {
		t.Errorf(
			"tool %q: parameter %q 'items.type' should be 'string' or 'integer', got %q",
			toolName, paramName, itemType,
		)
	}
}

// TestExcludedCommandsAndChildren pins that excluding a command also excludes
// its children — no tool is generated for completion/chat/mcp/help or any of
// their subcommands.
func TestExcludedCommandsAndChildren(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("test", "abc123", "2024-01-01")
	opts := toolgen.DefaultOptions()

	tools := toolgen.GenerateTools(root, opts)

	// Verify that excluded commands AND their children are not present
	// completion is excluded, so completion bash, zsh, fish, powershell should also be excluded
	forbiddenPrefixes := []string{
		"completion",
		"chat",
		"mcp",
		"help",
	}

	for _, tool := range tools {
		for _, prefix := range forbiddenPrefixes {
			if tool.Name == prefix ||
				len(tool.Name) > len(prefix) && tool.Name[:len(prefix)+1] == prefix+"_" {
				t.Errorf("excluded tool %q (or child) should not be generated", tool.Name)
			}
		}
	}
}

// TestWriteToolSubcommandCoverage pins the subcommand coverage of the
// consolidated write tools (cluster/project/workload), including the nested
// env_/cipher_ prefixes, the omission of hidden experimental commands, and
// that nested groups never surface as standalone tools.
func TestWriteToolSubcommandCoverage(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("test", "abc123", "2024-01-01")
	opts := toolgen.DefaultOptions()

	tools := toolgen.GenerateTools(root, opts)

	// Build a map of tool name → ToolDefinition for lookup
	toolMap := make(map[string]toolgen.ToolDefinition, len(tools))
	for _, tool := range tools {
		toolMap[tool.Name] = tool
	}

	t.Run("cluster_write", func(t *testing.T) {
		t.Parallel()

		assertToolContainsSubcommands(t, toolMap, "cluster_write",
			"update", "create", "delete", "start", "stop", "backup", "restore",
		)
	})

	t.Run("project_write", func(t *testing.T) {
		t.Parallel()

		// init moved from cluster to project (issue #5626), and the environment
		// verbs are nested under the `env` group (issue #6057) so they fold into
		// project_write with an "env_" prefix, mirroring workload's cipher group.
		// The hidden deprecated aliases (cluster and flat project names) are
		// skipped by toolgen — as is `env rm`, which ships experimental-gated
		// (hidden until graduation), so it must NOT appear on the tool surface.
		assertToolContainsSubcommands(t, toolMap, "project_write",
			"init", "env_add",
		)

		assertToolOmitsSubcommand(t, toolMap, "project_write", "env_rm")
	})

	t.Run("workload_write", func(t *testing.T) {
		t.Parallel()

		// cipher is nested under workload, so its write subcommands fold into
		// workload_write with a "cipher_" prefix (e.g. cipher_encrypt).
		assertToolContainsSubcommands(t, toolMap, "workload_write",
			"apply", "reconcile",
			"cipher_encrypt", "cipher_decrypt", "cipher_import", "cipher_rotate",
		)

		// Both open an editor, which an AI tool client cannot drive.
		assertToolOmitsSubcommand(t, toolMap, "workload_write", "edit")
		assertToolOmitsSubcommand(t, toolMap, "workload_write", "cipher_edit")
	})

	t.Run("cipher_not_generated_as_standalone_tool", func(t *testing.T) {
		t.Parallel()

		// cipher lives under the consolidated workload command, so it never
		// produces its own tool — all cipher operations are exposed via
		// workload_write (there is no cipher_read; every cipher op is a write).
		for _, name := range []string{"cipher_write", "cipher_read"} {
			if _, exists := toolMap[name]; exists {
				t.Errorf("%s should not be generated — cipher folds into workload_write", name)
			}
		}
	})
}

// assertToolOmitsSubcommand asserts the named tool does NOT advertise the given
// subcommand — used to pin that experimental-gated (hidden) commands stay off
// the generated tool surface until they graduate, and that interactive commands
// always do.
func assertToolOmitsSubcommand(
	t *testing.T,
	toolMap map[string]toolgen.ToolDefinition,
	toolName, sub string,
) {
	t.Helper()

	tool, ok := toolMap[toolName]
	if !ok {
		t.Fatalf("tool %q not found", toolName)
	}

	if _, exists := tool.Subcommands[sub]; exists {
		t.Errorf("%s should not contain subcommand %q", toolName, sub)
	}
}

// assertToolContainsSubcommands asserts the named tool exists and advertises
// every one of the expected subcommands.
func assertToolContainsSubcommands(
	t *testing.T,
	toolMap map[string]toolgen.ToolDefinition,
	toolName string,
	expectedSubcommands ...string,
) {
	t.Helper()

	tool, found := toolMap[toolName]
	if !found {
		t.Fatalf("%s tool not found", toolName)
	}

	for _, sub := range expectedSubcommands {
		if _, exists := tool.Subcommands[sub]; !exists {
			t.Errorf("%s should contain subcommand %q", toolName, sub)
		}
	}
}
