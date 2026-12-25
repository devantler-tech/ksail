package chat_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/open/chat"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The assistant must not choose which program is started to edit a file.
func TestBuildPreToolUseHookRefusesAnEditorChoice(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		args map[string]any
		deny bool
	}{
		"named argument":    {map[string]any{"editor": "vim"}, true},
		"empty value":       {map[string]any{"editor": ""}, true},
		"name with a value": {map[string]any{"editor=vim": true}, true},
		"flag":              {map[string]any{"args": []any{"a.yaml", "--editor", "vim"}}, true},
		"flag with a value": {map[string]any{"args": []any{"--editor=vim", "a.yaml"}}, true},
		"no choice":         {map[string]any{"args": []any{"a.yaml"}}, false},
		"other flag":        {map[string]any{"args": []any{"--editors", "vim"}}, false},
		"no arguments":      {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			for _, allowedRoot := range []string{root, ""} {
				output, err := chat.BuildPreToolUseHook(allowedRoot)(
					copilot.PreToolUseHookInput{ToolName: "workload_write", ToolArgs: test.args},
					copilot.HookInvocation{},
				)
				require.NoError(t, err)
				assert.Equal(t, test.deny, output != nil)
			}
		})
	}
}
