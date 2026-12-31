package cluster

import (
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
)

// showRecreatedImage names the image the new cluster gets, before the old one is deleted. Update
// takes it from the running nodes, and the config file can name another version. When the update is
// interrupted between the two, only this message still tells which version ran (#9309).
func (o *updateOrchestrator) showRecreatedImage() {
	image, file := o.recreatedImage()
	if image == "" {
		return
	}

	notify.Infof(
		progressWriter(o.cmd),
		"the new cluster gets the image %s. If the update stops before it is created, set that "+
			"image in %s and run 'ksail cluster create'",
		image, file,
	)
}

// recreatedImage returns the image that a local Kind or K3s cluster is recreated with, without its
// digest, and the name of the file that can hold it. The image is empty for any other cluster.
func (o *updateOrchestrator) recreatedImage() (string, string) {
	spec := o.ctx.ClusterCfg.Spec.Cluster
	if spec.Provider != v1alpha1.ProviderDocker {
		return "", ""
	}

	image, file := "", ""

	switch {
	case spec.Distribution == v1alpha1.DistributionVanilla &&
		o.ctx.KindConfig != nil && len(o.ctx.KindConfig.Nodes) > 0:
		image, file = o.ctx.KindConfig.Nodes[0].Image, "kind.yaml"
	case spec.Distribution == v1alpha1.DistributionK3s && o.ctx.K3dConfig != nil:
		image, file = o.ctx.K3dConfig.Image, "k3d.yaml"
	}

	if spec.DistributionConfig != "" {
		file = spec.DistributionConfig
	}

	image, _, _ = strings.Cut(image, "@")

	return image, file
}
