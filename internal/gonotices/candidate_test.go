package gonotices_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/gonotices"
	"github.com/stretchr/testify/require"
)

const (
	candidateFixtureReceipt = ".github/go-notice-receipts.json"
	candidateFixtureNotice  = "notices/go/cli-linux-amd64/THIRD_PARTY_NOTICES.txt"
)

func TestPreserveCandidatePublishesCompleteSetWithoutWritingSource(t *testing.T) {
	t.Parallel()

	for _, stalePath := range []string{candidateFixtureNotice, candidateFixtureReceipt} {
		t.Run(stalePath, func(t *testing.T) {
			t.Parallel()
			payloads := receiptPayloadFixtures(t)
			source := committedNoticeFixture(t, payloads)
			report := candidateRootFixture(t)
			stale := []byte("previously committed material\n")
			staleFile := filepath.Join(source, stalePath)
			require.NoError(t, os.WriteFile(staleFile, stale, 0o600))

			preserved, err := gonotices.PreserveCandidate(source, report, payloads)
			require.NoError(t, err)
			require.True(t, preserved)

			entries, err := fs.ReadDir(report.FS(), ".")
			require.NoError(t, err)
			require.Len(t, entries, 1, "private staging directory must be gone")
			require.Equal(t, "notice-candidate", entries[0].Name())
			candidate := filepath.Join(report.Name(), entries[0].Name())

			for target, payload := range payloads {
				require.NoError(t, gonotices.Verify(candidate, target, payload))
			}

			require.NoError(t, gonotices.VerifyReceipt(candidate, payloads))
			actual, err := os.ReadFile(staleFile)
			require.NoError(t, err)
			require.Equal(t, stale, actual)
		})
	}
}

func TestPreserveCandidateSkipsCurrentNoticeSet(t *testing.T) {
	t.Parallel()

	payloads := receiptPayloadFixtures(t)
	source := committedNoticeFixture(t, payloads)
	report := candidateRootFixture(t)

	preserved, err := gonotices.PreserveCandidate(source, report, payloads)
	require.NoError(t, err)
	require.False(t, preserved)

	entries, err := fs.ReadDir(report.FS(), ".")
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestPreserveCandidateRefusesIncompleteOrUnsafeEvidence(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"missing-target", "invalid-payload", "linked-committed-receipt"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			payloads := receiptPayloadFixtures(t)
			source := t.TempDir()
			report := candidateRootFixture(t)

			switch scenario {
			case "missing-target":
				delete(payloads, "desktop-windows-amd64")
			case "invalid-payload":
				payloads["cli-linux-amd64"] = payloads["cli-windows-amd64"]
			case "linked-committed-receipt":
				require.NoError(t, os.Mkdir(filepath.Join(source, ".github"), 0o700))
				outside := filepath.Join(t.TempDir(), "receipt")
				require.NoError(t, os.WriteFile(outside, []byte("foreign receipt"), 0o600))
				symlinkNoticeFixture(t, outside, filepath.Join(source, candidateFixtureReceipt))
			}

			preserved, err := gonotices.PreserveCandidate(source, report, payloads)
			require.ErrorIs(t, err, gonotices.ErrIncomplete)
			require.False(t, preserved)

			entries, err := fs.ReadDir(report.FS(), ".")
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func committedNoticeFixture(t *testing.T, payloads map[string]gonotices.Payload) string {
	t.Helper()

	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".github"), 0o700))

	for target, payload := range payloads {
		require.NoError(t, gonotices.Write(root, target, payload))
	}

	require.NoError(t, gonotices.WriteReceipt(root, payloads))

	return root
}

func candidateRootFixture(t *testing.T) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })

	return root
}
