package cluster_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An earlier update left servers to replace. No setting says so, so the update has to ask before
// it deletes them, on every way that leads there.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUnfinishedServerReplacementNeedsAnAnswer(t *testing.T) {
	for name, test := range map[string]struct {
		imageChanged bool
		answer       string
		args         []string
		refusal      error
		proceeds     bool
	}{
		"--force-drain without a wipe": {
			imageChanged: true, args: []string{"--force-drain"},
			refusal: clusterupdate.ErrRollingRecreateRequired,
		},
		"no terminal":                      {imageChanged: true, refusal: clusterupdate.ErrRollingRecreateRequired},
		"declined":                         {imageChanged: true, answer: "no\n"},
		"agreed":                           {imageChanged: true, answer: "yes\n", proceeds: true},
		"--yes":                            {imageChanged: true, args: []string{"--yes"}, proceeds: true},
		"no terminal, by a regular change": {refusal: clusterupdate.ErrRollingRecreateRequired},
		"declined, by a regular change":    {answer: "no\n"},
		"agreed, by a regular change":      {answer: "yes\n", proceeds: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return test.answer != "" }))
			t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(test.answer)))

			provisioner := waitingUpgraderFake(countChange("workers", "1", "3"))
			provisioner.imageChanged = test.imageChanged
			provisioner.pendingServers = true

			stdout, _, err := executeUpdateCommandIn(
				t, provisioner, waitingTalosConfig(t), test.args...,
			)
			require.ErrorIs(t, err, test.refusal)

			if !test.proceeds {
				assert.Empty(t, provisioner.upgrades)
				assert.Zero(t, provisioner.updates)
				assert.Empty(t, provisioner.allowed)

				return
			}

			require.NotEmpty(t, provisioner.allowed)
			assert.Equal(t, []string{"pool-1", "pool-2"}, provisioner.allowed[0])
			assert.NotEmpty(t, provisioner.upgrades)
			assert.Equal(t, 1, provisioner.updates)
			assert.Equal(
				t,
				strings.Count(test.answer, "yes"),
				strings.Count(stdout, "Type \"yes\""),
			)
		})
	}
}
