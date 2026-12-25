package chat

import (
	"strings"

	copilot "github.com/github/copilot-sdk/go"
)

// refuseEditorChoice denies a tool call that names the program to edit a file with. That program
// would run on this computer, so only the settings of the user may choose it.
func refuseEditorChoice(input copilot.PreToolUseHookInput) *copilot.PreToolUseHookOutput {
	args, _ := input.ToolArgs.(map[string]any)
	words, _ := args["args"].([]any)
	chosen := false

	for name := range args {
		chosen = chosen || namesEditorFlag("--"+name)
	}

	for _, item := range words {
		word, _ := item.(string)
		chosen = chosen || namesEditorFlag(word)
	}

	if !chosen {
		return nil
	}

	return &copilot.PreToolUseHookOutput{
		PermissionDecision: "deny",
		PermissionDecisionReason: "Access denied — the chat cannot choose the editor program. " +
			"Leave out \"editor\" to use the editor from the user's own settings.",
	}
}

// namesEditorFlag reports whether a command-line word is the --editor flag, with or without a value.
func namesEditorFlag(word string) bool {
	name, _, _ := strings.Cut(word, "=")

	return name == "--editor"
}
