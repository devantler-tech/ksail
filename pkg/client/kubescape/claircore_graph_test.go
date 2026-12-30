package kubescape_test

import (
	"slices"
	"testing"
)

// Give each exact entry listing a unique import and one shared import. The
// empty directory has no module, so an extra go list or a wrong key fails.
func TestClaircoreReusesExactEntryListings(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	targets := []platform{
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
	}

	for _, build := range claircoreBuilds() {
		want := make([]string, 0, len(targets)+1)
		want = append(want, "shared")

		for _, target := range targets {
			path := build.name + "/" + target.String()
			want = append(want, path)

			key := dependencyListing{root, target, build.cgo, build.tags, build.entry}
			result := new(dependencyResult)
			result.once.Do(func() {
				result.packages = []goListPackage{{ImportPath: "shared"}, {ImportPath: path}}
			})
			dependencyResults.Store(key, result)
			t.Cleanup(func() { dependencyResults.Delete(key) })
		}

		got := claircoreBuildDeps(t, root, build)
		slices.Sort(got)
		slices.Sort(want)

		if !slices.Equal(got, want) {
			t.Errorf("%s dependencies: got %v, want %v", build.name, got, want)
		}
	}
}
