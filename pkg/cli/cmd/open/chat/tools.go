package chat

import (
	"fmt"
	"slices"
	"strings"

	chatsvc "github.com/devantler-tech/ksail/v7/pkg/svc/chat"
	"github.com/devantler-tech/ksail/v7/pkg/toolgen"
	copilot "github.com/github/copilot-sdk/go"
)

// injectConfirmFlags sets each confirmation-skip flag to true in the
// invocation arguments. Only flags carrying the ai.toolgen.confirm-flag
// annotation reach here, so flags with other semantics (kubectl's destructive
// --force, init's force=overwrite) are never injected.
func injectConfirmFlags(
	invocation copilot.ToolInvocation,
	flagNames []string,
) copilot.ToolInvocation {
	if len(flagNames) == 0 {
		return invocation
	}

	args, ok := invocation.Arguments.(map[string]any)
	if !ok || args == nil {
		args = map[string]any{}
	}

	for _, name := range flagNames {
		args[name] = true
	}

	invocation.Arguments = args

	return invocation
}

// confirmFlagsForInvocation resolves which confirmation-skip flags apply to a
// tool invocation: flags carrying the ai.toolgen.confirm-flag annotation,
// resolved per-subcommand for consolidated tools (e.g. cluster_write
// command="delete" yields force, while command="init" yields none).
func confirmFlagsForInvocation(
	metadata map[string]toolgen.ToolDefinition,
	toolName string,
	invocation copilot.ToolInvocation,
) []string {
	meta, metaExists := metadata[toolName]
	if !metaExists {
		return nil
	}

	args, _ := invocation.Arguments.(map[string]any)

	return meta.ConfirmFlagsFor(args)
}

// pathArgKeys returns the argument keys that tools use for local paths. The last one is the
// host directory that cluster creation reads archived assets from.
func pathArgKeys() []string {
	return []string{"path", "filePath", "file", "target", "directory", "bootstrap-assets"}
}

// BuildPreToolUseHook creates a PreToolUseHandler that enforces path sandboxing on ALL tool
// invocations (both custom KSail tools and SDK-managed tools like git/shell/filesystem). It also
// refuses calls that choose the editor program.
// Mode enforcement (plan mode tool blocking) is handled server-side via Session.RPC.Mode.Set().
func BuildPreToolUseHook(
	allowedRoot string,
) copilot.PreToolUseHandler {
	return func(input copilot.PreToolUseHookInput, _ copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
		if refusal := refuseEditorChoice(input); refusal != nil {
			return refusal, nil
		}

		return validatePathAccess(input, allowedRoot)
	}
}

// validatePathAccess checks whether a tool invocation's file path arguments fall within
// the allowed root directory. Only SDK-managed tools (not in toolMetadata) are checked.
func validatePathAccess(
	input copilot.PreToolUseHookInput,
	allowedRoot string,
) (*copilot.PreToolUseHookOutput, error) {
	if allowedRoot == "" {
		return nil, nil //nolint:nilnil // nil omits "output" key from JSON-RPC response
	}

	args, ok := input.ToolArgs.(map[string]any)
	if !ok || len(args) == 0 {
		return nil, nil //nolint:nilnil // nil omits "output" key from JSON-RPC response
	}

	for _, pathStr := range collectPaths(nil, false, args) {
		if !chatsvc.IsPathWithinDirectory(pathStr, allowedRoot) {
			return &copilot.PreToolUseHookOutput{
				PermissionDecision: "deny",
				PermissionDecisionReason: fmt.Sprintf(
					"Access denied — path %q is outside the project directory (%s). "+
						"File access is restricted to the current working directory and its subdirectories.",
					pathStr, allowedRoot,
				),
			}, nil
		}
	}

	return nil, nil //nolint:nilnil // nil omits "output" key from JSON-RPC response
}

// collectPaths appends every path found in value. A path is text, also inside a list, under one of
// the pathArgKeys at any depth (isPath), or the value of a flag with such a name in a list of
// command-line words.
func collectPaths(paths []string, isPath bool, value any) []string {
	switch typed := value.(type) {
	case string:
		if isPath && typed != "" {
			paths = append(paths, typed)
		}
	case map[string]any:
		for key, nested := range typed {
			paths = collectPaths(paths, slices.Contains(pathArgKeys(), key), nested)
		}
	case []any:
		for index, item := range typed {
			paths = collectPaths(paths, isPath, item)
			paths = collectPaths(paths, true, pathFlagValue(typed[index:]))
		}
	}

	return paths
}

// pathFlagValue returns the value of the first word when that is a flag named like one of the
// pathArgKeys, written as "--name=value" or "--name value". The word "--" does not end the search
// in collectPaths, because it can also be the value of the flag before it.
func pathFlagValue(words []any) any {
	word, _ := words[0].(string)
	flag, isFlag := strings.CutPrefix(word, "--")
	name, inline, hasInline := strings.Cut(flag, "=")

	switch {
	case !isFlag || !slices.Contains(pathArgKeys(), name):
		return nil
	case hasInline:
		return inline
	case len(words) > 1:
		return words[1]
	default:
		return nil
	}
}

// WrapToolsWithForceInjection wraps tools to inject confirmation-skip flags
// (flags annotated with ai.toolgen.confirm-flag, e.g. cluster update --yes and
// cluster delete --force) after SDK-native permission approval, so approved
// write operations don't block on KSail's own interactive prompts. The
// destructive cluster update --force-drain is deliberately NOT annotated, so it
// is never auto-injected. Permission handling is delegated entirely to the SDK's
// OnPermissionRequest handler — this wrapper only handles confirm-flag
// injection, resolved per-subcommand for consolidated tools.
func WrapToolsWithForceInjection(
	tools []copilot.Tool,
	toolMetadata map[string]toolgen.ToolDefinition,
) []copilot.Tool {
	wrappedTools := make([]copilot.Tool, len(tools))

	for toolIdx, tool := range tools {
		wrappedTools[toolIdx] = tool

		// Create per-iteration copies to avoid closure capture bug.
		// Each handler must use its own tool's name and handler, not the last iteration's values.
		originalHandler := tool.Handler
		toolName := tool.Name

		wrappedTools[toolIdx].Handler = func(invocation copilot.ToolInvocation) (copilot.ToolResult, error) {
			return invokeWithOptionalForce(invocation, toolMetadata, toolName, originalHandler)
		}
	}

	return wrappedTools
}

// invokeWithOptionalForce injects the applicable confirmation-skip flags
// (if any), then calls the handler.
func invokeWithOptionalForce(
	invocation copilot.ToolInvocation,
	toolMetadata map[string]toolgen.ToolDefinition,
	toolName string,
	handler func(copilot.ToolInvocation) (copilot.ToolResult, error),
) (copilot.ToolResult, error) {
	confirmFlags := confirmFlagsForInvocation(toolMetadata, toolName, invocation)

	return handler(injectConfirmFlags(invocation, confirmFlags))
}
