package tracing_test

import (
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTheAuditSeesEveryHook compares what the release build links in with what the licence notices and
// vulnerability checks can see.
func TestTheAuditSeesEveryHook(t *testing.T) {
	t.Parallel()

	assert.ElementsMatch(t, imports(t, "../../otel.instrumentation.go"), imports(t, "hooks.go"))
}

func imports(t *testing.T, path string) []string {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	require.NoError(t, err)
	require.NotEmpty(t, file.Imports)

	paths := make([]string, 0, len(file.Imports))
	for _, item := range file.Imports {
		paths = append(paths, item.Path.Value)
	}

	return paths
}
