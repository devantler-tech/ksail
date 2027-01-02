package talosprovisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	clusterautoscalerinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/clusterautoscaler"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
)

// ErrServerReplacementNotAgreed is returned instead of replacing an autoscaler server that the
// plan did not name, or that nobody agreed to replace.
var ErrServerReplacementNotAgreed = errors.New(
	"autoscaler servers would be deleted that this update did not ask about; run the update " +
		"again to see them",
)

var _ clusterupdate.ServerReplacementPlanner = (*Provisioner)(nil)

// AllowServerReplacement records which autoscaler servers the user agreed to replace. It
// replaces an earlier answer.
func (p *Provisioner) AllowServerReplacement(servers []string) {
	p.agreedServers = slices.Clone(servers)
}

// authorizeServerReplacement is the one place that decides whether autoscaler servers may be
// replaced. Every path that deletes one calls it, and it refuses unless
//
//   - the user agreed to a plan that names each of the servers, or that says that every
//     autoscaler server is replaced (recycle.planned), and
//   - the settings and the list of servers to replace are still the ones this update works on.
//
// A new boot image has no recycle. It replaces the servers that still run the old one without
// asking, because the configuration itself says so.
func (p *Provisioner) authorizeServerReplacement(
	ctx context.Context,
	recycle *autoscalerRecycle,
	servers ...*hcloud.Server,
) error {
	if recycle == nil {
		return nil
	}

	if !recycle.planned {
		err := p.checkServersAgreed(servers)
		if err != nil {
			return err
		}
	}

	clientset, err := p.newSecretKubeclient("autoscaler server replacement")
	if err != nil {
		return err
	}

	secret, err := readAutoscalerConfigSecret(ctx, clientset)
	if err != nil {
		return err
	}

	if secret.Annotations[autoscalerRecyclePendingAnnotation] != recycle.mark ||
		!maps.EqualFunc(secret.Data, recycle.template, bytes.Equal) {
		return errAutoscalerRecycleTemplateChanged
	}

	return nil
}

func (p *Provisioner) checkServersAgreed(servers []*hcloud.Server) error {
	for _, server := range servers {
		if !slices.Contains(p.agreedServers, server.Name) {
			return fmt.Errorf("%w: %s", ErrServerReplacementNotAgreed, server.Name)
		}
	}

	return nil
}

// checkEveryServerAgreed refuses settings that would mark every server for replacement, before
// they are saved.
func (p *Provisioner) checkEveryServerAgreed(ctx context.Context, clusterName string) error {
	servers, err := p.listAutoscalerServers(
		ctx, clusterName, clusterupdate.NewEmptyUpdateResult(),
	)
	if err != nil {
		return err
	}

	return p.checkServersAgreed(servers)
}

// PlannedServerReplacement returns the names of the autoscaler servers that the next update may
// delete although the comparison of the settings does not say so: an earlier update left some, a
// removed pool whose servers have the old setup is configured again, or only the saved template
// of new servers has another disk encryption.
//
// Unfinished work names every server, because any further change to the settings or the boot
// image starts it over for all of them.
func (p *Provisioner) PlannedServerReplacement(
	ctx context.Context,
	clusterName string,
) ([]string, error) {
	if p.omniOpts != nil || !p.autoscalerSecretApplicable() {
		return nil, nil
	}

	clientset, err := p.newSecretKubeclient("autoscaler servers to replace")
	if err != nil {
		return nil, err
	}

	secret, err := readAutoscalerConfigSecret(ctx, clientset)
	if err != nil || len(secret.Data) == 0 {
		return nil, err
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return nil, err
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, p.resolveClusterName(clusterName))
	if err != nil {
		return nil, fmt.Errorf("listing autoscaler servers to replace: %w", err)
	}

	replaces, err := p.nextUpdateReplacesServers(secret, servers)
	if err != nil || !replaces {
		return nil, err
	}

	configured := p.excludeUnconfiguredPoolServers(servers, clusterupdate.NewEmptyUpdateResult())

	return serverNames(configured), nil
}

func serverNames(servers []*hcloud.Server) []string {
	names := make([]string, 0, len(servers))
	for _, server := range servers {
		names = append(names, server.Name)
	}

	return names
}

// nextUpdateReplacesServers does on secret, which is not saved, what the next update does before
// it replaces servers, and reports whether any is marked then.
func (p *Provisioner) nextUpdateReplacesServers(
	secret *corev1.Secret,
	servers []*hcloud.Server,
) (bool, error) {
	err := p.markRestoredPoolServers(secret, servers)
	if err != nil {
		return false, err
	}

	configBundle := p.talosConfigs.Bundle()
	if hasPendingAutoscalerRecycle(secret) || configBundle == nil {
		return hasPendingAutoscalerRecycle(secret), nil
	}

	pools, err := p.buildAutoscalerPoolConfigs(configBundle)
	if err != nil {
		return false, err
	}

	// The boot image does not matter here: alone it never marks a server.
	clusterConfig, err := buildClusterConfigSecretValue(
		"", p.keepTemplateEndpointSANs(secret, pools),
	)
	if err != nil {
		return false, err
	}

	mergeAutoscalerSecretData(secret, map[string][]byte{
		clusterautoscalerinstaller.AutoscalerConfigHcloudClusterConfigKey: []byte(clusterConfig),
	}, false)

	return hasPendingAutoscalerRecycle(secret), nil
}
