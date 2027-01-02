package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const dockerRecoveryProbeTimeout = 3 * time.Second

var errDockerRecoveryUnavailable = errors.New(
	"no surviving Docker control plane answered the Kubernetes API",
)

type dockerRecoveryEndpointReader interface {
	DockerRecoveryEndpoints(ctx context.Context, clusterName string) ([]string, error)
	// KeepDockerAPIServer names the address that a replacement control plane takes over.
	KeepDockerAPIServer(server string)
}

func (o *updateOrchestrator) dockerRecoveryRequired() bool {
	cfg := o.ctx.ClusterCfg
	if cfg.Spec.Cluster.Provider != v1alpha1.ProviderDocker ||
		cfg.Spec.Cluster.Distribution != v1alpha1.DistributionTalos {
		return false
	}

	entry := kubeconfigEntryOf(cfg, o.clusterName)

	return entry.server != "" && isAPIServerUnreachable(
		o.cmd.Context(), entry.path, kubeContextFor(cfg, o.clusterName),
	)
}

// useDockerRecoveryEndpoint changes only the private kubeconfig that the update owns.
// Authenticate the survivor with the selected context's original TLS identity and
// credentials before letting Helm and the remaining update use it.
func useDockerRecoveryEndpoint(
	ctx context.Context,
	provisioner clusterprovisioner.Provisioner,
	cfg *v1alpha1.Cluster,
	clusterName string,
) error {
	reader, ok := provisioner.(dockerRecoveryEndpointReader)
	if !ok {
		return errDockerRecoveryUnavailable
	}

	entry := kubeconfigEntryOf(cfg, clusterName)
	if entry.path == "" {
		return errDockerRecoveryUnavailable
	}

	reader.KeepDockerAPIServer(entry.server)

	config, err := dockerRecoveryRESTConfig(entry.path, kubeContextFor(cfg, clusterName))
	if err != nil {
		return err
	}

	endpoints, err := reader.DockerRecoveryEndpoints(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("list Docker recovery endpoints: %w", err)
	}

	for _, endpoint := range endpoints {
		config.Host = endpoint

		probeErr := verifyDockerRecoveryEndpoint(ctx, config)
		if probeErr != nil {
			err = probeErr

			continue
		}

		return writeDockerRecoveryEndpoint(entry, config)
	}

	return errors.Join(errDockerRecoveryUnavailable, err)
}

func dockerRecoveryRESTConfig(path, contextName string) (*rest.Config, error) {
	config, err := k8s.BuildRESTConfig(path, contextName)
	if err != nil {
		return nil, fmt.Errorf("load Docker recovery kubeconfig: %w", err)
	}

	from, err := url.Parse(config.Host)
	if err != nil || from.Scheme != "https" || from.Hostname() == "" || config.Insecure {
		return nil, errDockerRecoveryUnavailable
	}

	if config.ServerName == "" {
		config.ServerName = from.Hostname()
	}

	config.Timeout = dockerRecoveryProbeTimeout

	return config, nil
}

func verifyDockerRecoveryEndpoint(ctx context.Context, config *rest.Config) error {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create Docker recovery client: %w", err)
	}

	err = clientset.Discovery().RESTClient().Get().AbsPath("/version").Do(ctx).Error()
	if err != nil {
		return fmt.Errorf("verify Docker recovery endpoint: %w", err)
	}

	return nil
}

func writeDockerRecoveryEndpoint(entry kubeconfigEntry, config *rest.Config) error {
	kubeconfig, err := clientcmd.LoadFromFile(entry.path)
	if err != nil {
		return fmt.Errorf("load temporary Docker kubeconfig: %w", err)
	}

	cluster, ok := kubeconfig.Clusters[entry.key]
	if !ok {
		return errDockerRecoveryUnavailable
	}

	cluster.Server = config.Host
	cluster.TLSServerName = config.ServerName

	err = clientcmd.WriteToFile(*kubeconfig, entry.path)
	if err != nil {
		return fmt.Errorf("write temporary Docker kubeconfig: %w", err)
	}

	return nil
}
