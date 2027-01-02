package gonotices

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/pathutil"
)

const (
	candidateDirectory     = "notice-candidate"
	candidateDirectoryMode = 0o700
)

// PreserveCandidate stores a complete, independently generated notice set in the
// scoped report directory when the committed material is stale or missing.
func PreserveCandidate(source string, report *os.Root, payloads map[string]Payload) (bool, error) {
	if report == nil || !filepath.IsAbs(source) || !ordinaryDirectories(source, ".") {
		return false, ErrIncomplete
	}

	receipt, err := receiptBytes(payloads)
	if err != nil {
		return false, err
	}

	changed, err := committedNoticeSetDiffers(source, payloads, receipt)
	if err != nil || !changed {
		return false, err
	}

	err = publishCandidate(report, payloads, receipt)

	return err == nil, err
}

func committedNoticeSetDiffers(
	source string,
	payloads map[string]Payload,
	receipt []byte,
) (bool, error) {
	changed := false

	for target, payload := range payloads {
		for name, data := range payloadFiles(payload, nil) {
			differs, err := committedNoticeFileDiffers(
				source, "notices/go/"+target+"/"+name, data, maxPayloadBytes,
			)
			if err != nil {
				return false, err
			}

			changed = changed || differs
		}
	}

	differs, err := committedNoticeFileDiffers(
		source, noticeReceiptPath, receipt, maxMaterialBytes,
	)

	return changed || differs, err
}

func committedNoticeFileDiffers(root, name string, expected []byte, limit int64) (bool, error) {
	actual, err := pathutil.ReadRegularFileWithin(root, name, limit)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, ErrIncomplete
	}

	return !bytes.Equal(actual, expected), nil
}

func publishCandidate(report *os.Root, payloads map[string]Payload, receipt []byte) error {
	_, err := report.Lstat(candidateDirectory)
	if !errors.Is(err, fs.ErrNotExist) {
		return ErrIncomplete
	}

	name := ".notice-candidate-" + rand.Text()

	err = report.Mkdir(name, candidateDirectoryMode)
	if err != nil {
		return ErrIncomplete
	}
	defer func() { _ = report.RemoveAll(name) }()

	staging, err := report.OpenRoot(name)
	if err != nil {
		return ErrIncomplete
	}

	writeErr := writeCandidate(staging, payloads, receipt)
	if errors.Join(writeErr, staging.Close()) != nil {
		return ErrIncomplete
	}

	err = report.Rename(name, candidateDirectory)
	if err != nil {
		return ErrIncomplete
	}

	return nil
}

func writeCandidate(staging *os.Root, payloads map[string]Payload, receipt []byte) error {
	for _, name := range []string{"notices", "notices/go", ".github"} {
		err := ensureRecipientDirectory(staging, name)
		if err != nil {
			return err
		}
	}

	for target, payload := range payloads {
		name := "notices/go/" + target

		err := ensureRecipientDirectory(staging, name)
		if err != nil {
			return err
		}

		err = writePayloadFiles(staging, name, payload, nil)
		if err != nil {
			return err
		}
	}

	return writeRecipientFile(staging, noticeReceiptPath, receipt)
}
