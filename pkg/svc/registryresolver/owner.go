package registryresolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	registrypkg "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ErrRegistryOfAnotherCluster is returned when the registry address belongs to another cluster. A push
// would replace what that cluster deploys.
var ErrRegistryOfAnotherCluster = errors.New("the registry belongs to another cluster")

// ErrAnotherClusterSelected is returned when a command would work on another cluster than the project's
// own one, only because that one is selected in the kubeconfig.
var ErrAnotherClusterSelected = errors.New("another cluster is selected")

// ErrSelectedClusterUnconfirmed is returned when nothing shows whether the selected cluster is the
// project's, and nobody confirmed it.
var ErrSelectedClusterUnconfirmed = errors.New("the selected cluster may not be this project's")

// Project is the project that wants to push. Two projects can configure the same local registry
// address, and then only the running containers show whose registry answers there.
type Project struct {
	// ClusterNames are the names that the project's cluster can have. The first one is shown to the user.
	ClusterNames []string
	// Distribution decides how the project's cluster is called in a kubeconfig.
	Distribution v1alpha1.Distribution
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
	other := otherRegistryOwner(ctx, project, info)
	if other == "" {
		return nil
	}

	return fmt.Errorf(
		"%w: %s is the registry of cluster %q, not of this project's cluster %q\n"+
			"- nothing was pushed, because cluster %q would deploy it\n"+
			"- to push to your own cluster, delete the other one or set another port in "+
			"spec.cluster.localRegistry, then create your cluster\n"+
			"- to push there on purpose, add '--registry %s'",
		ErrRegistryOfAnotherCluster, address(info), other,
		project.ClusterNames[0], other, address(info),
	)
}

// checkGitOpsOwner stops when the address was read from a cluster that is clearly not the project's.
// That can happen when ksail.yaml names no context and another cluster is selected in the kubeconfig.
// A configured context is the user's choice, so it is not checked.
func checkGitOpsOwner(
	ctx context.Context,
	opts ResolveRegistryOptions,
	clients *Clients,
	info *Info,
) error {
	if opts.Project == nil || len(opts.Project.ClusterNames) == 0 || clients.Context != "" {
		return nil
	}

	kubeconfig := clients.loadedKubeconfig()

	other := otherRegistryOwner(ctx, opts.Project, info)
	// A default name says nothing about which cluster is the project's.
	named := opts.ClusterConfig != nil && opts.ClusterConfig.Name != ""

	if other == "" && info.IsExternal && named {
		other = otherSelectedCluster(kubeconfig, opts.Project.ClusterNames)
	}

	if other == "" {
		return confirmUnknownCluster(opts, kubeconfig, info)
	}

	return fmt.Errorf(
		"%w: %s is what cluster %q deploys, not this project's cluster %q\n"+
			"- nothing was pushed, because cluster %q would deploy it\n"+
			"- ksail.yaml names no registry, so the address came from the selected context %q\n"+
			"- to push to your own cluster, select it with 'ksail cluster switch'\n"+
			"- to push there on purpose, set spec.cluster.connection.context to %q",
		ErrRegistryOfAnotherCluster, address(info), other, opts.Project.ClusterNames[0], other,
		kubeconfig.CurrentContext, kubeconfig.CurrentContext,
	)
}

// SelectContext is the context that a command of the project works on: the configured one, or else the
// one selected in the kubeconfig. It stops when the selected one leads to another cluster and the
// kubeconfig has the project's own too. A push from the project reaches its own cluster through the
// registry in ksail.yaml, so the command would work on a cluster that did not get the change.
func SelectContext(project *Project, clients *Clients) (string, error) {
	if clients.Context != "" {
		return clients.Context, nil
	}

	kubeconfig := clients.loadedKubeconfig()
	selected := kubeconfig.CurrentContext

	if project == nil || !selectsAnotherCluster(kubeconfig, project) {
		return selected, nil
	}

	return "", fmt.Errorf(
		"%w: ksail.yaml names no context, and the selected context %q leads to another cluster than "+
			"this project's %q\n"+
			"- nothing was changed\n"+
			"- to use your own cluster, select it with 'ksail cluster switch'\n"+
			"- to use the selected one on purpose, set spec.cluster.connection.context to %q",
		ErrAnotherClusterSelected,
		selected,
		project.ClusterNames[0],
		selected,
	)
}

// selectsAnotherCluster reports whether the kubeconfig has the project's own cluster, but the selected
// context leads to another server. The names of the contexts do not matter: clusters of two distributions
// can share a name, and a context can have a name of the user's choice.
func selectsAnotherCluster(kubeconfig *clientcmdapi.Config, project *Project) bool {
	selected := kubeconfig.CurrentContext
	if selected == "" {
		return false
	}

	server := contextServer(kubeconfig, selected)

	own := ownServers(kubeconfig, project)
	if len(own) == 0 {
		// Without the entry that the distribution writes, only the names are left.
		if slices.Contains(project.ClusterNames, contextClusterName(selected)) {
			return false
		}

		own = serversByName(kubeconfig, project.ClusterNames)
	}

	return len(own) > 0 && !slices.Contains(own, server)
}

// ownServers are the servers of the entries that the project's distribution writes for its cluster, such
// as kind-mine. The cluster entry counts too, because the user can have renamed the context.
func ownServers(kubeconfig *clientcmdapi.Config, project *Project) []string {
	var servers []string

	for _, name := range project.ClusterNames {
		contextName := project.Distribution.ContextName(name)

		// Talos calls the cluster entry "mine" and the context "admin@mine". The others use one name.
		clusterEntry := contextName
		if project.Distribution == v1alpha1.DistributionTalos {
			clusterEntry = name
		}

		servers = append(servers, contextServer(kubeconfig, contextName))

		if cluster := kubeconfig.Clusters[clusterEntry]; cluster != nil {
			servers = append(servers, cluster.Server)
		}
	}

	return withoutEmpty(servers)
}

// serversByName are the servers of the contexts whose name stands for one of the clusters.
func serversByName(kubeconfig *clientcmdapi.Config, names []string) []string {
	var servers []string

	for contextName := range kubeconfig.Contexts {
		if slices.Contains(names, contextClusterName(contextName)) {
			servers = append(servers, contextServer(kubeconfig, contextName))
		}
	}

	return withoutEmpty(servers)
}

func withoutEmpty(servers []string) []string {
	return slices.DeleteFunc(servers, func(server string) bool { return server == "" })
}

// contextServer is the address of the server that a context leads to, or empty.
func contextServer(kubeconfig *clientcmdapi.Config, contextName string) string {
	target := kubeconfig.Contexts[contextName]
	if target == nil || kubeconfig.Clusters[target.Cluster] == nil {
		return ""
	}

	return kubeconfig.Clusters[target.Cluster].Server
}

// confirmUnknownCluster asks before an external registry of the selected cluster is used, when the
// kubeconfig has several contexts and none of them is the project's own cluster. The selected one can
// be the project's under another name, or a cluster of somebody else. With one context there is no
// choice to get wrong.
func confirmUnknownCluster(
	opts ResolveRegistryOptions,
	kubeconfig *clientcmdapi.Config,
	info *Info,
) error {
	if !info.IsExternal || len(kubeconfig.Contexts) < 2 ||
		hasClusterContext(kubeconfig, opts.Project.ClusterNames) {
		return nil
	}

	selected := kubeconfig.CurrentContext
	if opts.ConfirmSelectedCluster != nil && opts.ConfirmSelectedCluster(selected, address(info)) {
		return nil
	}

	return fmt.Errorf(
		"%w: the address %s came from the selected context %q, and the kubeconfig has no context for "+
			"this project's cluster %q\n"+
			"- nothing was pushed, because the selected cluster would deploy it\n"+
			"- to push to the selected cluster, add this line to ksail.yaml under "+
			"spec.cluster.connection:\n    context: %s\n"+
			"- to push to a registry of your choice, add '--registry %s'",
		ErrSelectedClusterUnconfirmed,
		address(info),
		selected,
		opts.Project.ClusterNames[0],
		selected,
		address(info),
	)
}

// hasClusterContext reports whether a context belongs to a cluster with one of the names.
func hasClusterContext(kubeconfig *clientcmdapi.Config, names []string) bool {
	for name := range kubeconfig.Contexts {
		if slices.Contains(names, contextClusterName(name)) {
			return true
		}
	}

	return false
}

// otherSelectedCluster is the name of the selected cluster when the kubeconfig also has the project's
// own one. Docker knows nothing about an external registry, so only the names can tell. Without the
// project's own cluster they do not: the selected one can be it under another name.
func otherSelectedCluster(kubeconfig *clientcmdapi.Config, own []string) string {
	selected := contextClusterName(kubeconfig.CurrentContext)
	if selected == "" || slices.Contains(own, selected) {
		return ""
	}

	if !hasClusterContext(kubeconfig, own) {
		return ""
	}

	return selected
}

// contextClusterName is the cluster name in a context that follows a naming convention, or empty.
func contextClusterName(contextName string) string {
	_, name, err := clusterdetector.DetectDistributionFromContext(contextName)
	if err != nil {
		_, name, _ = clusterdetector.StripContextPrefix(contextName)
	}

	return name
}

// otherRegistryOwner is the name of the other cluster whose local registry serves the address. It is
// empty when the registry is the project's own, and when Docker cannot tell.
func otherRegistryOwner(ctx context.Context, project *Project, info *Info) string {
	if project == nil || len(project.ClusterNames) == 0 || info.IsExternal {
		return ""
	}

	resources, err := dockerclient.NewResources()
	if err != nil {
		return ""
	}

	defer resources.Close()

	published, err := resources.RegistryManager.FindRegistryByHostPort(
		ctx, int(info.Port), "-"+registrypkg.LocalRegistryBaseName,
	)
	if err != nil || published == nil || project.owns(*published) {
		return ""
	}

	return registryClusterName(published.Name)
}

// address is the registry address as the user writes it.
func address(info *Info) string {
	return strings.TrimPrefix(
		strings.TrimSuffix(FormatRegistryURL(info.Host, info.Port, info.Repository), "/"), "oci://",
	)
}
