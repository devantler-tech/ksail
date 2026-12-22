package depcontract_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

const quietPrefix = "    commit-message:\n      prefix: ci\n"

var errToolingUpdateReleases = errors.New(
	"a dependency update that does not reach users would publish a KSail release",
)

// TestToolingUpdatesDoNotRelease guards the commit prefix of the updates that never reach users:
// workflow actions, the documentation site and the VS Code extension's development tools.
//
// Without an explicit prefix Dependabot copies the one it finds in the history, `fix`, and
// semantic-release publishes a version for each `fix`. In December 2026 that was more than half
// of all releases, each with the same program as the one before.
func TestToolingUpdatesDoNotRelease(t *testing.T) {
	t.Parallel()

	err := checkToolingUpdatesDoNotRelease(readRepositoryFile(t, dependabotConfigPath))
	if err != nil {
		t.Fatal(err)
	}
}

// TestCheckToolingUpdatesDoNotRelease covers the configurations the check accepts and rejects.
func TestCheckToolingUpdatesDoNotRelease(t *testing.T) {
	t.Parallel()

	const (
		actions = "updates:\n  - package-ecosystem: github-actions\n    directory: /\n"
		docs    = "  - package-ecosystem: npm\n    directory: /docs\n"
		vsce    = "  - package-ecosystem: npm\n    directory: /vsce\n"
		fix     = "    commit-message:\n      prefix: fix\n"
		dev     = fix + "      prefix-development: chore\n"
	)

	testCases := []struct {
		name       string
		dependabot string
		wantErr    error
	}{
		{"quiet prefixes", actions + quietPrefix + docs + quietPrefix + vsce + dev, nil},
		{"no prefix", actions + docs + quietPrefix + vsce + dev, errToolingUpdateReleases},
		{
			"releasing prefix",
			actions + quietPrefix + docs + fix + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"development updates fall back to a releasing prefix",
			actions + quietPrefix + docs + quietPrefix + vsce + fix,
			errToolingUpdateReleases,
		},
		{"missing entry", actions + quietPrefix + docs + quietPrefix, errToolingUpdateReleases},
		{"unparseable configuration", "updates: [\n", errUnreadableContractInput},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := checkToolingUpdatesDoNotRelease([]byte(testCase.dependabot))
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("check error = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

// checkToolingUpdatesDoNotRelease reports whether every tooling entry names a commit prefix that
// publishes nothing.
func checkToolingUpdatesDoNotRelease(contents []byte) error {
	var config struct {
		Updates []dependabotUpdate `yaml:"updates"`
	}

	err := yaml.Unmarshal(contents, &config)
	if err != nil {
		return fmt.Errorf("%w: parse %s: %w", errUnreadableContractInput, dependabotConfigPath, err)
	}

	for _, entry := range []struct {
		ecosystem, directory string
		// prefix picks the prefix the entry's tooling updates get.
		prefix func(dependabotUpdate) string
	}{
		{"github-actions", "/", productionPrefix},
		{"npm", "/docs", productionPrefix},
		{"npm", "/vsce", developmentPrefix},
	} {
		index := slices.IndexFunc(config.Updates, func(update dependabotUpdate) bool {
			return update.Ecosystem == entry.ecosystem && update.Directory == entry.directory
		})
		if index < 0 {
			return fmt.Errorf("%w: %s has no %s entry for %s",
				errToolingUpdateReleases, dependabotConfigPath, entry.ecosystem, entry.directory)
		}

		// The types semantic-release publishes a version for, and no prefix at all.
		prefix := entry.prefix(config.Updates[index])
		if slices.Contains([]string{"", "fix", "feat", "perf", "revert"}, prefix) {
			return fmt.Errorf("%w: the %s entry for %s uses the prefix %q",
				errToolingUpdateReleases, entry.ecosystem, entry.directory, prefix)
		}
	}

	return nil
}

func productionPrefix(update dependabotUpdate) string {
	return update.CommitMessage.Prefix
}

// developmentPrefix is the prefix of development updates, which falls back to the general one.
func developmentPrefix(update dependabotUpdate) string {
	if update.CommitMessage.PrefixDevelopment != "" {
		return update.CommitMessage.PrefixDevelopment
	}

	return update.CommitMessage.Prefix
}
