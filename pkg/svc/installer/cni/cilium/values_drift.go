package ciliuminstaller

import (
	"context"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/helmutil"
)

// RenderedValues returns the user-supplied values Install sends to Helm for a
// new Cilium release, as Helm stores them on it. An existing VCluster release
// keeps the pod range it was installed with (see releaseSpec).
func (c *Installer) RenderedValues() (map[string]any, error) {
	client, err := c.GetClient()
	if err != nil {
		return nil, fmt.Errorf("cilium values client: %w", err)
	}

	base := c.valuesBase(client, c.chartSpec())

	//nolint:wrapcheck // helmutil already wraps with the component name
	return base.RenderedValues()
}

// ValuesDrifted reports whether the installed Cilium release carries other
// user-supplied values than the ones this installer renders (ksail#7722).
//
// [helmutil.Base.ValuesDrifted] reads release ownership from the same storage
// labels Install checks, so a release Install would skip (owned by Flux or
// Argo CD) never reports a reconcile that would not happen. A missing release
// is not drift either: installing it is the cluster.cni field's job.
func (c *Installer) ValuesDrifted(ctx context.Context) (bool, error) {
	client, err := c.GetClient()
	if err != nil {
		return false, fmt.Errorf("cilium values client: %w", err)
	}

	spec, err := c.releaseSpec(ctx, client)
	if err != nil {
		return false, err
	}

	//nolint:wrapcheck // helmutil already wraps with the component name
	return c.valuesBase(client, spec).ValuesDrifted(ctx)
}

// StoppedWorkloads returns the workloads of the installed Cilium release that are gone or scaled to
// 0, see [helmutil.Base.StoppedWorkloads].
func (c *Installer) StoppedWorkloads(ctx context.Context) ([]string, error) {
	client, err := c.GetClient()
	if err != nil {
		return nil, fmt.Errorf("cilium workloads client: %w", err)
	}

	//nolint:wrapcheck // helmutil already wraps with the component name
	return c.valuesBase(client, c.chartSpec()).StoppedWorkloads(ctx)
}

// valuesBase wraps the chart spec Install uses, so the comparison reads the
// values of exactly the release Install would upgrade.
func (c *Installer) valuesBase(client helm.Interface, spec *helm.ChartSpec) *helmutil.Base {
	return helmutil.NewBase(spec.ReleaseName, client, c.GetTimeout(), nil, spec)
}
