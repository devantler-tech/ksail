package argocdinstaller

import (
	"context"
	"fmt"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/helmutil"
)

const (
	argoCDReleaseName = "argocd"
	argoCDNamespace   = "argocd"
	argoCDChartName   = "oci://ghcr.io/argoproj/argo-helm/argo-cd"
)

// Installer installs or upgrades Argo CD via its Helm OCI chart.
//
// It implements installer.Installer semantics (Install/Uninstall) so it can be
// orchestrated by cluster lifecycle flows.
type Installer struct {
	timeout     time.Duration
	client      helm.Interface
	sopsEnabled bool
	haEnabled   bool
}

// NewInstaller creates a new Argo CD installer instance.
// When sopsEnabled is true the chart is deployed with a CMP sidecar that
// transparently decrypts SOPS-encrypted manifests using an Age key.
// When haEnabled is true the chart is configured with HA defaults
// (replicas, PDB) for server and repo-server.
func NewInstaller(
	client helm.Interface,
	timeout time.Duration,
	sopsEnabled bool,
	haEnabled bool,
) *Installer {
	return &Installer{
		client:      client,
		timeout:     timeout,
		sopsEnabled: sopsEnabled,
		haEnabled:   haEnabled,
	}
}

// Install installs or upgrades Argo CD via its Helm chart. A release a GitOps controller
// owns is left alone, as for every other KSail component.
func (a *Installer) Install(ctx context.Context) error {
	skip, err := helmutil.SkipIfGitOpsManaged(
		ctx,
		a.client,
		"argocd",
		argoCDReleaseName,
		argoCDNamespace,
	)
	if err != nil {
		return fmt.Errorf("failed to install Argo CD: %w", err)
	}

	if skip {
		return nil
	}

	err = a.helmInstallOrUpgrade(ctx)
	if err != nil {
		return fmt.Errorf("failed to install Argo CD: %w", err)
	}

	return nil
}

// Uninstall removes the Helm release for Argo CD.
func (a *Installer) Uninstall(ctx context.Context) error {
	err := a.client.UninstallRelease(ctx, argoCDReleaseName, argoCDNamespace)
	if err != nil {
		return fmt.Errorf("failed to uninstall Argo CD release: %w", err)
	}

	return nil
}

// ValuesDrifted reports whether the installed Argo CD release carries other
// user-supplied values than this installer renders (ksail#7772), using the
// shared comparison: a missing or Flux- or Argo CD-owned release is not drift.
func (a *Installer) ValuesDrifted(ctx context.Context) (bool, error) {
	drifted, err := helmutil.NewBase("argocd", a.client, a.timeout, nil, a.chartSpec()).
		ValuesDrifted(ctx)
	if err != nil {
		return false, fmt.Errorf("compare Argo CD values: %w", err)
	}

	return drifted, nil
}

// StoppedWorkloads returns the workloads of the installed Argo CD release that are gone or scaled
// to 0, see [helmutil.Base.StoppedWorkloads].
func (a *Installer) StoppedWorkloads(ctx context.Context) ([]string, error) {
	//nolint:wrapcheck // helmutil already wraps with the component name
	return helmutil.NewBase("argocd", a.client, a.timeout, nil, a.chartSpec()).
		StoppedWorkloads(ctx)
}

// Images returns the container images used by Argo CD.
func (a *Installer) Images(ctx context.Context) ([]string, error) {
	images, err := helmutil.ImagesFromChart(ctx, a.client, a.chartSpec())
	if err != nil {
		return nil, fmt.Errorf("listing images: %w", err)
	}

	return images, nil
}

func (a *Installer) chartSpec() *helm.ChartSpec {
	spec := &helm.ChartSpec{
		ReleaseName:     argoCDReleaseName,
		ChartName:       argoCDChartName,
		Namespace:       argoCDNamespace,
		Version:         chartVersion(),
		CreateNamespace: true,
		Atomic:          true,
		UpgradeCRDs:     true,
		Timeout:         a.timeout,
		Wait:            true,
		WaitForJobs:     true,
	}

	if a.sopsEnabled {
		spec.ValuesYaml = buildSOPSValuesYaml()
	}

	if a.haEnabled {
		if spec.SetValues == nil {
			spec.SetValues = make(map[string]string)
		}

		spec.SetValues["server.replicas"] = "2"
		spec.SetValues["repoServer.replicas"] = "2"
		spec.SetValues["server.pdb.enabled"] = "true"
		spec.SetValues["server.pdb.minAvailable"] = "1"
		spec.SetValues["repoServer.pdb.enabled"] = "true"
		spec.SetValues["repoServer.pdb.minAvailable"] = "1"
	}

	return spec
}

func (a *Installer) helmInstallOrUpgrade(ctx context.Context) error {
	spec := a.chartSpec()

	// Set context deadline longer than Helm timeout to ensure Helm has
	// sufficient time to complete its kstatus-based wait operation.
	// Add 5 minutes buffer to the Helm timeout.
	contextTimeout := a.timeout + helm.ContextTimeoutBuffer

	timeoutCtx, cancel := context.WithTimeout(ctx, contextTimeout)
	defer cancel()

	err := helm.InstallChartWithRetry(timeoutCtx, a.client, spec, "argocd")
	if err != nil {
		return fmt.Errorf("installing argocd chart: %w", err)
	}

	return nil
}
