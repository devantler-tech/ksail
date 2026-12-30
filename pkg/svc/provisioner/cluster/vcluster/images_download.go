package vclusterprovisioner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	vclusterconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/vcluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/retry"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	loftlog "github.com/loft-sh/log"
	"github.com/loft-sh/vcluster/pkg/cli/flags"
	"github.com/loft-sh/vcluster/pkg/cli/oci"
)

// downloadFolderMode is the mode vCluster gives its own download folders.
const downloadFolderMode = 0o755

// nodeImage is an image that vCluster unpacks into its own folder before it starts a cluster in Docker.
type nodeImage struct {
	reference string
	// folder is where vCluster looks for the unpacked image. It downloads only what is not there.
	folder string
	unpack func(archive, folder string) error
}

// nodeImages lists what vCluster downloads (pullKubernetesImage and pullVClusterImage in its
// pkg/cli/create_docker.go). If vCluster moves a folder, it downloads that image itself again.
func nodeImages(configPath, kubernetesVersion, vClusterVersion string) []nodeImage {
	folder := filepath.Join(filepath.Dir(configPath), "docker")

	return []nodeImage{
		{
			reference: "ghcr.io/loft-sh/kubernetes:" + kubernetesVersion + "-full",
			folder:    filepath.Join(folder, "kubernetes", kubernetesVersion),
			unpack: func(archive, target string) error {
				return oci.Extract(archive, "/kubernetes", target)
			},
		},
		{
			reference: distributionImageRepository + ":" + vClusterVersion,
			folder:    filepath.Join(folder, "vcluster", vClusterVersion),
			unpack: func(archive, target string) error {
				return oci.ExtractFile(archive, "/vcluster", filepath.Join(target, "vcluster"))
			},
		},
	}
}

// prepareNodeImages downloads what vCluster is about to need. vCluster takes the Kubernetes version from the same
// values.
func (p *Provisioner) prepareNodeImages(
	ctx context.Context,
	globalFlags *flags.GlobalFlags,
	logger loftlog.Logger,
) error {
	versions, err := loadControllerManagerCompatibilityConfig(
		vclusterconfigmanager.DefaultKubernetesVersion, p.valuesPath, true,
	)
	if err != nil {
		return err
	}

	images := nodeImages(
		globalFlags.Config,
		versions.kubernetesVersion,
		strings.TrimPrefix(vclusterconfigmanager.ChartVersion(), "v"),
	)

	return downloadNodeImages(ctx, images, logger, createRetryDelay, downloadNodeImage)
}

// downloadFn matches downloadNodeImage for dependency injection.
type downloadFn func(ctx context.Context, image nodeImage, logger loftlog.Logger) error

// downloadNodeImages downloads the node images before vCluster needs them, and tries again after an error that
// may pass.
//
// vCluster's own download writes the progress of several layers to one buffer at the same time, and that can
// crash the whole process (#9519).
//
// This has its own retries, outside createWithRetry. Those delete the cluster before the next attempt, and a
// failed download says nothing about a cluster that may already run under this name.
func downloadNodeImages(
	ctx context.Context,
	images []nodeImage,
	logger loftlog.Logger,
	retryDelay time.Duration,
	download downloadFn,
) error {
	return retry.Do(ctx, retry.Config{ //nolint:wrapcheck // identity preserved
		MaxAttempts: createMaxAttempts,
		RetryDelay:  retryDelay,
		Attempt: func(ctx context.Context) error {
			for _, image := range images {
				err := download(ctx, image, logger)
				if err != nil {
					return err
				}
			}

			return nil
		},
		IsTransient: isTransientCreateError,
		Logf:        logger.Warnf,
		WrapNonTransient: func(err error) error {
			return fmt.Errorf("failed to download the vCluster node images: %w", err)
		},
		WrapExhausted: func(attempts int, err error) error {
			return fmt.Errorf(
				"failed to download the vCluster node images after %d attempts: %w", attempts, err,
			)
		},
	})
}

// downloadNodeImage unpacks an image into its folder, unless the folder is already there. The folder appears
// only when it is complete.
func downloadNodeImage(ctx context.Context, image nodeImage, logger loftlog.Logger) error {
	if folderExists(image.folder) {
		return nil
	}

	logger.Infof("Pulling image %s...", image.reference)

	archive, err := os.MkdirTemp("", "ksail-vcluster-image-*")
	if err != nil {
		return fmt.Errorf("create folder for %s: %w", image.reference, err)
	}

	defer func() { _ = os.RemoveAll(archive) }()

	err = saveImage(ctx, image.reference, archive)
	if err != nil {
		return err
	}

	parent := filepath.Dir(image.folder)

	err = os.MkdirAll(parent, downloadFolderMode)
	if err != nil {
		return fmt.Errorf("create %s: %w", parent, err)
	}

	unpacked, err := os.MkdirTemp(parent, ".ksail-*")
	if err != nil {
		return fmt.Errorf("create folder for %s: %w", image.reference, err)
	}

	defer func() { _ = os.RemoveAll(unpacked) }()

	err = image.unpack(archive, unpacked)
	if err != nil {
		return fmt.Errorf("unpack %s: %w", image.reference, err)
	}

	err = os.Chmod(unpacked, downloadFolderMode)
	if err != nil {
		return fmt.Errorf("open up %s: %w", unpacked, err)
	}

	err = os.Rename(unpacked, image.folder)
	// Another KSail may have put the same image there in the meantime.
	if err != nil && !folderExists(image.folder) {
		return fmt.Errorf("move %s into place: %w", image.reference, err)
	}

	return nil
}

func folderExists(path string) bool {
	_, err := os.Stat(path)

	return !errors.Is(err, fs.ErrNotExist)
}

// saveImage writes the image for this machine's processor to an OCI layout folder.
func saveImage(ctx context.Context, reference, folder string) error {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return fmt.Errorf("read image name %s: %w", reference, err)
	}

	image, err := remote.Image(
		ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: runtime.GOARCH}),
	)
	if err != nil {
		return fmt.Errorf("pull image %s: %w", reference, err)
	}

	archive, err := layout.Write(folder, empty.Index)
	if err != nil {
		return fmt.Errorf("prepare folder for %s: %w", reference, err)
	}

	err = archive.AppendImage(image)
	if err != nil {
		return fmt.Errorf("pull image %s: %w", reference, err)
	}

	return nil
}
