package localpathstorageinstaller

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubectl"
	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/image"
	"github.com/devantler-tech/ksail/v7/pkg/svc/image/parser"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericiooptions"
)

//go:embed Dockerfile
var dockerfile string

const (
	// GitHub can answer 503 for longer than a few seconds. The waits add up to 75 seconds.
	manifestFetchAttempts = 6
	manifestFetchBaseWait = 3 * time.Second
	manifestFetchMaxWait  = 30 * time.Second
	// manifestFetchTimeout bounds one attempt. Listing images sets no deadline of its
	// own, so a server that accepts the connection and never answers would hang it.
	manifestFetchTimeout = 30 * time.Second
	manifestFileMode     = 0o600
)

// ErrManifestFetchFailed is returned when the manifest cannot be fetched from the remote URL.
var ErrManifestFetchFailed = errors.New("failed to fetch manifest")

// localPathProvisionerVersion returns the pinned Rancher local-path-provisioner version,
// extracted from the embedded Dockerfile (kept in sync by Dependabot). The image tag
// matches the upstream release tag used in the manifest URL path.
func localPathProvisionerVersion() string {
	return parser.ParseImageFromDockerfile(
		dockerfile,
		`FROM\s+docker\.io/rancher/local-path-provisioner:([^\s@]+)`,
		"local-path-provisioner",
	)
}

// localPathProvisionerManifestURL returns the upstream manifest URL for the pinned version.
func localPathProvisionerManifestURL() string {
	return "https://raw.githubusercontent.com/rancher/local-path-provisioner/" +
		localPathProvisionerVersion() + "/deploy/local-path-storage.yaml"
}

// Installer installs local-path-provisioner on Kind and Talos clusters.
type Installer struct {
	kubeconfig   string
	context      string
	timeout      time.Duration
	distribution v1alpha1.Distribution
	// manifestURL is the upstream manifest location. It is a field rather than a
	// package function call so unit tests can serve the manifest locally.
	manifestURL string
	// transport carries the manifest request. Nil means http.DefaultTransport; unit
	// tests set their own server's transport so a parallel test tearing down its
	// server cannot close a connection this installer is using.
	transport http.RoundTripper
	// retryWait is the wait before the second manifest request. Unit tests shorten it.
	retryWait time.Duration
}

// NewInstaller creates a new local-path-storage installer instance.
func NewInstaller(
	kubeconfig, context string,
	timeout time.Duration,
	distribution v1alpha1.Distribution,
) *Installer {
	return &Installer{
		kubeconfig:   kubeconfig,
		context:      context,
		timeout:      timeout,
		distribution: distribution,
		manifestURL:  localPathProvisionerManifestURL(),
		retryWait:    manifestFetchBaseWait,
	}
}

// Install installs local-path-provisioner if needed based on the distribution.
func (l *Installer) Install(ctx context.Context) error {
	// K3s already has local-path-provisioner by default, no action needed
	if l.distribution.ProvidesStorageByDefault() {
		return nil
	}

	return l.installLocalPathProvisioner(ctx)
}

// Uninstall is a no-op as we don't support uninstalling storage provisioners.
func (l *Installer) Uninstall(_ context.Context) error {
	return nil
}

// Images returns the container images used by local-path-provisioner.
// It fetches and parses the manifest from the upstream URL.
func (l *Installer) Images(ctx context.Context) ([]string, error) {
	// K3d/K3s already has local-path-provisioner, return empty list
	if l.distribution.ProvidesStorageByDefault() {
		return nil, nil
	}

	manifest, err := l.downloadManifest(ctx)
	if err != nil {
		return nil, err
	}

	images, err := image.ExtractImagesFromManifest(manifest)
	if err != nil {
		return nil, fmt.Errorf("extract images from local-path-storage manifest: %w", err)
	}

	return images, nil
}

// downloadManifest fetches the manifest. One temporary server error must not fail the whole command.
func (l *Installer) downloadManifest(ctx context.Context) (string, error) {
	// The timeout covers every try together, so retries never make a command hang for longer.
	if l.timeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, l.timeout)
		defer cancel()
	}

	var manifest string

	err := netretry.Do(ctx, manifestFetchAttempts, l.retryWait, manifestFetchMaxWait,
		func() error {
			var fetchErr error

			manifest, fetchErr = l.fetchManifest(ctx)

			return fetchErr
		},
		netretry.WithRetryable(isTemporaryFetchError),
		netretry.WithCancelError(func(ctxErr error) error {
			return fmt.Errorf("%w: %w", ErrManifestFetchFailed, ctxErr)
		}),
	)
	if err != nil {
		return "", err //nolint:wrapcheck // fetchManifest already describes the failure
	}

	return manifest, nil
}

// isTemporaryFetchError also covers every request that got no answer, such as "network is unreachable".
func isTemporaryFetchError(err error) bool {
	var requestError *url.Error

	return errors.As(err, &requestError) || netretry.IsRetryable(err)
}

// fetchManifest downloads the manifest once.
func (l *Installer) fetchManifest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.manifestURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	client := &http.Client{Transport: l.transport, Timeout: manifestFetchTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch manifest: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d", ErrManifestFetchFailed, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read manifest: %w", err)
	}

	return string(body), nil
}

// installLocalPathProvisioner installs Rancher local-path-provisioner on Kind clusters.
func (l *Installer) installLocalPathProvisioner(ctx context.Context) error {
	// Apply the manifest using kubectl
	err := l.applyManifest(ctx)
	if err != nil {
		return fmt.Errorf("failed to apply manifest: %w", err)
	}

	// Wait for the deployment to be ready
	err = l.waitForReadiness(ctx)
	if err != nil {
		return fmt.Errorf("failed waiting for local-path-provisioner readiness: %w", err)
	}

	// Mark the local-path storage class as default
	err = l.setDefaultStorageClass(ctx)
	if err != nil {
		return fmt.Errorf("failed to set default storage class: %w", err)
	}

	return nil
}

// applyManifest applies the local-path-provisioner manifest using the kubectl SDK. KSail downloads
// it first, because kubectl tries a URL only three times within about two seconds, without a time limit.
func (l *Installer) applyManifest(ctx context.Context) error {
	manifest, err := l.downloadManifest(ctx)
	if err != nil {
		return err
	}

	dir, err := os.MkdirTemp("", "ksail-local-path-storage-")
	if err != nil {
		return fmt.Errorf("create directory for manifest: %w", err)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	path := filepath.Join(dir, "local-path-storage.yaml")

	err = os.WriteFile(path, []byte(manifest), manifestFileMode)
	if err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}

	var stdout, stderr strings.Builder

	kubectlClient := kubectl.NewClient(genericiooptions.IOStreams{
		In:     strings.NewReader(""),
		Out:    &stdout,
		ErrOut: &stderr,
	})

	applyCmd := kubectlClient.CreateApplyCommand(l.kubeconfig)

	args := []string{"-f", path}
	if l.context != "" {
		args = append(args, "--context", l.context)
	}

	applyCmd.SetArgs(args)

	err = kubectl.ExecuteSafely(ctx, applyCmd)
	if err != nil {
		output := strings.TrimSpace(stdout.String() + stderr.String())
		if output != "" {
			return fmt.Errorf("kubectl apply failed: %w, output: %s", err, output)
		}

		return fmt.Errorf("kubectl apply failed: %w", err)
	}

	return nil
}

// waitForReadiness waits for the local-path-provisioner deployment to become ready.
func (l *Installer) waitForReadiness(ctx context.Context) error {
	clientset, err := k8s.NewClientset(l.kubeconfig, l.context)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	checks := []readiness.Check{
		{Type: "deployment", Namespace: "local-path-storage", Name: "local-path-provisioner"},
	}

	err = readiness.WaitForMultipleResources(ctx, clientset, checks, l.timeout)
	if err != nil {
		return fmt.Errorf("wait for local-path-provisioner deployment: %w", err)
	}

	return nil
}

// setDefaultStorageClass marks the local-path storage class as the default.
func (l *Installer) setDefaultStorageClass(ctx context.Context) error {
	clientset, err := k8s.NewClientset(l.kubeconfig, l.context)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	// Get the storage class
	storageClass, err := clientset.StorageV1().StorageClasses().Get(
		ctx,
		"local-path",
		metav1.GetOptions{},
	)
	if err != nil {
		return fmt.Errorf("failed to get storage class: %w", err)
	}

	// Add the default annotation
	if storageClass.Annotations == nil {
		storageClass.Annotations = make(map[string]string)
	}

	storageClass.Annotations["storageclass.kubernetes.io/is-default-class"] = "true"

	// Update the storage class
	_, err = clientset.StorageV1().StorageClasses().Update(
		ctx,
		storageClass,
		metav1.UpdateOptions{},
	)
	if err != nil {
		return fmt.Errorf("failed to update storage class: %w", err)
	}

	return nil
}
