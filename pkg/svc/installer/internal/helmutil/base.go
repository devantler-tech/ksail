package helmutil

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
)

// Base provides standard Helm chart lifecycle management for repository-based
// installers. It implements the installer.Installer interface (Install,
// Uninstall, Images) by managing a single chart from a named Helm repository.
//
// Embed *Base in installer types that follow the pattern of adding a
// repository, installing/upgrading a chart, uninstalling a release, and
// listing images from the chart manifest.
type Base struct {
	name    string
	client  helm.Interface
	timeout time.Duration
	repo    *helm.RepositoryEntry
	spec    *helm.ChartSpec
}

// NewBase creates a new Base with the given configuration. The name parameter
// is used in error messages to identify the component (e.g. "kyverno",
// "cert-manager").
func NewBase(
	name string,
	client helm.Interface,
	timeout time.Duration,
	repo *helm.RepositoryEntry,
	spec *helm.ChartSpec,
) *Base {
	return &Base{
		name:    name,
		client:  client,
		timeout: timeout,
		repo:    repo,
		spec:    spec,
	}
}

// WithLocalChart returns a copy backed by an archive and local value overrides.
func (b *Base) WithLocalChart(path string, overrides map[string]string) *Base {
	base := b.WithValueOverrides(overrides)
	base.repo = nil
	base.spec.ChartName, base.spec.RepoURL = path, ""

	return base
}

// WithValueOverrides returns a copy that also sets the given JSON values.
func (b *Base) WithValueOverrides(overrides map[string]string) *Base {
	base, spec := *b, *b.spec

	if len(overrides) != 0 {
		spec.SetJSONVals = make(map[string]string, len(b.spec.SetJSONVals)+len(overrides))
		maps.Copy(spec.SetJSONVals, b.spec.SetJSONVals)
		maps.Copy(spec.SetJSONVals, overrides)
	}

	base.spec = &spec

	return &base
}

// Install adds the Helm repository and installs or upgrades the chart.
// It wraps the context with a deadline that includes [helm.ContextTimeoutBuffer]
// beyond the chart timeout so that Helm's internal kstatus watchers can
// observe resource readiness and report errors before the Go context expires.
//
// If the release Secret already exists and carries GitOps controller labels
// (Flux or ArgoCD), the install is skipped to avoid overwriting externally
// managed values.
func (b *Base) Install(ctx context.Context) error {
	_, err := b.InstallWithResult(ctx)

	return err
}

// InstallWithResult installs or upgrades the chart and reports whether Helm
// was actually mutated. A GitOps-owned release returns false with no error.
func (b *Base) InstallWithResult(ctx context.Context) (bool, error) {
	skip, err := SkipIfGitOpsManaged(ctx, b.client, b.name, b.spec.ReleaseName, b.spec.Namespace)
	if err != nil {
		return false, err
	}

	if skip {
		return false, nil
	}

	if b.repo != nil {
		err = b.client.AddRepository(ctx, b.repo, b.timeout)
		if err != nil {
			return false, fmt.Errorf("failed to add %s repository: %w", b.repo.Name, err)
		}
	}

	installCtx, cancel := context.WithTimeout(ctx, b.timeout+helm.ContextTimeoutBuffer)
	defer cancel()

	err = helm.InstallChartWithRetry(installCtx, b.client, b.spec, b.name)
	if err != nil {
		return false, fmt.Errorf("installing %s chart: %w", b.name, err)
	}

	return true, nil
}

// Uninstall removes the Helm release.
func (b *Base) Uninstall(ctx context.Context) error {
	err := b.client.UninstallRelease(ctx, b.spec.ReleaseName, b.spec.Namespace)
	if err != nil {
		return fmt.Errorf("failed to uninstall %s release: %w", b.name, err)
	}

	return nil
}

// Images returns the container images used by the chart by templating the
// chart and extracting image references from the rendered manifests.
func (b *Base) Images(ctx context.Context) ([]string, error) {
	return ImagesFromChart(ctx, b.client, b.spec)
}
