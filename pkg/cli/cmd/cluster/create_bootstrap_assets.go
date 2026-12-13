package cluster

import (
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
	ciliuminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/cni/cilium"
	hcloudccminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/hcloudccm"
	"github.com/spf13/cobra"
)

var (
	errBootstrapAssetsTarget = errors.New(
		"--bootstrap-assets requires Talos on Hetzner with Cilium",
	)
	errBootstrapAssetsDirectory = errors.New("--bootstrap-assets needs a directory")
)

func prepareCreateBootstrapAssets(cmd *cobra.Command, cluster *v1alpha1.Cluster) error {
	if !cmd.Flags().Changed("bootstrap-assets") {
		return nil
	}

	cfg := cluster.Spec.Cluster
	if cfg.Distribution != v1alpha1.DistributionTalos ||
		cfg.Provider != v1alpha1.ProviderHetzner || cfg.CNI != v1alpha1.CNICilium {
		return errBootstrapAssetsTarget
	}

	directory, err := cmd.Flags().GetString("bootstrap-assets")
	if err != nil {
		return fmt.Errorf("read bootstrap asset directory: %w", err)
	}

	if directory == "" {
		return errBootstrapAssetsDirectory
	}

	ctx, err := bootstrapassets.WithDirectory(cmd.Context(), directory)
	if err != nil {
		return fmt.Errorf("prepare bootstrap asset directory: %w", err)
	}

	err = ciliuminstaller.ValidateBootstrapAssets(ctx)
	if err != nil {
		return fmt.Errorf("prepare Cilium bootstrap: %w", err)
	}

	err = hcloudccminstaller.ValidateBootstrapAssets(ctx)
	if err != nil {
		return fmt.Errorf("prepare Hetzner cloud controller bootstrap: %w", err)
	}

	cmd.SetContext(ctx)

	return nil
}
