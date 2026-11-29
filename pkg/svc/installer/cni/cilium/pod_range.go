package ciliuminstaller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// podRangeValue is the chart value holding Cilium's pod ranges.
	podRangeValue = "ipam.operator.clusterPoolIPv4PodCIDRList"

	// vclusterPodRange is the pod range of a new VCluster. The chart's own
	// 10.0.0.0/8 gives the first node 10.0.0.0/24, and a VCluster node uses the
	// machine's DNS server directly. Where that server is 10.0.0.2, as on AWS
	// hosted runners, no pod can ever reach it (ksail#8474). This range also
	// stays clear of the common host ranges and of the nested provider's defaults.
	vclusterPodRange = "10.65.0.0/16"
)

// errPodRangeUnreadable is returned when an installed release stores a pod range
// in a shape Helm values cannot hold.
var errPodRangeUnreadable = errors.New("installed Cilium release has an unreadable pod range")

// vclusterCiliumValues returns VCluster-specific Cilium configuration for a new release.
func vclusterCiliumValues() map[string]string {
	return map[string]string{podRangeValue: `["` + vclusterPodRange + `"]`}
}

// releaseSpec returns the chart specification for the release as it is deployed.
// It differs from chartSpec only for an existing VCluster release: Cilium does not
// support replacing a pod range that nodes already use, so the range that release
// was installed with is kept, including none at all.
func (c *Installer) releaseSpec(
	ctx context.Context,
	client helm.Interface,
) (*helm.ChartSpec, error) {
	spec := c.chartSpec()

	if c.distribution != v1alpha1.DistributionVCluster {
		return spec, nil
	}

	// ReleaseExists answers only for a release whose latest revision is deployed, so
	// a running cluster whose last upgrade failed would look new to it.
	deployed, err := client.GetReleaseValues(ctx, spec.ReleaseName, spec.Namespace)
	if errors.Is(err, helm.ErrReleaseNotFound) {
		return spec, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read the installed cilium values: %w", err)
	}

	podRange, found, err := unstructured.NestedFieldNoCopy(
		deployed, "ipam", "operator", "clusterPoolIPv4PodCIDRList",
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPodRangeUnreadable, err)
	}

	if !found {
		delete(spec.SetJSONVals, podRangeValue)

		return spec, nil
	}

	raw, err := json.Marshal(podRange)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPodRangeUnreadable, err)
	}

	spec.SetJSONVals[podRangeValue] = string(raw)

	return spec, nil
}
