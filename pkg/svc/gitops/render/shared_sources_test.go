package render_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/render"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tagResolver renders a release as a ConfigMap document named after its source's tag.
func tagResolver(calls *int) fakeResolver {
	return fakeResolver{
		render: func(helmRelease *helmv2.HelmRelease, sources render.SourceIndex) (string, error) {
			*calls++

			repo, found := sources.OCIRepos[helmRelease.Namespace+"/"+helmRelease.Spec.ChartRef.Name]
			if !found {
				return "", fmt.Errorf("%w: OCIRepository", render.ErrSourceNotFound)
			}

			return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: v" +
				strings.ReplaceAll(repo.Spec.Reference.Tag, ".", "-"), nil
		},
	}
}

func TestExpandUsesSharedSources(t *testing.T) {
	t.Parallel()

	otherTag := strings.Replace(ociRepoYAML, "6.5.0", "7.0.0", 1)

	tests := map[string]struct {
		stream   []byte
		shared   []string
		rendered string
		lookups  int
	}{
		"from another kustomization": {
			stream: joinDocs(helmReleaseYAML), shared: []string{ociRepoYAML}, rendered: "v6-5-0", lookups: 1,
		},
		"the same source twice": {
			stream: joinDocs(helmReleaseYAML), shared: []string{ociRepoYAML, ociRepoYAML},
			rendered: "v6-5-0", lookups: 1,
		},
		"different specs, also when one repeats": {
			stream: joinDocs(helmReleaseYAML), shared: []string{ociRepoYAML, otherTag, ociRepoYAML}, lookups: 1,
		},
		"no such source": {
			stream: joinDocs(helmReleaseYAML), shared: []string{configMapYAML}, lookups: 1,
		},
		"its own source wins": {
			stream: joinDocs(helmReleaseYAML, ociRepoYAML), shared: []string{otherTag}, rendered: "v6-5-0",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sources := render.NewSharedSources()
			for _, stream := range test.shared {
				sources.Add([]byte(stream))
			}

			var calls, lookups int

			result, err := render.Expand(t.Context(), test.stream, render.Options{
				Resolver: tagResolver(&calls),
				SharedSources: func() *render.SharedSources {
					lookups++

					return sources
				},
			})
			require.NoError(t, err)
			assert.Equal(t, test.lookups, lookups)

			document, found := findDoc(result.Documents, "ConfigMap")
			if test.rendered == "" {
				assert.False(t, found)
				require.Len(t, result.Degradations, 1)
				require.ErrorIs(t, result.Degradations[0].Err, render.ErrSourceNotFound)

				return
			}

			require.True(t, found)
			assert.Equal(t, test.rendered, document.Name)
			assert.Empty(t, result.Degradations)
		})
	}
}

func TestChartSourceDocumentsKeepsOnlyChartSources(t *testing.T) {
	t.Parallel()

	got := string(render.ChartSourceDocuments(joinDocs(configMapYAML, ociRepoYAML, helmReleaseYAML)))

	assert.Contains(t, got, "kind: OCIRepository")
	assert.NotContains(t, got, "kind: ConfigMap")
	assert.NotContains(t, got, "kind: HelmRelease")
}
