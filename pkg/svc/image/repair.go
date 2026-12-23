package image

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

// maxParallelImageRepairs bounds the images one node exports, and fetches again
// when needed, at the same time.
const maxParallelImageRepairs = 4

func (e *Exporter) tryExportImagesWithRepair(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	platform string,
	images []string,
	repairImages []string,
	resolveImages []string,
) ([]string, error) {
	exportErr := e.tryExportImages(ctx, nodeName, tmpPath, platform, images)
	if exportErr == nil || !isMissingContentError(exportErr) {
		return images, exportErr
	}

	// Every outcome below names what the repair did, so a missing-content failure
	// says whether a repair ran and why it did not help. A successful repair stays
	// silent.
	if len(repairImages) == 0 {
		return images, fmt.Errorf(
			"%w (content repair skipped: no images were named, "+
				"so a whole-cluster export is not re-pulled)",
			exportErr,
		)
	}

	repairTargets := strings.Join(repairImages, ", ")

	successfulRepairRefs, refreshErr := e.refreshImageContent(ctx, nodeName, platform, repairImages)
	if refreshErr != nil {
		return images, fmt.Errorf(
			"%w (content repair of %s failed: %w)",
			exportErr,
			repairTargets,
			refreshErr,
		)
	}

	refreshedImages := images
	if len(resolveImages) > 0 {
		refreshedImages = e.resolveSpecifiedImages(ctx, nodeName, resolveImages, nil)
	}

	refreshedImages = preferSuccessfulRepairRefs(refreshedImages, successfulRepairRefs)

	err := e.tryExportImages(ctx, nodeName, tmpPath, platform, refreshedImages)
	if err != nil {
		return refreshedImages, fmt.Errorf(
			"%w (content repair of %s succeeded, but the re-export failed: %w)",
			exportErr,
			repairTargets,
			err,
		)
	}

	return refreshedImages, nil
}

// repairAndReExport refreshes the node's containerd content store and re-exports once
// after the exported archive failed its integrity validation.
//
// A silent truncation and a "content digest not found" export failure share one cause —
// an incomplete content store — so this reuses the same refresh-and-re-export remedy that
// tryExportImagesWithRepair applies to the non-zero-exit form.
//
// The refresh is deliberately scoped to repairImages, exactly like the existing repair
// path: those are populated only when the caller named specific images. Without that
// scope a validation failure on a whole-cluster export would re-pull every image in the
// cluster, so the original validation error is returned unchanged instead.
//
// validationErr is the failure that triggered the retry. It is returned when no repair is
// possible, so the caller's error is never replaced by a less specific one.
func (e *Exporter) repairAndReExport(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	outputPath string,
	platform string,
	exportImages []string,
	repairImages []string,
	validationErr error,
) error {
	if len(repairImages) == 0 {
		return validationErr
	}

	successfulRepairRefs, refreshErr := e.refreshImageContent(
		ctx,
		nodeName,
		platform,
		repairImages,
	)
	if refreshErr != nil && len(successfulRepairRefs) == 0 {
		return validationErr
	}

	retryImages := preferSuccessfulRepairRefs(exportImages, successfulRepairRefs)

	err := e.tryExportImages(ctx, nodeName, tmpPath, platform, retryImages)
	if err != nil {
		return fmt.Errorf("%w (re-export after content repair also failed: %w)", validationErr, err)
	}

	err = e.copyFromContainer(ctx, nodeName, tmpPath, outputPath)
	if err != nil {
		return fmt.Errorf(
			"failed to copy export file from container after content repair: %w",
			err,
		)
	}

	// A second failure is terminal: the content store did not recover, and retrying again
	// would loop on the same cause.
	err = ValidateExportedTar(outputPath)
	if err != nil {
		return fmt.Errorf("%w (persisted after content repair and re-export)", err)
	}

	return nil
}

func (e *Exporter) fallbackExportImages(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	platform string,
	images []string,
	bulkErr error,
) error {
	successfulImages, failedImages, failures := e.exportImagesOneByOne(
		ctx,
		nodeName,
		tmpPath,
		platform,
		images,
	)
	if e.ociOnly && len(failures) > 0 {
		return fmt.Errorf(
			"%w: node %s could not export every required image "+
				"(initial bulk export error: %w; individual export errors: %w)",
			ErrIncompleteExport,
			nodeName,
			bulkErr,
			errors.Join(failures...),
		)
	}

	if len(successfulImages) == 0 {
		return fmt.Errorf(
			"ctr export failed for all images during individual export attempts "+
				"(initial bulk export error: %w; individual export errors: %w)",
			bulkErr,
			errors.Join(failures...),
		)
	}

	logFailedImageExports(failedImages)

	err := e.tryExportImages(ctx, nodeName, tmpPath, platform, successfulImages)
	if err != nil {
		return fmt.Errorf("ctr export failed: %w", err)
	}

	return nil
}

func logFailedImageExports(failedImages []string) {
	if len(failedImages) == 0 {
		return
	}

	fmt.Fprintf(
		os.Stderr,
		"warning: failed to export %d image(s): %s\n",
		len(failedImages),
		strings.Join(failedImages, ", "),
	)
}

func (e *Exporter) refreshImageContent(
	ctx context.Context,
	nodeName string,
	platform string,
	imageRefs []string,
) (map[string]string, error) {
	successfulRefs := make(map[string]string, len(imageRefs))

	var errs []error

	for _, imageRef := range imageRefs {
		successfulRef, err := e.refreshSingleImageContent(ctx, nodeName, platform, imageRef)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		successfulRefs[imageRef] = successfulRef
	}

	if len(errs) > 0 {
		return successfulRefs, errors.Join(errs...)
	}

	return successfulRefs, nil
}

func (e *Exporter) refreshSingleImageContent(
	ctx context.Context,
	nodeName string,
	platform string,
	imageRef string,
) (string, error) {
	successfulRef := ""

	var errs []error

	for _, candidate := range repairPullCandidates(imageRef) {
		// Remove the image reference before pulling. When containerd is configured
		// with discard_unpacked_layers=true (Kind's default), a re-pull of an image
		// whose snapshot already exists is a no-op — containerd skips re-downloading
		// the content blobs because the snapshot is still live. Removing the image ref
		// first forces a genuinely fresh pull that downloads all content blobs.
		// Running containers are unaffected: their snapshot leases keep the overlayfs
		// mounts alive regardless of whether the image ref exists.
		_, _ = e.executor.ExecInContainer(
			ctx,
			nodeName,
			buildCtrImagesRmCommand(candidate),
		)

		_, err := e.executor.ExecInContainer(
			ctx,
			nodeName,
			buildCtrPullCommand(e.hostsDir, platform, candidate),
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", candidate, err))

			continue
		}

		// Content fetch re-downloads blobs into the content store without unpacking,
		// keeping them present for the subsequent ctr export call even when
		// discard_unpacked_layers=true would otherwise discard them after unpacking.
		_, _ = e.executor.ExecInContainer(
			ctx,
			nodeName,
			buildCtrContentFetchCommand(e.hostsDir, platform, candidate),
		)

		if successfulRef == "" || preferBaseRef(successfulRef, candidate) {
			successfulRef = candidate
		}
	}

	if successfulRef != "" {
		return successfulRef, nil
	}

	return "", errors.Join(errs...)
}

func buildCtrImagesRmCommand(imageRef string) []string {
	return []string{
		ctrCommand,
		ctrNamespaceArg,
		ctrImages,
		"rm",
		imageRef,
	}
}

func buildCtrPullCommand(hostsDir, platform, imageRef string) []string {
	return []string{
		ctrCommand,
		ctrNamespaceArg,
		ctrImages,
		"pull",
		// ctr ignores the mirrors of the node without this, and accepts a folder that does not exist.
		"--hosts-dir",
		hostsDir,
		"--platform",
		platform,
		imageRef,
	}
}

func buildCtrContentFetchCommand(hostsDir, platform, imageRef string) []string {
	return []string{
		ctrCommand,
		ctrNamespaceArg,
		"content",
		"fetch",
		"--hosts-dir",
		hostsDir,
		"--platform",
		platform,
		imageRef,
	}
}

func isMissingContentError(err error) bool {
	if err == nil {
		return false
	}

	errText := err.Error()

	return strings.Contains(errText, "failed to get reader: content digest") &&
		strings.Contains(errText, "not found")
}

// tryExportImages attempts to export a set of images using ctr.
func (e *Exporter) tryExportImages(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	platform string,
	images []string,
) error {
	// Build ctr export command with platform flag
	// The --platform flag is critical for multi-arch images: containerd may have
	// image manifests listing multiple platforms (e.g., linux/amd64, linux/arm64),
	// but only the layers for the running platform are actually downloaded.
	// Without --platform, ctr tries to export all platforms and fails with
	// "content digest not found" for missing platform layers.
	cmd := make([]string, 0, 8+len(images)) //nolint:mnd // fixed args + optional flag + images
	cmd = append(
		cmd,
		ctrCommand,
		ctrNamespaceArg,
		ctrImages,
		"export",
		"--platform",
		platform,
	)

	if e.localExport {
		cmd = append(cmd, "--local")
	}

	if e.ociOnly {
		cmd = append(cmd, "--skip-manifest-json")
	}

	cmd = append(cmd, tmpPath)
	// Two requested aliases can resolve to one local name; naming it twice would
	// publish duplicate descriptors, so pass each operand once on every attempt.
	cmd = append(cmd, uniqueImageRefs(images)...)

	_, err := e.executor.ExecInContainer(ctx, nodeName, cmd)

	return err
}

func (e *Exporter) tryExportSingleImageWithRepair(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	platform string,
	image string,
) (string, error) {
	err := e.tryExportImages(ctx, nodeName, tmpPath, platform, []string{image})
	if err == nil || !isMissingContentError(err) {
		return image, err
	}

	successfulRef, refreshErr := e.refreshSingleImageContent(ctx, nodeName, platform, image)
	if refreshErr != nil {
		return image, fmt.Errorf("%w (content repair failed: %w)", err, refreshErr)
	}

	reExportErr := e.tryExportImages(ctx, nodeName, tmpPath, platform, []string{successfulRef})
	if reExportErr != nil {
		return successfulRef, fmt.Errorf(
			"%w (content repair succeeded, but the re-export failed: %w)",
			err,
			reExportErr,
		)
	}

	return successfulRef, nil
}

func preferSuccessfulRepairRefs(
	images []string,
	successfulRepairRefs map[string]string,
) []string {
	if len(successfulRepairRefs) == 0 {
		return images
	}

	preferred := make([]string, 0, len(images))
	for _, image := range images {
		if successfulRef, exists := successfulRepairRefs[image]; exists {
			preferred = append(preferred, successfulRef)

			continue
		}

		preferred = append(preferred, image)
	}

	return preferred
}

// exportAttempt is the outcome of exporting one image on its own.
type exportAttempt struct {
	ref string
	err error
}

// exportImagesOneByOne tests each image individually and returns the list of
// images that can be successfully exported, the list of failed images, and one
// error per failed image naming it, all in the order of images.
//
// A Kind node drops an image's layers once they are unpacked, so a whole-cluster
// export can fetch every image again here. A few images are therefore handled at
// once. Names of one repository stay in order: repairing one of them removes and
// pulls references that another can be using.
func (e *Exporter) exportImagesOneByOne(
	ctx context.Context,
	nodeName string,
	tmpPath string,
	platform string,
	images []string,
) ([]string, []string, []error) {
	attempts := make([]exportAttempt, len(images))

	var group errgroup.Group

	group.SetLimit(maxParallelImageRepairs)

	for number, indexes := range indexesByRepository(images) {
		group.Go(func() error {
			// Removing an archive outlives a cancellation, so an export that was
			// cancelled must not start one more for every image that still waits.
			err := ctx.Err()
			if err != nil {
				for _, index := range indexes {
					attempts[index].err = err
				}

				return nil
			}

			archive := tmpPath
			if number > 0 {
				archive = tmpPath + "." + strconv.Itoa(number)

				defer e.removeNodeArchive(ctx, nodeName, archive)
			} else {
				// The caller removes this one again, also after a cancellation.
				defer func() {
					_, _ = e.executor.ExecInContainer(
						ctx, nodeName, []string{"rm", "-f", archive},
					)
				}()
			}

			for _, index := range indexes {
				ref, err := e.tryExportSingleImageWithRepair(
					ctx, nodeName, archive, platform, images[index],
				)
				attempts[index] = exportAttempt{ref: ref, err: err}
			}

			return nil
		})
	}

	_ = group.Wait()

	return splitExportAttempts(images, attempts)
}

// indexesByRepository groups the positions of images that name the same
// repository, in the order the repositories first appear.
func indexesByRepository(images []string) [][]int {
	groups := make([][]int, 0, len(images))
	positions := make(map[string]int, len(images))

	for index, imageRef := range images {
		repository := imageRepository(NormalizeImageRef(imageRef))

		position, exists := positions[repository]
		if !exists {
			position = len(groups)
			positions[repository] = position

			groups = append(groups, nil)
		}

		groups[position] = append(groups[position], index)
	}

	return groups
}

func splitExportAttempts(
	images []string,
	attempts []exportAttempt,
) ([]string, []string, []error) {
	successful := make([]string, 0, len(images))
	failed := make([]string, 0, len(images))

	var failures []error

	for index, attempt := range attempts {
		if attempt.err == nil {
			successful = append(successful, attempt.ref)

			continue
		}

		failed = append(failed, images[index])
		failures = append(failures, fmt.Errorf("%s: %w", images[index], attempt.err))
	}

	return successful, failed, failures
}
