package hetznertalos_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only the executable is shared. Each invocation gets its own process, feed and repository.
var updaterBinary func() (string, error) //nolint:gochecknoglobals // Initialized once before tests start.

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ksail-updater-*")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	updaterBinary = sync.OnceValues(func() (string, error) {
		path := filepath.Join(dir, "updater.exe")
		//nolint:gosec // Only the private temporary output path varies. The package and command are fixed.
		build := exec.CommandContext(context.Background(), "go", "build", "-o", path, "./cmd")

		output, err := build.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("build updater: %w\n%s", err, output)
		}

		return path, nil
	})

	m.Run()
}

// TestUpdaterMovesCoupledDefaultsTogether catches a partial Hetzner catalog
// update: every source field that controls the ISO/Talos compatibility pair
// must move in the same run.
func TestUpdaterMovesCoupledDefaultsTogether(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	output, err := runUpdater(t, repoRoot, testFeed)
	require.NoError(t, err, output)

	defaults := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go")
	assert.Contains(t, defaults, `DefaultHetznerTalosVersion = "v1.13.2"`)
	assert.Contains(t, defaults, "DefaultTalosISO int64 = 130001")

	options := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/options.go")
	assert.Contains(t, options, `default:"130001" json:"iso,omitzero"`)

	assert.Contains(t, output, "v1.12.4/125127 -> v1.13.2/130001")
}

func TestUpdaterNeverDowngradesTheRepositoryBaseline(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, oldOnlyFeed)
	require.NoError(t, err, output)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "already current at v1.12.4/125127")
}

func TestUpdaterFailsClosedBeforeWritingOnMalformedAnnouncement(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, malformedFeed)
	require.Error(t, err)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "unrecognized ID payload")
}

func TestUpdaterRejectsConflictingHighestVersionAnnouncements(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, conflictingHighestVersionFeed)
	require.Error(t, err)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "conflicting Talos ISO announcements")
}

func TestUpdaterRejectsSourceSymlinkEscapingRepositoryRoot(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows runners")
	}

	repoRoot := writeRepositoryFixture(t)
	defaultsPath := filepath.Join(repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go")
	original := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go")
	outsidePath := filepath.Join(t.TempDir(), "defaults.go")
	require.NoError(t, os.WriteFile(outsidePath, []byte(original), 0o600))
	require.NoError(t, os.Remove(defaultsPath))
	require.NoError(t, os.Symlink(outsidePath, defaultsPath))

	output, err := runUpdater(t, repoRoot, testFeed)
	require.Error(t, err, output)

	outsideContent, readErr := os.ReadFile(outsidePath) //nolint:gosec // Test fixture path.
	require.NoError(t, readErr)
	assert.Equal(t, original, string(outsideContent))
}

func TestUpdaterWaitsForCompatibleTalosMachinery(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, futureFeed)
	require.Error(t, err)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "update the dependency first")
}

func writeRepositoryFixture(t *testing.T) string {
	t.Helper()

	repoRoot := t.TempDir()
	writeFixtureFile(t, repoRoot, "go.mod", `module example.com/fixture

go 1.26.6

require github.com/siderolabs/talos/pkg/machinery v1.14.0-alpha.2
`)
	writeFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go", `package v1alpha1

const (
	DefaultHetznerTalosVersion = "v1.12.4"
	DefaultTalosISO int64 = 125127
)
`)
	writeFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/options.go", `package v1alpha1

type OptionsTalos struct {
	ISO int64 `+"`"+`default:"125127" json:"iso,omitzero"`+"`"+`
}
`)

	return repoRoot
}

func runUpdater(t *testing.T, repoRoot, feed string) (string, error) {
	t.Helper()

	binary, err := updaterBinary()
	require.NoError(t, err)

	feedPath := filepath.Join(t.TempDir(), "feed.rss")
	require.NoError(t, os.WriteFile(feedPath, []byte(feed), 0o600))

	// The test controls every argument passed to the subprocess.
	cmd := exec.CommandContext( //nolint:gosec
		t.Context(),
		binary, "--feed-file", feedPath, "--root", repoRoot,
	)
	output, err := cmd.CombinedOutput()

	return string(output), err
}

func snapshotFixture(t *testing.T, repoRoot string) map[string]string {
	t.Helper()

	paths := []string{
		"pkg/apis/cluster/v1alpha1/defaults.go",
		"pkg/apis/cluster/v1alpha1/options.go",
	}
	snapshot := make(map[string]string, len(paths))

	for _, path := range paths {
		snapshot[path] = readFixtureFile(t, repoRoot, path)
	}

	return snapshot
}

func writeFixtureFile(t *testing.T, root, name, content string) {
	t.Helper()

	path := filepath.Join(root, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func readFixtureFile(t *testing.T, root, name string) string {
	t.Helper()

	content, err := os.ReadFile( //nolint:gosec // Test fixtures live beneath t.TempDir.
		filepath.Join(root, filepath.FromSlash(name)),
	)
	require.NoError(t, err)

	return string(content)
}

const testFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.13.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-09-02-talos-linux-v1132</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.13.2</code>
        (IDs <code>130001</code> (x86) &#x26; <code>130002</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
    <item>
      <title>Talos Linux v1.11.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2025-10-09-talos-linux-v1112</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.11.2</code>
        (IDs <code>122630</code> (x86) &#x26; <code>122629</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

const oldOnlyFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.11.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2025-10-09-talos-linux-v1112</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.11.2</code>
        (IDs <code>122630</code> (x86) &#x26; <code>122629</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

const malformedFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.13.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-09-02-talos-linux-v1132</link>
      <content:encoded><![CDATA[<p>The announcement format changed.</p>]]></content:encoded>
    </item>
  </channel>
</rss>
`

const futureFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v9.0.0 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#future-talos-linux-v900</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 9.0.0</code>
        (IDs <code>900001</code> (x86) &#x26; <code>900002</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

const conflictingHighestVersionFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.13.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-09-02-talos-linux-v1132-a</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.13.2</code>
        (IDs <code>130001</code> (x86) &#x26; <code>130002</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
    <item>
      <title>Talos Linux v1.13.2 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-09-02-talos-linux-v1132-b</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.13.2</code>
        (IDs <code>130101</code> (x86) &#x26; <code>130102</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

// TestUpdaterRefreshesReplacedISOAtTheTrackedVersion covers Hetzner republishing
// the release KSail already tracks under a new ISO ID. The semantic version is
// unchanged, so a version-only comparison reports the catalog as current and
// leaves DefaultTalosISO pointing at an image Hetzner may have withdrawn.
func TestUpdaterRefreshesReplacedISOAtTheTrackedVersion(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	output, err := runUpdater(t, repoRoot, replacedISOFeed)
	require.NoError(t, err, output)

	defaults := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go")
	assert.Contains(t, defaults, `DefaultHetznerTalosVersion = "v1.12.4"`)
	assert.Contains(t, defaults, "DefaultTalosISO int64 = 125999")

	options := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/options.go")
	assert.Contains(t, options, `default:"125999" json:"iso,omitzero"`)

	assert.Contains(t, output, "v1.12.4/125127 -> v1.12.4/125999")
}

// TestUpdaterLeavesTheBaselineAloneWhenTheCatalogRepeatsIt is the negative
// control for the test above: an unchanged version AND an unchanged ISO must
// still write nothing, so refreshing on a replaced ID cannot turn every run
// into a no-op update PR.
func TestUpdaterLeavesTheBaselineAloneWhenTheCatalogRepeatsIt(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, unchangedBaselineFeed)
	require.NoError(t, err, output)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "already current at v1.12.4/125127")
}

const replacedISOFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.12.4 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-08-20-talos-linux-v1124</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.12.4</code>
        (IDs <code>125999</code> (x86) &#x26; <code>125998</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

const unchangedBaselineFeed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <item>
      <title>Talos Linux v1.12.4 ISO now available</title>
      <link>https://docs.hetzner.cloud/changelog#2026-08-20-talos-linux-v1124</link>
      <content:encoded><![CDATA[
        <p>The ISO <code>Talos Linux 1.12.4</code>
        (IDs <code>125127</code> (x86) &#x26; <code>125126</code> (arm))
        is now available as ISO for all Cloud Servers.</p>
      ]]></content:encoded>
    </item>
  </channel>
</rss>
`

// TestUpdaterHonoursVersionQualifiedMachineryReplacement covers a go.mod whose
// machinery module is replaced with a version qualifier on the left-hand side.
// The effective module is v1.12.x, which does not support the announced v1.13.2,
// so the update must be refused. A line-oriented pattern cannot see this form —
// it reads the requirement instead and lets an unsupported release through.
func TestUpdaterHonoursVersionQualifiedMachineryReplacement(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	writeFixtureFile(t, repoRoot, "go.mod", `module example.com/fixture

go 1.26.6

require github.com/siderolabs/talos/pkg/machinery v1.14.0-alpha.2

replace github.com/siderolabs/talos/pkg/machinery v1.14.0-alpha.2 => `+
		"github.com/siderolabs/talos/pkg/machinery v1.12.4 // pinned"+
		`
`)

	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, testFeed)
	require.Error(t, err, output)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "machinery")
}

// TestUpdaterIgnoresMachineryReplacementForDifferentRequiredVersion catches a
// version-qualified replace directive being applied to a different requirement.
// The v1.13.2 replacement is not effective when go.mod requires v1.14.0-alpha.2,
// so the updater must use the requirement and accept the v1.13.2 announcement.
func TestUpdaterIgnoresMachineryReplacementForDifferentRequiredVersion(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	writeFixtureFile(t, repoRoot, "go.mod", `module example.com/fixture

go 1.26.6

require github.com/siderolabs/talos/pkg/machinery v1.14.0-alpha.2

replace github.com/siderolabs/talos/pkg/machinery v1.13.2 => `+
		"github.com/siderolabs/talos/pkg/machinery v1.12.4 // pinned"+
		`
`)

	output, err := runUpdater(t, repoRoot, testFeed)
	require.NoError(t, err, output)

	defaults := readFixtureFile(t, repoRoot, "pkg/apis/cluster/v1alpha1/defaults.go")
	assert.Contains(t, defaults, `DefaultHetznerTalosVersion = "v1.13.2"`)
	assert.Contains(t, defaults, "DefaultTalosISO int64 = 130001")
}

// TestUpdaterRejectsFilesystemMachineryReplacement is the companion control: a
// replacement carrying no version cannot establish a supported Talos release, so
// it is rejected rather than silently falling back to the requirement.
func TestUpdaterRejectsFilesystemMachineryReplacement(t *testing.T) {
	t.Parallel()

	repoRoot := writeRepositoryFixture(t)
	writeFixtureFile(t, repoRoot, "go.mod", `module example.com/fixture

go 1.26.6

require github.com/siderolabs/talos/pkg/machinery v1.14.0-alpha.2

replace github.com/siderolabs/talos/pkg/machinery => ./third_party/machinery
`)

	before := snapshotFixture(t, repoRoot)
	output, err := runUpdater(t, repoRoot, testFeed)
	require.Error(t, err, output)

	assert.Equal(t, before, snapshotFixture(t, repoRoot))
	assert.Contains(t, output, "unversioned replacement")
}
