package controller

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	eksclient "github.com/devantler-tech/ksail/v7/pkg/client/eks"
	"github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

const workerField = "cluster.workers"

// Only compare fields the provider measured. In particular a zero worker count
// is a measurement, but a missing version is not a measurement.
type comparison struct {
	fields  []string
	changes []clusterupdate.Change
	unknown []string
}

func (c *comparison) compare(field, found, want string) {
	c.fields = append(c.fields, field)
	if found != want {
		c.changes = append(
			c.changes,
			clusterupdate.Change{Field: field, OldValue: found, NewValue: want},
		)
	}
}

func (c *comparison) counts(spec *v1alpha1.ClusterSpec, nodes *clusterupdate.NodeObservation) {
	const planeField = "cluster.controlPlanes"

	planes := cmp.Or(spec.ControlPlanes, 1)
	staticWorkers := spec.Autoscaler.Node.Enabled != v1alpha1.NodeAutoscalerEnabledEnabled &&
		spec.NodeAutoscaling != v1alpha1.NodeAutoscalingEnabled

	// Only the Talos engine has scaling rules. Other distributions use
	// distribution files on the CLI and the two Cluster fields in the operator.
	if spec.Distribution != v1alpha1.DistributionTalos {
		c.compare(planeField, strconv.Itoa(int(nodes.ControlPlanes)), strconv.Itoa(int(planes)))

		if staticWorkers {
			c.compare(
				workerField,
				strconv.Itoa(int(nodes.Workers)),
				strconv.Itoa(int(spec.Workers)),
			)
		}

		return
	}

	c.fields = append(c.fields, planeField)
	want := &v1alpha1.ClusterSpec{ControlPlanes: planes}
	found := &v1alpha1.ClusterSpec{ControlPlanes: nodes.ControlPlanes}

	if staticWorkers {
		c.fields = append(c.fields, workerField)
		want.Workers, found.Workers = spec.Workers, nodes.Workers
	}

	c.talos(spec, nodes, want, found)
	engine := diff.NewEngine(spec.Distribution, spec.Provider)
	result := engine.ComputeDiff(found, want, nil, nil)
	c.changes = append(c.changes, result.AllChanges()...)
}

func (c *comparison) talos(
	spec *v1alpha1.ClusterSpec,
	nodes *clusterupdate.NodeObservation,
	want, found *v1alpha1.ClusterSpec,
) {
	if strings.TrimSpace(spec.Talos.Version) == "" || spec.Provider != v1alpha1.ProviderDocker {
		return
	}

	const field = "cluster.talos.version"
	if nodes.TalosVersion == "" {
		c.unknown = append(c.unknown, field)

		return
	}

	c.fields = append(c.fields, field)
	want.Talos.Version = strings.TrimPrefix(strings.TrimSpace(spec.Talos.Version), "v")
	found.Talos.Version = strings.TrimPrefix(strings.TrimSpace(nodes.TalosVersion), "v")
}

func (c *comparison) serverTypes(cluster *v1alpha1.Cluster, nodes *clusterupdate.NodeObservation) {
	want := &v1alpha1.ProviderSpec{}
	found := &v1alpha1.ProviderSpec{}
	hetzner := cluster.Spec.Provider.Hetzner

	const (
		cpType     = "provider.hetzner.controlPlaneServerType"
		workerType = "provider.hetzner.workerServerType"
	)

	if nodes.ControlPlaneServerType == "" {
		c.unknown = append(c.unknown, cpType)
	} else {
		c.fields = append(c.fields, cpType)
		found.Hetzner.ControlPlaneServerType = nodes.ControlPlaneServerType
		want.Hetzner.ControlPlaneServerType = hetzner.ControlPlaneServerType
	}

	if nodes.Workers > 0 {
		if nodes.WorkerServerType == "" {
			c.unknown = append(c.unknown, workerType)
		} else {
			c.fields = append(c.fields, workerType)
			found.Hetzner.WorkerServerType = nodes.WorkerServerType
			want.Hetzner.WorkerServerType = hetzner.WorkerServerType
		}
	}

	spec := &v1alpha1.ClusterSpec{ControlPlanes: nodes.ControlPlanes, Workers: nodes.Workers}
	engine := diff.NewEngine(cluster.Spec.Cluster.Distribution, v1alpha1.ProviderHetzner)
	c.changes = append(c.changes, engine.ComputeDiff(spec, spec, found, want).AllChanges()...)
}

func compareLive(cluster *v1alpha1.Cluster, nodes *clusterupdate.NodeObservation) comparison {
	spec := cluster.Spec.Cluster.DeepCopy()
	spec.Provider = ResolveProvider(cluster)

	var result comparison

	if spec.Distribution == v1alpha1.DistributionEKS {
		const field = "cluster.kubernetesVersion"

		want, err := eksclient.NormalizeControlPlaneVersion(spec.KubernetesVersion)
		if err != nil || nodes.KubernetesVersion == "" {
			result.unknown = append(result.unknown, field)
		} else {
			result.compare(field, nodes.KubernetesVersion, want)
		}

		return result
	}

	if !nodes.SkipCounts {
		result.counts(spec, nodes)

		if spec.Provider == v1alpha1.ProviderHetzner {
			result.serverTypes(cluster, nodes)
		}
	}

	result.compare("stoppedNodes", strconv.Itoa(int(nodes.Stopped)), "0")

	return result
}

func describeChanges(changes []clusterupdate.Change) string {
	lines := make([]string, 0, len(changes))
	for _, change := range changes {
		lines = append(
			lines,
			fmt.Sprintf(
				"%s wanted %.96q, found %.96q",
				change.Field,
				change.NewValue,
				change.OldValue,
			),
		)
	}

	return strings.Join(lines, ". ")
}
