package hcloudccminstaller

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/svc/image/parser"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
)

// ValidateBootstrapAssets ensures the local cloud controller chart matches the current pin.
func ValidateBootstrapAssets(ctx context.Context) error {
	err := bootstrapassets.ValidateChart(
		bootstrapassets.Path(ctx, bootstrapassets.HetznerChart),
		"hcloud-cloud-controller-manager",
		chartVersion(),
	)
	if err != nil {
		return fmt.Errorf("validate local Hetzner cloud controller chart: %w", err)
	}

	return nil
}

//go:embed Chart.yaml
var chartYAML string

// chartVersion returns the pinned Hetzner Cloud Controller Manager chart version
// extracted from the embedded Chart.yaml (kept in sync by Dependabot's helm ecosystem).
// The chart version diverges from the CCM image version, so it cannot be tracked via a
// Dockerfile image tag.
func chartVersion() string {
	return parser.ParseChartVersionFromChartYaml(chartYAML, "hcloud-cloud-controller-manager")
}
