package docs_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/docs"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

// The root package checks the generated files against the entire CLI. Exercise
// the renderers here with commands whose permissions and arguments we control.
func TestCommandTables(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "ksail", Version: "test"}
	group := &cobra.Command{
		Use:         "item",
		Short:       "Manage items",
		Annotations: map[string]string{annotations.AnnotationConsolidate: "action"},
	}
	group.AddCommand(
		&cobra.Command{Use: "list", Short: "List items", Args: cobra.NoArgs},
		&cobra.Command{
			Use:         "create NAME",
			Short:       "Create an item",
			Annotations: map[string]string{annotations.AnnotationPermission: "write"},
		},
	)
	root.AddCommand(group,
		&cobra.Command{Use: "info", Run: func(*cobra.Command, []string) {}},
		&cobra.Command{Use: "hidden", Hidden: true},
		&cobra.Command{
			Use:         "private",
			Annotations: map[string]string{annotations.AnnotationExclude: "true"},
		},
	)

	index := docs.RenderCLIIndexPage(root)
	assert.Contains(t, index, "[ksail item](/cli-flags/item/item-root/)")
	assert.NotContains(t, index, "/cli-flags/hidden/")

	tools := docs.RenderMCPToolsPartial(root)
	assert.Contains(t, tools, "| `item_read` | Read-only | Manage items | `action` |")
	assert.Contains(t, tools, "| `item_write` | Write | Manage items | `action` |")
	assert.Contains(t, tools, "| `list` | List items | No |")
	assert.Contains(t, tools, "| `create` | Create an item | Yes |")
	assert.Contains(t, tools, "### info\n")
	assert.Contains(t, tools, "`private`")
}
