package k9s_test

import (
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/k9s"
	"github.com/stretchr/testify/assert"
)

func TestStateFolder(t *testing.T) {
	t.Parallel()

	home, chosen := t.TempDir(), t.TempDir()

	assert.Equal(
		t,
		filepath.Join(home, ".local", "state", "k9s"),
		k9s.StateFolder("linux", home, ""),
	)
	assert.Equal(
		t,
		filepath.Join(home, ".local", "state", "k9s"),
		k9s.StateFolder("linux", home, "relative"),
	)
	assert.Equal(
		t,
		filepath.Join(home, "Library", "Application Support", "k9s"),
		k9s.StateFolder("darwin", home, ""),
	)
	assert.Equal(t, filepath.Join(chosen, "k9s"), k9s.StateFolder("darwin", home, chosen))
}
