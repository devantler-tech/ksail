// Package hetzner provides shared utilities for Hetzner Cloud installers.
package hetzner

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/internal/helmutil"
	hetznerprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	// Namespace is the Kubernetes namespace for Hetzner resources.
	Namespace = "kube-system"
	// SecretName is the name of the secret containing the Hetzner Cloud API token.
	SecretName = "hcloud"
	// TokenEnvVar is the environment variable that holds the Hetzner Cloud API token.
	TokenEnvVar = "HCLOUD_TOKEN"
	// repoName is the shared Helm repository name for all Hetzner charts.
	repoName = "hcloud"
	// repoURL is the shared Helm repository URL for all Hetzner charts.
	repoURL = "https://charts.hetzner.cloud"
	// cloudControllerName identifies the cloud controller among the Hetzner components.
	cloudControllerName = "hcloud-ccm"
	// networkRoutesEnv makes the cloud controller manage the routes of the private network.
	networkRoutesEnv = "HCLOUD_NETWORK_ROUTES_ENABLED"
	// networkRoutesOff is the value KSail installs when the operator owns the routes.
	networkRoutesOff = "false"
)

// ErrTokenNotSet is returned when the HCLOUD_TOKEN environment variable is not set.
var ErrTokenNotSet = fmt.Errorf("environment variable %s is not set", TokenEnvVar)

// EnsureSecret creates or updates the Hetzner Cloud API token secret in
// kube-system. Both the hcloud-ccm and hetzner-csi installers share this
// secret, so the logic lives here to avoid duplication.
//
// extraData contains additional key-value pairs to store alongside the token
// (e.g. "network" for CCM). These are merged into the existing secret data
// so that concurrent installers don't overwrite each other's keys.
func EnsureSecret(
	ctx context.Context,
	kubeconfig, kubeContext string,
	extraData map[string][]byte,
) error {
	token := os.Getenv(TokenEnvVar)
	if token == "" {
		return ErrTokenNotSet
	}

	clientset, err := k8s.NewClientset(kubeconfig, kubeContext)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	return ensureSecret(ctx, clientset, token, extraData)
}

// ensureSecret is the testable core of EnsureSecret. It accepts an injected
// kubernetes.Interface so that unit tests can substitute a fake clientset.
func ensureSecret(
	ctx context.Context,
	client kubernetes.Interface,
	token string,
	extraData map[string][]byte,
) error {
	desiredData := map[string][]byte{
		"token": []byte(token),
	}

	for k, v := range extraData {
		if k == "token" {
			continue
		}

		desiredData[k] = v
	}

	secret := &corev1.Secret{
		Name:      SecretName,
		Namespace: Namespace,
		Data:      desiredData,
	}

	secretsClient := client.CoreV1().Secrets(Namespace)

	existingSecret, err := secretsClient.Get(ctx, SecretName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get secret: %w", err)
		}

		return createOrUpdateOnConflict(ctx, client, secret)
	}

	return updateSecretIfNeeded(ctx, client, existingSecret, secret.Data)
}

// createOrUpdateOnConflict creates the secret. If a concurrent installer
// already created it (AlreadyExists), the secret is fetched and updated instead.
func createOrUpdateOnConflict(
	ctx context.Context,
	client kubernetes.Interface,
	secret *corev1.Secret,
) error {
	secretsClient := client.CoreV1().Secrets(Namespace)

	_, err := secretsClient.Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create secret: %w", err)
		}

		// Another concurrent installer created the secret between the Get and
		// Create calls. Fetch and update it to ensure the token is current.
		existingSecret, getErr := secretsClient.Get(ctx, SecretName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing secret: %w", getErr)
		}

		return updateSecretIfNeeded(ctx, client, existingSecret, secret.Data)
	}

	return nil
}

// updateSecretIfNeeded merges the desired keys into the existing secret data.
// It skips the update when all desired keys already match. Otherwise it uses
// retry.RetryOnConflict to handle 409 Conflict errors from concurrent updaters.
// Merging (rather than replacing) ensures that concurrent installers (e.g. CCM
// writing "network" and CSI writing only "token") don't overwrite each other's keys.
func updateSecretIfNeeded(
	ctx context.Context,
	client kubernetes.Interface,
	existingSecret *corev1.Secret,
	desiredData map[string][]byte,
) error {
	if !k8s.MergeSecretData(existingSecret, desiredData) {
		return nil
	}

	secretsClient := client.CoreV1().Secrets(Namespace)

	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := secretsClient.Get(ctx, SecretName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get secret for update: %w", err)
		}

		if !k8s.MergeSecretData(latest, desiredData) {
			return nil
		}

		_, err = secretsClient.Update(ctx, latest, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("update secret: %w", err)
		}

		return nil
	})
	if retryErr != nil {
		return fmt.Errorf("failed to update secret: %w", retryErr)
	}

	return nil
}

// BuildNetworkSecretData returns the extra key-value pairs for the shared "hcloud"
// Kubernetes secret that make the Hetzner private network name available to CCM and CSI
// charts via their default valueFrom.secretKeyRef (environment variable HCLOUD_NETWORK).
// Returns nil when networkName is empty so callers can skip the key without branching.
func BuildNetworkSecretData(networkName string) map[string][]byte {
	if networkName == "" {
		return nil
	}

	return map[string][]byte{
		"network": []byte(networkName),
	}
}

// InstallWithSecret ensures the Hetzner Cloud API token secret exists and then
// installs or upgrades a Helm chart via the given helmutil.Base.
// extraData contains additional key-value pairs to store in the secret
// alongside the token (e.g. "network" for CCM).
func InstallWithSecret(
	ctx context.Context,
	base *helmutil.Base,
	kubeconfig, kubeContext string,
	extraData map[string][]byte,
) error {
	err := EnsureSecret(ctx, kubeconfig, kubeContext, extraData)
	if err != nil {
		return fmt.Errorf("failed to create hetzner secret: %w", err)
	}

	err = base.Install(ctx)
	if err != nil {
		return fmt.Errorf("install chart: %w", err)
	}

	return nil
}

// Installer is a shared Hetzner Cloud installer that embeds helmutil.Base and
// adds a pre-install step to create the required Kubernetes HCLOUD_TOKEN secret.
// Both hcloudccm and hetznercsi installers delegate to this type.
type Installer struct {
	*helmutil.Base

	kubeconfig string
	context    string
	name       string
	secretData map[string][]byte
}

// ChartConfig holds the chart-specific parameters that differ between Hetzner installers.
type ChartConfig struct {
	// Name identifies the component (e.g. "hcloud-ccm", "hetzner-csi").
	Name string
	// ReleaseName is the Helm release name.
	ReleaseName string
	// ChartName is the fully-qualified chart name (e.g. "hcloud/hcloud-csi").
	ChartName string
	// Version is the pinned chart version.
	Version string
	// ValuesYaml is optional Helm values YAML to pass to the chart.
	ValuesYaml string
	// SecretData contains additional key-value pairs to store in the shared
	// "hcloud" Kubernetes secret alongside the API token. For example, CCM
	// stores {"network": "<name>"} so the chart's default valueFrom.secretKeyRef
	// can read it.
	SecretData map[string][]byte
}

// NewInstaller creates a standard Hetzner Cloud installer with the shared
// repository, namespace, and Helm flags. Only the chart-specific parameters
// (name, release name, chart name, version) differ between Hetzner installers.
func NewInstaller(
	client helm.Interface,
	kubeconfig, kubeContext string,
	timeout time.Duration,
	cfg ChartConfig,
) *Installer {
	return &Installer{
		Base: helmutil.NewBase(
			cfg.Name,
			client,
			timeout,
			&helm.RepositoryEntry{
				Name: repoName,
				URL:  repoURL,
			},
			&helm.ChartSpec{
				ReleaseName:     cfg.ReleaseName,
				ChartName:       cfg.ChartName,
				Namespace:       Namespace,
				Version:         cfg.Version,
				RepoURL:         repoURL,
				CreateNamespace: false,
				Atomic:          true,
				Wait:            true,
				WaitForJobs:     true,
				Timeout:         timeout,
				ValuesYaml:      cfg.ValuesYaml,
			},
		),
		kubeconfig: kubeconfig,
		context:    kubeContext,
		name:       cfg.Name,
		secretData: cfg.SecretData,
	}
}

// Install creates the required Hetzner Cloud API token secret and then
// installs or upgrades the component via its Helm chart.
func (h *Installer) Install(ctx context.Context) error {
	base, err := h.installBase(ctx)
	if err != nil {
		return err
	}

	err = InstallWithSecret(ctx, base, h.kubeconfig, h.context, h.networkSecretData(ctx))
	if err != nil {
		return fmt.Errorf("install %s: %w", h.name, err)
	}

	return nil
}

// ValuesDrifted compares the release with the values Install would send, so a kept route setting
// is not drift.
func (h *Installer) ValuesDrifted(ctx context.Context) (bool, error) {
	drifted, err := h.Base.ValuesDrifted(ctx)
	if err != nil {
		return false, fmt.Errorf("compare %s values: %w", h.name, err)
	}

	if !drifted {
		return false, nil
	}

	base, err := h.keepDisabledRoutes(ctx)
	if err != nil {
		return false, err
	}

	drifted, err = base.ValuesDrifted(ctx)
	if err != nil {
		return false, fmt.Errorf("compare %s values: %w", h.name, err)
	}

	return drifted, nil
}

// installBase returns the chart Install uses: the archived one during a recovery, otherwise the
// published one with the route setting the cluster already has.
func (h *Installer) installBase(ctx context.Context) (*helmutil.Base, error) {
	path := bootstrapassets.Path(ctx, bootstrapassets.HetznerChart)
	if h.name != cloudControllerName || path == "" {
		return h.keepDisabledRoutes(ctx)
	}

	if _, prepared := hetznerprovider.BootstrapResourcesFromContext(ctx); !prepared {
		return nil, fmt.Errorf(
			"%w: cloud controller needs the approved network",
			hetznerprovider.ErrBootstrapResourceMismatch,
		)
	}

	// The archived Cilium chart uses overlay networking. Keep the approved provider route intact.
	return h.WithLocalChart(path, disabledRoutes()), nil
}

// keepDisabledRoutes leaves the network routes to the operator when the installed cloud controller
// already does. Only the installed release records that the cluster was created from archived
// assets: neither ksail.yaml nor a later update names them.
func (h *Installer) keepDisabledRoutes(ctx context.Context) (*helmutil.Base, error) {
	if h.name != cloudControllerName {
		return h.Base, nil
	}

	rendered, err := h.RenderedValues()
	if err != nil {
		return nil, fmt.Errorf("render %s values: %w", h.name, err)
	}

	// Helm keeps every deployed value on an upgrade that sends none.
	if len(rendered) == 0 {
		return h.Base, nil
	}

	recorded, managed, err := h.RecordedValues(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the route setting of %s: %w", h.name, err)
	}

	value, _, err := unstructured.NestedFieldNoCopy(recorded, "env", networkRoutesEnv, "value")
	if err != nil || !managed || value != networkRoutesOff {
		// Values of another shape do not hold the setting KSail writes.
		return h.Base, nil //nolint:nilerr // Not an unreadable release, only a different one.
	}

	return h.WithValueOverrides(disabledRoutes()), nil
}

func disabledRoutes() map[string]string {
	return map[string]string{"env." + networkRoutesEnv + ".value": strconv.Quote(networkRoutesOff)}
}

// networkSecretData returns the data this component adds to the shared secret. Every component
// writes the same network key, so with prepared resources each one writes the approved ID.
func (h *Installer) networkSecretData(ctx context.Context) map[string][]byte {
	resources, prepared := hetznerprovider.BootstrapResourcesFromContext(ctx)
	if !prepared {
		return h.secretData
	}

	return BuildNetworkSecretData(strconv.FormatInt(resources.NetworkID, 10))
}
