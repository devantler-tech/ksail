package depcontract_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	quietPrefix = "    commit-message:\n      prefix: ci\n"

	guide      = "  - package-ecosystem: github-actions\n    directory: /docs/src/examples\n"
	quietGuide = guide + quietPrefix
)

var errToolingUpdateReleases = errors.New(
	"a dependency update that does not reach users would publish a KSail release",
)

// TestToolingUpdatesDoNotRelease guards the commit prefix of the updates that never reach users:
// workflow actions, the example workflow in the CI/CD guide, the documentation site and the VS Code
// extension's development tools.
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

// TestGoModuleUpdatesRelease guards the opposite for the Go modules: they are part of the program
// users install, so an update, such as a security fix in Helm, must publish a version.
func TestGoModuleUpdatesRelease(t *testing.T) {
	t.Parallel()

	var config struct {
		Updates []dependabotUpdate `yaml:"updates"`
	}

	err := yaml.Unmarshal(readRepositoryFile(t, dependabotConfigPath), &config)
	if err != nil {
		t.Fatal(err)
	}

	index := slices.IndexFunc(config.Updates, func(update dependabotUpdate) bool {
		return update.Ecosystem == "gomod" && update.Directory == "/"
	})
	if index < 0 {
		t.Fatalf("%s has no gomod entry for /", dependabotConfigPath)
	}

	for _, prefix := range allPrefixes(config.Updates[index]) {
		if prefix != "fix" {
			t.Errorf("the Go module entry uses the prefix %q, want %q", prefix, "fix")
		}
	}
}

// TestCheckToolingUpdatesDoNotRelease covers the configurations the check accepts and rejects.
func TestCheckToolingUpdatesDoNotRelease(t *testing.T) {
	t.Parallel()

	const (
		actions = "updates:\n  - package-ecosystem: github-actions\n    directory: /\n"
		docs    = "  - package-ecosystem: npm\n    directory: /docs\n"
		vsce    = quietGuide + "  - package-ecosystem: npm\n    directory: /vsce\n"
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
		{"fix prefix", actions + quietPrefix + docs + fix + vsce + dev, errToolingUpdateReleases},
		{
			"development updates fall back to a releasing prefix",
			actions + quietPrefix + docs + quietPrefix + vsce + fix,
			errToolingUpdateReleases,
		},
		{
			"documentation development updates release",
			actions + quietPrefix + docs + quietPrefix + "      prefix-development: fix\n" + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"releasing prefix that carries its scope",
			actions + "    commit-message:\n      prefix: fix(deps)\n" + docs + quietPrefix + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"releasing prefix that carries a subject",
			actions + "    commit-message:\n      prefix: \"fix: update\"\n" + docs + quietPrefix + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"releasing prefix in capitals",
			actions + "    commit-message:\n      prefix: FIX\n" + docs + quietPrefix + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"guide",
			actions + quietPrefix + docs + quietPrefix + guide + fix + vsce + dev,
			errToolingUpdateReleases,
		},
		{
			"missing entry",
			actions + quietPrefix + quietGuide + docs + quietPrefix,
			errToolingUpdateReleases,
		},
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
		// prefixes picks the prefixes the entry's tooling updates get.
		prefixes func(dependabotUpdate) []string
	}{
		{"github-actions", "/", allPrefixes},
		{"github-actions", "/docs/src/examples", allPrefixes},
		{"npm", "/docs", allPrefixes},
		{"npm", "/vsce", developmentPrefixes},
	} {
		index := slices.IndexFunc(config.Updates, func(update dependabotUpdate) bool {
			return update.Ecosystem == entry.ecosystem && update.Directory == entry.directory
		})
		if index < 0 {
			return fmt.Errorf("%w: %s has no %s entry for %s",
				errToolingUpdateReleases, dependabotConfigPath, entry.ecosystem, entry.directory)
		}

		for _, prefix := range entry.prefixes(config.Updates[index]) {
			if publishesRelease(prefix) {
				return fmt.Errorf("%w: the %s entry for %s uses the prefix %q",
					errToolingUpdateReleases, entry.ecosystem, entry.directory, prefix)
			}
		}
	}

	return nil
}

// publishesRelease reports whether semantic-release may publish a version for a commit prefix.
// Only plain types that are known to publish nothing pass, so no spelling of a releasing type
// can slip through. No prefix fails too: Dependabot then copies the one it finds in the history.
func publishesRelease(prefix string) bool {
	return !slices.Contains([]string{"build", "chore", "ci", "docs", "test"}, prefix)
}

func allPrefixes(update dependabotUpdate) []string {
	return append(developmentPrefixes(update), update.CommitMessage.Prefix)
}

// developmentPrefixes holds the prefix of development updates, which falls back to the general one.
func developmentPrefixes(update dependabotUpdate) []string {
	if update.CommitMessage.PrefixDevelopment != "" {
		return []string{update.CommitMessage.PrefixDevelopment}
	}

	return []string{update.CommitMessage.Prefix}
}
