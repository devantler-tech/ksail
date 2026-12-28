package render

import (
	"bytes"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// SharedSources holds the chart sources that the kustomizations of one tree declare.
// A HelmRelease often uses a source from another kustomization, because Flux has to
// apply the source before the release.
//
// A source that two kustomizations declare with different specs is left out: the tree
// does not say which one the release gets.
type SharedSources struct {
	ociRepos  map[string]*sourcev1.OCIRepository
	helmRepos map[string]*sourcev1.HelmRepository
}

// NewSharedSources returns an empty collection.
func NewSharedSources() *SharedSources {
	return &SharedSources{
		ociRepos:  map[string]*sourcev1.OCIRepository{},
		helmRepos: map[string]*sourcev1.HelmRepository{},
	}
}

// Add records the chart sources of one kustomization's output.
func (s *SharedSources) Add(stream []byte) {
	_, _, index := parseSourceIndexedDocs(stream)

	share(s.ociRepos, index.OCIRepos, func(left, right *sourcev1.OCIRepository) bool {
		return equality.Semantic.DeepEqual(left.Spec, right.Spec)
	})
	share(s.helmRepos, index.HelmRepos, func(left, right *sourcev1.HelmRepository) bool {
		return equality.Semantic.DeepEqual(left.Spec, right.Spec)
	})
}

// complete adds the shared chart sources that index lacks. The kustomization's own
// sources win.
func (s *SharedSources) complete(index SourceIndex) {
	fillMissing(index.OCIRepos, s.ociRepos)
	fillMissing(index.HelmRepos, s.helmRepos)
}

// share merges declared into shared. A nil entry marks a source with different specs.
func share[T any](shared, declared map[string]*T, same func(left, right *T) bool) {
	for key, repo := range declared {
		known, found := shared[key]

		switch {
		case !found:
			shared[key] = repo
		case known != nil && !same(known, repo):
			shared[key] = nil
		}
	}
}

func fillMissing[T any](index, shared map[string]*T) {
	for key, repo := range shared {
		if _, found := index[key]; !found && repo != nil {
			index[key] = repo
		}
	}
}

// ChartSourceDocuments returns the documents of stream that declare a chart source.
func ChartSourceDocuments(stream []byte) []byte {
	var sources [][]byte

	for _, doc := range fsutil.SplitYAMLDocuments(stream) {
		meta := parseObjectMeta(doc)
		if isSourceKind(meta, sourcev1.OCIRepositoryKind) ||
			isSourceKind(meta, sourcev1.HelmRepositoryKind) {
			sources = append(sources, doc)
		}
	}

	return bytes.Join(sources, []byte("\n---\n"))
}
