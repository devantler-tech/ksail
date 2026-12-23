package ciharness_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const skillNoticesPath = ".agents/THIRD-PARTY-NOTICES.md"

var (
	skillUpstream = regexp.MustCompile(
		`(?m)^\s+github-repo:\s*["']?https://github\.com/([^\s"']+)`,
	)
	skillLicenseLink = regexp.MustCompile(`\]\((skills/[^/)]+/LICENSE[^/)]*)\)`)
)

// TestEveryThirdPartySkillHasANotice fails when an installed skill from outside devantler-tech is
// missing from the notices file: it needs a table row and a section with its upstream's terms.
func TestEveryThirdPartySkillHasANotice(t *testing.T) {
	t.Parallel()

	notices := string(readRepoFile(t, skillNoticesPath))
	filter := workflowContractFilterPatterns(t)
	skills, err := os.ReadDir(filepath.Join("..", "..", ".agents", "skills"))
	require.NoError(t, err)

	checked := 0

	var missing []string

	for _, skill := range skills {
		if !skill.IsDir() {
			continue
		}

		manifestPath := ".agents/skills/" + skill.Name() + "/SKILL.md"

		match := skillUpstream.FindStringSubmatch(string(readRepoFile(t, manifestPath)))
		require.NotNilf(t, match, "skill %s has no metadata.github-repo", skill.Name())

		upstream := match[1]
		if strings.HasPrefix(upstream, "devantler-tech/") {
			continue
		}

		checked++

		assert.Truef(t, contractFilterMatches(t, filter, manifestPath),
			"the todos-contract filter in ci.yaml must run this test when %s changes", manifestPath)

		if !strings.Contains(notices, "\n| `"+skill.Name()+"` | ["+upstream+"](") {
			missing = append(missing, "a row for "+skill.Name()+" from "+upstream)
		}

		if !hasLicenseTerms(t, notices, upstream) {
			missing = append(missing, "a section with the license of "+upstream)
		}
	}

	assert.Emptyf(t, missing, "add these to %s", skillNoticesPath)
	assert.Positive(t, checked, "found no third-party skills to check")
	assert.True(t, contractFilterMatches(t, filter, skillNoticesPath),
		"the todos-contract filter in ci.yaml must run this test when the notices change")
}

// hasLicenseTerms reports whether the upstream's section holds its license terms, either in the
// section itself or in a license file beside the skill that the section links to. The "AS IS"
// disclaimer, which the MIT, BSD and Apache licenses all carry, tells terms from a bare mention.
func hasLicenseTerms(t *testing.T, notices, upstream string) bool {
	t.Helper()

	_, section, found := strings.Cut(notices, "\n## "+upstream+"\n")
	if !found {
		return false
	}

	// The added newline keeps an empty section from running on into the next one.
	section, _, _ = strings.Cut("\n"+section, "\n## ")

	if link := skillLicenseLink.FindStringSubmatch(section); link != nil {
		section += string(readRepoFile(t, ".agents/"+link[1]))
	}

	return strings.Contains(section, `"AS IS"`)
}
