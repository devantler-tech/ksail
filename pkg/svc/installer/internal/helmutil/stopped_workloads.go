package helmutil

import (
	"context"
	"fmt"
)

// stoppedWorkloadReader is implemented by Helm clients that can compare a release with the
// workloads that run.
type stoppedWorkloadReader interface {
	StoppedWorkloads(ctx context.Context, releaseName, namespace string) ([]string, error)
}

// StoppedWorkloads returns the workloads of the installed release that are gone from the cluster or
// scaled to 0. Installing the chart again brings them back (ksail#9462).
//
// A missing release is the spec field's job to install, and one that Flux or Argo CD owns is left
// to them, as Install does.
func (b *Base) StoppedWorkloads(ctx context.Context) ([]string, error) {
	reader, ok := b.client.(stoppedWorkloadReader)
	if !ok {
		return nil, nil
	}

	managed, err := b.ksailManagedReleaseExists(ctx)
	if err != nil || !managed {
		return nil, err
	}

	stopped, err := reader.StoppedWorkloads(ctx, b.spec.ReleaseName, b.spec.Namespace)
	if err != nil {
		return nil, fmt.Errorf("%s: read running workloads: %w", b.name, err)
	}

	return stopped, nil
}
