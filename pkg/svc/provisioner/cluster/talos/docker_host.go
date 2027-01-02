package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	mobymount "github.com/moby/moby/api/types/mount"
)

// ErrDockerHostKernelTooOld is returned when the Linux kernel that runs the Docker
// containers cannot start the selected Talos version.
var ErrDockerHostKernelTooOld = errors.New("the Docker host's Linux kernel is too old for Talos")

// minKernelMajor and minKernelMinor name the first Linux kernel on which Talos 1.14 and
// newer can start in a container. They mount /etc in a way that older kernels refuse,
// after which the node runs but its API never answers (siderolabs/talos#14476).
const (
	minKernelMajor = 6
	minKernelMinor = 15
)

// usesNewContainerLayout reports whether the Talos image is version 1.14 or newer, the
// first that mounts /etc itself instead of expecting volumes from the container runtime.
// An image without a readable version counts as new, like the default image.
func usesNewContainerLayout(image string) bool {
	reference, _, _ := strings.Cut(image, "@")

	version, err := versionresolver.ParseVersion(reference[strings.LastIndex(reference, ":")+1:])
	if err != nil {
		return true
	}

	return version.Major > 1 || (version.Major == 1 && version.Minor >= 14)
}

// NodeImage returns the Talos node image for a pinned version, or the default image when
// no version is pinned. The leading "v" is optional.
func NodeImage(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return talosconfigmanager.DefaultTalosImage
	}

	return talosImageRepository + ":v" + strings.TrimPrefix(version, "v")
}

// CheckDockerHostKernel returns ErrDockerHostKernelTooOld when the Docker host cannot run
// the given Talos image. Docker reports the kernel of the machine that runs the containers,
// so the answer is also right when Docker runs in a virtual machine, as on macOS. A kernel
// version that cannot be read is no reason to stop, so it only gives a warning on writer.
func CheckDockerHostKernel(
	ctx context.Context,
	client docker.Client,
	image string,
	writer io.Writer,
) error {
	if !usesNewContainerLayout(image) {
		return nil
	}

	info, err := client.Info(ctx)

	var supported bool

	if err == nil {
		supported, err = supportsTalosDockerKernel(info.KernelVersion)
	}

	if err != nil {
		notify.Warningf(
			writer,
			"could not read the Docker host's kernel version; Talos 1.14 and newer need Linux %d.%d or newer",
			minKernelMajor,
			minKernelMinor,
		)

		return nil //nolint:nilerr // An unknown kernel may well work; the warning says what to check.
	}

	if supported {
		return nil
	}

	return fmt.Errorf(
		"%w: Talos 1.14 and newer need Linux %d.%d or newer, and Docker runs on Linux %s; "+
			"update the system that runs Docker, set spec.cluster.talos.version to a 1.13 version "+
			"such as v1.13.10, or use another distribution such as K3s",
		ErrDockerHostKernelTooOld, minKernelMajor, minKernelMinor, info.KernelVersion,
	)
}

func supportsTalosDockerKernel(kernel string) (bool, error) {
	var major, minor int

	_, err := fmt.Sscanf(kernel, "%d.%d", &major, &minor)
	if err != nil {
		return false, fmt.Errorf("parse Linux kernel version %q: %w", kernel, err)
	}

	return major > minKernelMajor || (major == minKernelMajor && minor >= minKernelMinor), nil
}

// overlayVolumePath is the folder Talos mounts an overlay on. The Talos SDK keeps that list in an
// internal package since 1.15, so nodes that KSail adds repeat it here.
const overlayVolumePath = "/opt"

// legacyVolumePaths returns the folders that Talos 1.13 and older expect as volumes, and
// that the Talos SDK no longer adds. Without them the node stops during boot.
func legacyVolumePaths(image string) []string {
	if usesNewContainerLayout(image) {
		return nil
	}

	return []string{"/etc/cni", "/etc/kubernetes", "/usr/libexec/kubernetes"}
}

// legacyNodeMounts returns legacyVolumePaths as mounts for the Talos SDK.
func legacyNodeMounts(image string) []mobymount.Mount {
	paths := legacyVolumePaths(image)
	mounts := make([]mobymount.Mount, 0, len(paths))

	for _, path := range paths {
		mounts = append(mounts, mobymount.Mount{Type: mobymount.TypeVolume, Target: path})
	}

	return mounts
}
