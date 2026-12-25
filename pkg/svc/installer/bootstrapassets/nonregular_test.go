//go:build !windows

package bootstrapassets_test

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
	"github.com/stretchr/testify/require"
)

// Only regular files are approved: a link could change its target after the check, and a pipe
// could make KSail wait forever.
func TestStageVerifiedRefusesAnythingButRegularFiles(t *testing.T) {
	t.Parallel()

	for name, replace := range map[string]func(path string) error{
		"link": func(path string) error {
			target := path + ".original"

			err := os.Rename(path, target)
			if err != nil {
				return fmt.Errorf("move the approved file: %w", err)
			}

			return os.Symlink(filepath.Base(target), path)
		},
		"pipe": func(path string) error {
			err := os.Remove(path)
			if err != nil {
				return fmt.Errorf("remove the approved file: %w", err)
			}

			return syscall.Mkfifo(path, 0o600)
		},
		"folder": func(path string) error {
			err := os.Remove(path)
			if err != nil {
				return fmt.Errorf("remove the approved file: %w", err)
			}

			return os.Mkdir(path, 0o700)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			pins := writeAssetFixture(t, root)
			require.NoError(t, replace(filepath.Join(root, bootstrapassets.HetznerChart)))

			_, cleanup, err := bootstrapassets.StageVerified(t.Context(), root, pins)
			require.ErrorContains(t, err, bootstrapassets.HetznerChart+" must be a regular file")
			require.Nil(t, cleanup)
		})
	}
}
