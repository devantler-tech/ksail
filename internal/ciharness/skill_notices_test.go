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

var skillUpstream = regexp.MustCompile(`(?m)^\s+github-repo:\s*["']?https://github\.com/([^\s"']+)`)

// TestEveryThirdPartySkillHasANotice fails when an installed skill from outside devantler-tech is
// missing from the notices file: it needs a table row and a section with its upstream's terms.
func TestEveryThirdPartySkillHasANotice(t *testing.T) {
	t.Parallel()

	notices := string(readRepoFile(t, skillNoticesPath))
	skills, err := os.ReadDir(filepath.Join("..", "..", ".agents", "skills"))
	require.NoError(t, err)

	checked := 0

	var missing []string

	for _, skill := range skills {
		if !skill.IsDir() {
			continue
		}

		manifest := string(readRepoFile(t, ".agents/skills/"+skill.Name()+"/SKILL.md"))

		match := skillUpstream.FindStringSubmatch(manifest)
		require.NotNilf(t, match, "skill %s has no metadata.github-repo", skill.Name())

		upstream := match[1]
		if strings.HasPrefix(upstream, "devantler-tech/") {
			continue
		}

		checked++

		if !strings.Contains(notices, "\n| `"+skill.Name()+"` | ["+upstream+"](") {
			missing = append(missing, "a row for "+skill.Name()+" from "+upstream)
		}

		if !strings.Contains(notices, "\n## "+upstream+"\n") {
			missing = append(missing, "a section with the license of "+upstream)
		}
	}

	assert.Emptyf(t, missing, "add these to %s", skillNoticesPath)
	assert.Positive(t, checked, "found no third-party skills to check")
	assert.True(t, contractFilterMatches(t, workflowContractFilterPatterns(t), skillNoticesPath),
		"the todos-contract filter in ci.yaml must run this test when only .agents changes")
}
