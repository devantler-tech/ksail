package registryresolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	registrypkg "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
)

// ErrRegistryOfAnotherCluster is returned when the configured local registry address is served by the
// registry of another cluster. A push would replace what that cluster deploys.
var ErrRegistryOfAnotherCluster = errors.New("the local registry belongs to another cluster")

// Project is the project that wants to push. Two projects can configure the same local registry
// address, and then only the running containers show whose registry answers there.
type Project struct {
	// ClusterNames are the names that the project's cluster can have. The first one is shown to the user.
	ClusterNames []string
	// Dir is the project folder.
	Dir string
}

// owns reports whether a registry belongs to the project. A cluster can also be created under another
// name from the same folder; the volume of its registry then names the folder.
func (p Project) owns(published dockerclient.PublishedRegistry) bool {
	clusterName := registryClusterName(published.Name)
	if slices.Contains(p.ClusterNames, clusterName) {
		return true
	}

	return p.Dir != "" && published.VolumeName ==
		registrypkg.BuildLocalRegistryVolumeName(clusterName, p.Dir)
}

// registryClusterName is the cluster name in a local registry's container name.
func registryClusterName(registryName string) string {
	return strings.TrimSuffix(registryName, "-"+registrypkg.LocalRegistryBaseName)
}

// checkRegistryOwner stops when the registry of another cluster serves the configured address. An
// external registry, one that KSail did not create, and one that Docker cannot tell about are not
// checked: all of them worked before, and none of them is known to be wrong.
func checkRegistryOwner(ctx context.Context, project *Project, info *Info) error {
	if project == nil || len(project.ClusterNames) == 0 || info.IsExternal {
		return nil
	}

	resources, err := dockerclient.NewResources()
	if err != nil {
		return nil
	}

	defer resources.Close()

	published, err := resources.RegistryManager.FindRegistryByHostPort(
		ctx, int(info.Port), "-"+registrypkg.LocalRegistryBaseName,
	)
	if err != nil || published == nil || project.owns(*published) {
		return nil
	}

	address := strings.TrimPrefix(
		strings.TrimSuffix(FormatRegistryURL(info.Host, info.Port, info.Repository), "/"), "oci://",
	)

	return fmt.Errorf(
		"%w: %s is the registry of cluster %q, not of this project's cluster %q\n"+
			"- nothing was pushed, because cluster %q would deploy it\n"+
			"- to push to your own cluster, delete the other one or set another port in "+
			"spec.cluster.localRegistry, then create your cluster\n"+
			"- to push there on purpose, add '--registry %s'",
		ErrRegistryOfAnotherCluster, address, registryClusterName(published.Name),
		project.ClusterNames[0], registryClusterName(published.Name), address,
	)
}
