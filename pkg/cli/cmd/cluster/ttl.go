package cluster

import (
	"context"
	"errors"
	"fmt"
	"os/signal"
	"strings"
	"syscall"
	"time"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/spf13/cobra"
)

// deleteTimeout is the maximum duration for the auto-delete operation.
const deleteTimeout = 10 * time.Minute

// waitForTTLAndDelete blocks until the TTL duration elapses and then auto-deletes the cluster, but
// only while created is still its recorded TTL: a cluster of the same name that replaced it in the
// meantime is not this command's to delete (#9358).
// The wait can be cancelled with SIGINT/SIGTERM, in which case the cluster is left running.
// This implements the ephemeral cluster pattern: after creation, the process stays alive
// and automatically tears down the cluster when the TTL expires.
func waitForTTLAndDelete(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
	ttl time.Duration,
	created state.TTLInfo,
	newTimer func(time.Duration) *time.Timer,
) error {
	notify.Infof(cmd.OutOrStdout(),
		"cluster will auto-destroy in %s (press Ctrl+C to cancel)", ttl)

	// Create a context that is cancelled on SIGINT/SIGTERM and also respects cmd.Context().
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	timer := newTimer(ttl)
	defer timer.Stop()

	select {
	case <-timer.C:
		return autoDeleteCluster(cmd, clusterName, clusterCfg, eksConfig, &created)
	case <-ctx.Done():
		notify.Infof(cmd.OutOrStdout(),
			"TTL wait cancelled; cluster %q will remain running", clusterName)

		return nil
	}
}

// autoDeleteCluster performs an automatic cluster deletion after TTL expiry.
// It creates a minimal provisioner based on distribution and provider info
// from the original cluster config and deletes the cluster. With created set, the cluster is deleted
// only while that is still its recorded TTL.
func autoDeleteCluster(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
	created *state.TTLInfo,
) error {
	clusterName, err := ttlAutoDeleteTargetName(clusterName, clusterCfg, eksConfig)
	if err != nil {
		return fmt.Errorf("TTL auto-delete: resolve target: %w", err)
	}

	deleteAction := func() error {
		if created != nil {
			current, checkErr := isStillCreatedCluster(
				cmd, clusterName, clusterCfg, eksConfig, *created,
			)
			if checkErr != nil || !current {
				return checkErr
			}
		}

		return autoDeleteResolvedCluster(cmd, clusterName, clusterCfg, eksConfig)
	}
	if clusterCfg != nil && clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		err = state.WithEKSLifecycleLock(cmd.Context(), clusterName, deleteAction)
		if err != nil {
			return fmt.Errorf("TTL EKS delete operation: %w", err)
		}

		return nil
	}

	return deleteAction()
}

// autoDeleteResolvedCluster keeps ownership resolution, cloud deletion and state cleanup within
// the caller's lifecycle lock for EKS. The TTL wait happens before this operation is entered.
func autoDeleteResolvedCluster(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) error {
	notify.Infof(cmd.OutOrStdout(),
		"TTL expired; auto-destroying cluster %q...", clusterName)

	info, options, err := ttlDeleteProvisionerInputs(
		cmd.Context(), clusterName, clusterCfg, eksConfig,
	)
	if err != nil {
		return err
	}

	provisioner, err := createDeleteProvisioner(cmd.Context(), info, options)
	if err != nil {
		return fmt.Errorf("TTL auto-delete: failed to create provisioner: %w", err)
	}

	deleteCtx, cancel := context.WithTimeout(cmd.Context(), deleteTimeout)
	defer cancel()

	err = lifecycle.VerifyAWSOwnershipBeforeMutation(
		deleteCtx,
		options.AWSOwnershipVerifier,
	)
	if err != nil {
		return fmt.Errorf("TTL auto-delete: %w", err)
	}

	err = provisioner.Delete(deleteCtx, clusterName)
	if err != nil {
		return fmt.Errorf("TTL auto-delete failed: %w", err)
	}

	// Clean up persisted state (spec + TTL).
	// Best-effort: warn on failure rather than blocking success.
	stateErr := deleteTTLClusterState(clusterName, clusterCfg, eksConfig)
	if stateErr != nil {
		notify.Warningf(cmd.OutOrStdout(),
			"failed to clean up cluster state: %v", stateErr)
	}

	notify.Successf(cmd.OutOrStdout(),
		"cluster %q auto-destroyed after TTL expiry", clusterName)

	return nil
}

// isStillCreatedCluster reports whether created is still the TTL recorded for the cluster, and says
// so when it is not. Deleting a cluster removes its TTL and creating one replaces it, so any other
// answer means that the cluster is gone or is another one with the same name.
func isStillCreatedCluster(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
	created state.TTLInfo,
) (bool, error) {
	provider, region := clusterCfg.Spec.Cluster.Provider, ""
	if clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		provider, region = v1alpha1.ProviderAWS, eksConfig.Region
	}

	recorded, err := loadClusterTTL(clusterName, provider, region)
	if err != nil && !errors.Is(err, state.ErrTTLNotSet) {
		return false, fmt.Errorf(
			"TTL auto-delete: check that %q is still the cluster this command created: %w",
			clusterName, err,
		)
	}

	if err == nil && recorded.ExpiresAt.Equal(created.ExpiresAt) {
		return true, nil
	}

	notify.Infof(cmd.OutOrStdout(),
		"TTL expired, but cluster %q was deleted or replaced after this command created it; "+
			"nothing was deleted", clusterName)

	return false, nil
}

// dropEarlierTTL makes sure that a TTL left behind by an earlier cluster of the same name, one
// removed without `ksail cluster delete`, never counts as the TTL of the cluster about to be
// created. The returned function finishes the job once the creation is over.
//
// The TTL is dropped before the creation only when no such cluster exists. While one does, or when
// that is not known, the TTL may still be the one another command waits for, so it stays until the
// creation succeeds. KWOK then has only started the existing cluster again, which keeps its TTL.
//
// An EKS TTL belongs to a region that may be known only after the creation, so it is removed then.
// Until the new cluster's identity is recorded, the ownership record of the earlier one keeps its
// timer from deleting anything else.
func dropEarlierTTL(
	cmd *cobra.Command,
	clusterName string,
	regCtx *localregistry.Context,
) func(created bool, eksConfig *clusterprovisioner.EKSConfig) {
	warn := func(err error) {
		if err != nil {
			notify.Warningf(cmd.OutOrStderr(),
				"failed to remove the TTL of an earlier cluster %q: %v", clusterName, err)
		}
	}
	nothingLeft := func(bool, *clusterprovisioner.EKSConfig) {}
	distribution := regCtx.ClusterCfg.Spec.Cluster.Distribution

	if distribution == v1alpha1.DistributionEKS {
		return func(created bool, eksConfig *clusterprovisioner.EKSConfig) {
			dropEarlierEKSTTL(created, eksConfig, warn)
		}
	}

	_, loadErr := state.LoadClusterTTL(clusterName)
	if errors.Is(loadErr, state.ErrTTLNotSet) {
		return nothingLeft
	}

	exists, lookUpErr := lookUpCluster(cmd.Context(), regCtx, clusterName)
	if lookUpErr == nil && !exists {
		warn(state.DeleteClusterTTL(clusterName))

		return nothingLeft
	}

	if exists && distribution == v1alpha1.DistributionKWOK {
		return nothingLeft
	}

	return func(created bool, _ *clusterprovisioner.EKSConfig) {
		if created {
			warn(state.DeleteClusterTTL(clusterName))
		}
	}
}

func dropEarlierEKSTTL(
	created bool,
	eksConfig *clusterprovisioner.EKSConfig,
	warn func(error),
) {
	if created && eksConfig != nil && strings.TrimSpace(eksConfig.Region) != "" {
		warn(state.DeleteEKSClusterTTL(strings.TrimSpace(eksConfig.Name), eksConfig.Region))
	}
}

// saveClusterTTL records the TTL shown by `ksail cluster list` and `ksail cluster info`. An EKS
// cluster name is unique only within its region, so its TTL is recorded for that region and a
// same-named cluster in another region keeps its own.
func saveClusterTTL(
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
	ttl state.TTLInfo,
) error {
	if clusterCfg != nil && clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		if eksConfig == nil {
			return errEKSConfigurationUnavailable
		}

		err := state.WriteEKSClusterTTL(clusterName, eksConfig.Region, ttl)
		if err != nil {
			return fmt.Errorf("save exact-region EKS TTL: %w", err)
		}

		return nil
	}

	err := state.WriteClusterTTL(clusterName, ttl)
	if err != nil {
		return fmt.Errorf("save cluster TTL: %w", err)
	}

	return nil
}

// loadClusterTTL reads the recorded TTL of a listed cluster. EKS is the only distribution on
// the AWS provider, and an EKS name is unique only within its region, so an AWS cluster's TTL is
// read for awsRegion; an empty awsRegion means the caller does not know it (see
// state.LoadEKSClusterTTL).
func loadClusterTTL(
	clusterName string,
	provider v1alpha1.Provider,
	awsRegion string,
) (*state.TTLInfo, error) {
	if provider == v1alpha1.ProviderAWS {
		ttl, err := state.LoadEKSClusterTTL(clusterName, awsRegion)
		if err != nil {
			return nil, fmt.Errorf("load EKS cluster TTL: %w", err)
		}

		return ttl, nil
	}

	ttl, err := state.LoadClusterTTL(clusterName)
	if err != nil {
		return nil, fmt.Errorf("load cluster TTL: %w", err)
	}

	return ttl, nil
}

func deleteTTLClusterState(
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) error {
	if clusterCfg != nil &&
		clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		if eksConfig == nil || strings.TrimSpace(eksConfig.Region) == "" {
			return fmt.Errorf("delete exact-region EKS TTL state: %w", state.ErrInvalidRegion)
		}

		err := state.DeleteEKSRegionState(clusterName, eksConfig.Region)
		if err != nil {
			return fmt.Errorf("delete exact-region EKS TTL state: %w", err)
		}

		return nil
	}

	err := state.DeleteClusterState(clusterName)
	if err != nil {
		return fmt.Errorf("delete TTL cluster state: %w", err)
	}

	return nil
}

func ttlDeleteProvisionerInputs(
	ctx context.Context,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) (*clusterdetector.Info, lifecycle.MinimalProvisionerOptions, error) {
	info := &clusterdetector.Info{
		ClusterName:    clusterName,
		Distribution:   clusterCfg.Spec.Cluster.Distribution,
		Provider:       clusterCfg.Spec.Cluster.Provider,
		KubeconfigPath: clusterCfg.Spec.Cluster.Connection.Kubeconfig,
	}
	options := lifecycle.MinimalProvisionerOptions{
		OmniOpts:       clusterCfg.Spec.Provider.Omni,
		KubernetesOpts: clusterCfg.Spec.Provider.Kubernetes,
		AWSOpts:        clusterCfg.Spec.Provider.AWS,
	}

	if clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		if strings.TrimSpace(eksConfig.KubeconfigPath) != "" {
			info.KubeconfigPath = strings.TrimSpace(eksConfig.KubeconfigPath)
		}

		resolved := &lifecycle.ResolvedClusterInfo{
			ClusterName:       clusterName,
			ConfigClusterName: clusterName,
			EKSConfigSource: eksConfig.NameFromConfig &&
				strings.TrimSpace(eksConfig.ConfigPath) != "",
			Provider:       v1alpha1.ProviderAWS,
			KubeconfigPath: info.KubeconfigPath,
			AWSOpts:        clusterCfg.Spec.Provider.AWS,
			// EKSConfig.Region was pinned before creation. Do not re-read a mutable region
			// environment variable after the TTL wait.
			AWSRegion: strings.TrimSpace(eksConfig.Region),
		}

		err := ensureAWSClusterManaged(ctx, resolved)
		if err != nil {
			return nil, lifecycle.MinimalProvisionerOptions{}, fmt.Errorf(
				"TTL auto-delete: verify EKS ownership: %w",
				err,
			)
		}

		eksConfig.Region = resolved.AWSRegion
		options.AWSRegion = resolved.AWSRegion
		options.AWSResolution = resolved.AWSResolution
		options.AWSOwnershipVerifier = resolved.AWSOwnershipVerifier
	}

	return info, options, nil
}

// ttlAutoDeleteTargetName returns the exact target the provisioner created. EKS creation consumes
// EKSConfig.Name rather than the lifecycle action's name argument, so TTL cleanup must use that same
// immutable identity and fail closed when it is unavailable.
func ttlAutoDeleteTargetName(
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) (string, error) {
	if clusterCfg == nil || clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionEKS {
		return clusterName, nil
	}

	if eksConfig == nil {
		return "", errEKSConfigurationUnavailable
	}

	actualName := strings.TrimSpace(eksConfig.Name)
	if actualName == "" {
		return "", errEKSClusterNameRequired
	}

	return actualName, nil
}
