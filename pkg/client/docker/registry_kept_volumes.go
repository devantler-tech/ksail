package docker

import (
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
)

// KeptRegistryVolume is the storage of a deleted registry that Docker did not remove with it.
type KeptRegistryVolume struct {
	// Registry is the name of the registry's container, which is gone.
	Registry string
	// Volume is empty when Docker did not say which volume the registry used.
	Volume string
	// Err is what Docker answered.
	Err error
}

// InUse reports whether the volume stays because another container uses it.
func (v KeptRegistryVolume) InUse() bool {
	return v.Volume != "" && cerrdefs.IsConflict(v.Err)
}

// KeptVolumesError is returned when registries were deleted as asked, but not all of their storage.
type KeptVolumesError struct {
	Volumes []KeptRegistryVolume
}

func (e *KeptVolumesError) Error() string {
	details := make([]string, 0, len(e.Volumes))
	for _, kept := range e.Volumes {
		details = append(details, fmt.Sprintf(
			"registry %s, volume %q: %v", kept.Registry, kept.Volume, kept.Err,
		))
	}

	return "docker kept registry storage: " + strings.Join(details, "; ")
}

// keptVolumesError returns nil when nothing was kept.
func keptVolumesError(kept []KeptRegistryVolume) error {
	if len(kept) == 0 {
		return nil
	}

	return &KeptVolumesError{Volumes: kept}
}
