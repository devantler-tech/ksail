package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
	ciliuminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/cni/cilium"
	hcloudccminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/hcloudccm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/spf13/cobra"
)

var (
	errBootstrapAssetsTarget = errors.New(
		"--bootstrap-assets requires Talos on Hetzner with Cilium",
	)
	errBootstrapAssetsDirectory = errors.New("--bootstrap-assets needs a directory")
)

func prepareCreateBootstrapAssets(cmd *cobra.Command, cluster *v1alpha1.Cluster) (func(), error) {
	if !cmd.Flags().Changed("bootstrap-assets") {
		if cmd.Flags().Changed("bootstrap-asset-sha256") {
			return nil, errBootstrapAssetsDirectory
		}

		return func() {}, nil
	}

	if !supportsBootstrapAssets(cluster.Spec.Cluster) {
		return nil, errBootstrapAssetsTarget
	}

	directory, err := cmd.Flags().GetString("bootstrap-assets")
	if err != nil {
		return nil, fmt.Errorf("read bootstrap asset directory: %w", err)
	}

	if directory == "" {
		return nil, errBootstrapAssetsDirectory
	}

	pins, err := cmd.Flags().GetStringArray("bootstrap-asset-sha256")
	if err != nil {
		return nil, fmt.Errorf("read trusted bootstrap asset pins: %w", err)
	}

	parent := cmd.Context()

	ctx, cleanup, err := bootstrapassets.StageVerified(parent, directory, pins)
	if err != nil {
		return nil, fmt.Errorf("prepare bootstrap asset directory: %w", err)
	}

	ctx, err = validateStagedBootstrapAssets(ctx)
	if err != nil {
		cleanup()

		return nil, err
	}

	cmd.SetContext(ctx)

	return func() {
		cmd.SetContext(parent)
		cleanup()
	}, nil
}

func validateStagedBootstrapAssets(ctx context.Context) (context.Context, error) {
	err := ciliuminstaller.ValidateBootstrapAssets(ctx)
	if err != nil {
		return nil, fmt.Errorf("prepare Cilium bootstrap: %w", err)
	}

	err = hcloudccminstaller.ValidateBootstrapAssets(ctx)
	if err != nil {
		return nil, fmt.Errorf("prepare Hetzner cloud controller bootstrap: %w", err)
	}

	return prepareHetznerBootstrapResources(ctx)
}

func supportsBootstrapAssets(cfg v1alpha1.ClusterSpec) bool {
	return cfg.Distribution == v1alpha1.DistributionTalos &&
		cfg.Provider == v1alpha1.ProviderHetzner && cfg.CNI == v1alpha1.CNICilium
}

func prepareHetznerBootstrapResources(ctx context.Context) (context.Context, error) {
	path := bootstrapassets.Path(ctx, bootstrapassets.HetznerResources)

	err := bootstrapassets.ValidateFile(path, bootstrapassets.MaxResourceBytes)
	if err != nil {
		return nil, fmt.Errorf("validate prepared Hetzner resources: %w", err)
	}

	data, err := fsutil.ReadFileSafe(filepath.Dir(path), path)
	if err != nil {
		return nil, fmt.Errorf("read prepared Hetzner resources: %w", err)
	}

	var binding hetzner.BootstrapResources

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	err = decoder.Decode(&binding)
	if err != nil {
		return nil, fmt.Errorf("decode prepared Hetzner resources: %w", err)
	}

	if !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return nil, fmt.Errorf("%w: expected one JSON object", hetzner.ErrBootstrapResourceMismatch)
	}

	ctx, err = hetzner.WithBootstrapResources(ctx, binding)
	if err != nil {
		return nil, fmt.Errorf("bind prepared Hetzner resources: %w", err)
	}

	return ctx, nil
}
