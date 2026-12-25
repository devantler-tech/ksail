package versionresolver_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
)

// mockResolver implements Resolver for testing without OCI registry access.
type mockResolver struct {
	versions []versionresolver.Version
	err      error
}

func (m *mockResolver) ListVersions(
	_ context.Context, _ string,
) ([]versionresolver.Version, error) {
	if m.err != nil {
		return nil, m.err
	}

	return m.versions, nil
}

func parseTags(tags []string) []versionresolver.Version {
	return versionresolver.ParseTags(tags)
}

func TestComputeUpgradePath_StableOnly(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{
			"v1.35.0", "v1.35.1-alpha.1", "v1.35.1-beta.0",
			"v1.35.1", "v1.35.2-rc.1", "v1.35.2", "v1.36.0",
		}),
	}

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kindest/node", "v1.35.0", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Only stable versions, and only the newest patch of each minor version.
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(steps))
	}

	expected := []string{"v1.35.2", "v1.36.0"}
	for i, step := range steps {
		if step.Version.Original != expected[i] {
			t.Errorf("step %d = %q, want %q", i, step.Version.Original, expected[i])
		}
	}
}

func TestComputeUpgradePath_AscendingOrder(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{"v1.36.0", "v1.35.2", "v1.35.1", "v1.35.0"}),
	}

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kindest/node", "v1.35.0", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for i := 1; i < len(steps); i++ {
		if !steps[i-1].Version.Less(steps[i].Version) {
			t.Errorf("steps not ascending: %s >= %s",
				steps[i-1].Version.Original, steps[i].Version.Original)
		}
	}
}

func TestComputeUpgradePath_K3sSuffix(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{
			"v1.35.0-k3s1", "v1.35.0-k3s2",
			"v1.35.1-k3s1", "v1.35.1-k3s2",
			"v1.35.0", "v1.35.1", // plain tags without suffix
		}),
	}

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "rancher/k3s", "v1.35.0-k3s1", "k3s")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Only k3s tags count, and v1.35.1-k3s2 is the newest of the minor version.
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d: %v", len(steps), steps)
	}

	if steps[0].Version.Original != "v1.35.1-k3s2" {
		t.Errorf("step = %q, want v1.35.1-k3s2", steps[0].Version.Original)
	}
}

func TestComputeUpgradePath_AlreadyLatest(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{"v1.35.0", "v1.35.1"}),
	}

	_, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kindest/node", "v1.35.1", "")
	if err == nil {
		t.Fatal("expected error for already-latest version")
	}
}

func TestComputeUpgradePath_ImageRef(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{"v1.35.0", "v1.35.1"}),
	}

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kindest/node", "v1.35.0", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}

	wantRef := "kindest/node:v1.35.1"
	if steps[0].ImageRef != wantRef {
		t.Errorf("imageRef = %q, want %q", steps[0].ImageRef, wantRef)
	}
}

func TestComputeUpgradePath_LeavesOutUnsupportedVersions(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{"v1.36.0", "v1.36.7", "v1.36.8", "v1.37.0"}),
	}
	below37 := func(version versionresolver.Version) bool { return version.Minor < 37 }

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kubelet", "v1.36.0", "", below37)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(steps) != 1 || steps[0].Version.Original != "v1.36.8" {
		t.Fatalf("steps = %v, want only v1.36.8", steps)
	}

	_, err = versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kubelet", "v1.36.8", "", below37)
	if !errors.Is(err, versionresolver.ErrNoUpgradesAvailable) {
		t.Fatalf("error = %v, want ErrNoUpgradesAvailable", err)
	}
}

func TestComputeUpgradePath_CurrentMinorIsTooOld(t *testing.T) {
	t.Parallel()

	from32 := func(version versionresolver.Version) bool { return version.Minor >= 32 }

	for current, want := range map[string][]string{
		// The next minor version is one step away, so the unsupported patch is skipped.
		"v1.31.2": {"v1.32.5", "v1.33.1"},
		// Two minor versions away: the plan keeps every minor version.
		"v1.30.0": {"v1.30.9", "v1.31.9", "v1.32.5", "v1.33.1"},
	} {
		resolver := &mockResolver{
			versions: parseTags([]string{"v1.30.9", "v1.31.2", "v1.31.9", "v1.32.5", "v1.33.1"}),
		}

		steps, err := versionresolver.ComputeUpgradePath(
			context.Background(), resolver, "kubelet", current, "", from32)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got := make([]string, 0, len(steps))
		for _, step := range steps {
			got = append(got, step.Version.Original)
		}

		if !slices.Equal(got, want) {
			t.Errorf("steps from %s = %v, want %v", current, got, want)
		}
	}
}

// The target has to be a version that every filter accepts.
func TestComputeUpgradePath_CombinesSupportedFilters(t *testing.T) {
	t.Parallel()

	resolver := &mockResolver{
		versions: parseTags([]string{"v1.34.1", "v1.34.2", "v1.35.0", "v1.35.1"}),
	}
	not := func(patches ...string) func(versionresolver.Version) bool {
		return func(version versionresolver.Version) bool {
			return !slices.Contains(patches, version.Original)
		}
	}

	steps, err := versionresolver.ComputeUpgradePath(
		context.Background(), resolver, "kubelet", "v1.34.1", "", not("v1.35.0"), not("v1.35.1"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(steps) != 1 || steps[0].Version.Original != "v1.34.2" {
		t.Fatalf("steps = %v, want only v1.34.2", steps)
	}
}
