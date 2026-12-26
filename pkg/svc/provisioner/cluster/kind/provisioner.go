package kindprovisioner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/marshaller"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	runner "github.com/devantler-tech/ksail/v7/pkg/runner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/cluster"
	kindcmd "sigs.k8s.io/kind/pkg/cmd"
	createcluster "sigs.k8s.io/kind/pkg/cmd/kind/create/cluster"
	deletecluster "sigs.k8s.io/kind/pkg/cmd/kind/delete/cluster"
	getclusters "sigs.k8s.io/kind/pkg/cmd/kind/get/clusters"
	"sigs.k8s.io/kind/pkg/log"
)

// This allows kind's console output to be displayed in real-time.
// Only info-level messages (V(0)) are enabled to avoid verbose debug output.
type streamLogger struct {
	writer io.Writer
}

// Warn streams a kind warning line to the writer.
func (l *streamLogger) Warn(message string) {
	l.write(message)
}

// Warnf streams a formatted kind warning line to the writer.
func (l *streamLogger) Warnf(format string, args ...any) {
	l.write(fmt.Sprintf(format, args...))
}

// Error streams a kind error line to the writer.
func (l *streamLogger) Error(message string) {
	l.write(message)
}

// Errorf streams a formatted kind error line to the writer.
func (l *streamLogger) Errorf(format string, args ...any) {
	l.write(fmt.Sprintf(format, args...))
}

// noopInfoLogger discards verbose/debug messages (V(1) and higher).
type noopInfoLogger struct{}

// Info discards a verbose kind info line.
func (noopInfoLogger) Info(string) {}

// Infof discards a formatted verbose kind info line.
func (noopInfoLogger) Infof(string, ...any) {}

// Enabled reports that verbose logging is off.
func (noopInfoLogger) Enabled() bool { return false }

// V returns the logger for the given verbosity: the streaming logger for
// info-level (V(0)) output, a no-op for verbose/debug levels.
func (l *streamLogger) V(level log.Level) log.InfoLogger {
	// Only enable info-level messages (V(0)), suppress verbose/debug (V(1+))
	if level > 0 {
		return noopInfoLogger{}
	}

	return l
}

// Info streams a kind info line to the writer.
func (l *streamLogger) Info(message string) {
	l.write(message)
}

// Infof streams a formatted kind info line to the writer.
func (l *streamLogger) Infof(format string, args ...any) {
	l.write(fmt.Sprintf(format, args...))
}

// Enabled reports that info-level streaming is on.
func (l *streamLogger) Enabled() bool {
	return true
}

// write emits one line to the writer, tolerating a nil logger and blank
// messages (kind emits those as progress separators).
func (l *streamLogger) write(message string) {
	if l == nil {
		return
	}

	if message == "" {
		_, _ = io.WriteString(l.writer, "\n")

		return
	}

	if strings.ContainsRune(message, '\r') || strings.HasSuffix(message, "\n") {
		_, _ = io.WriteString(l.writer, message)

		return
	}

	_, _ = io.WriteString(l.writer, message+"\n")
}

// Provider describes the subset of methods from kind's Provider used here.
type Provider interface {
	Create(name string, opts ...cluster.CreateOption) error
	Delete(name, kubeconfigPath string) error
	List() ([]string, error)
	ListNodes(name string) ([]string, error)
	KubeConfig(name string, internal bool) (string, error)
}

// Provisioner is an implementation of the ClusterProvisioner interface for provisioning kind clusters.
// It uses kind's Cobra commands where available (create, delete, list) and delegates
// infrastructure operations (start, stop) to the injected Provider.
type Provisioner struct {
	// RecreationRequiredUpgrader supplies the recreation-based Upgrader behavior and
	// metadata accessors shared with K3d/VCluster. Kind keeps its own
	// GetCurrentVersions and PrepareConfigForVersion (see upgrader.go).
	clusterupdate.RecreationRequiredUpgrader

	kubeConfig        string
	kindConfig        *v1alpha4.Cluster
	kindSDKProvider   Provider
	infraProvider     provider.Provider
	runner            runner.CommandRunner
	componentDetector *detector.ComponentDetector
	// Nested diagnostics keep failed nodes inside their existing owned DinD pod
	// until the caller captures bounded evidence and performs the normal delete.
	retainOnFailure bool
	// nested is set for a cluster inside a pod. Its provider lists that pod, not the nodes in it.
	nested bool
	// waitForReady blocks until the cluster is genuinely ready (API reachable
	// and a basic authorized read succeeds). It is a seam so tests can run
	// Start() without a live cluster. Defaults to k8s.WaitForClusterReady.
	waitForReady func(ctx context.Context, kubeconfigPath, contextName string) error
}

// NewProvisioner constructs a Provisioner with explicit dependencies for the
// kind SDK provider and infrastructure provider. kubeConfig is used verbatim;
// callers that accept an explicit user path must resolve it before construction.
func NewProvisioner(
	kindConfig *v1alpha4.Cluster,
	kubeConfig string,
	kindSDKProvider Provider,
	infraProvider provider.Provider,
) *Provisioner {
	return NewProvisionerWithRunner(
		kindConfig,
		kubeConfig,
		kindSDKProvider,
		infraProvider,
		runner.NewCobraCommandRunner(os.Stdout, os.Stderr),
	)
}

// NewProvisionerWithRunner constructs a Provisioner with
// an explicit command runner for testing purposes.
func NewProvisionerWithRunner(
	kindConfig *v1alpha4.Cluster,
	kubeConfig string,
	kindSDKProvider Provider,
	infraProvider provider.Provider,
	runner runner.CommandRunner,
) *Provisioner {
	return &Provisioner{
		RecreationRequiredUpgrader: newRecreationUpgrader(),
		kubeConfig:                 kubeConfig,
		kindConfig:                 kindConfig,
		kindSDKProvider:            kindSDKProvider,
		infraProvider:              infraProvider,
		runner:                     runner,
		waitForReady:               k8s.WaitForClusterReady,
	}
}

// SetProvider sets the infrastructure provider for node operations.
// This implements the ProviderAware interface.
func (k *Provisioner) SetProvider(p provider.Provider) {
	k.infraProvider = p
}

// WithComponentDetector sets the component detector for querying cluster state.
func (k *Provisioner) WithComponentDetector(d *detector.ComponentDetector) {
	k.componentDetector = d
}

// SetComponentDetector sets the component detector for querying cluster state.
// This implements the ComponentDetectorAware interface.
func (k *Provisioner) SetComponentDetector(d *detector.ComponentDetector) {
	k.WithComponentDetector(d)
}

// Create creates a kind cluster using kind's Cobra command.
func (k *Provisioner) Create(ctx context.Context, name string) error {
	target := setName(name, k.kindConfig.Name)

	// Serialize config to temp file (required by kind's Cobra command)
	tmpFile, err := os.CreateTemp("", "kind-config-*.yaml")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}

	defer func() { _ = tmpFile.Close() }()
	defer func() {
		_ = os.Remove(tmpFile.Name())
	}()

	marshaller := marshaller.NewYAMLMarshaller[*v1alpha4.Cluster]()

	configYAML, err := marshaller.Marshal(k.kindConfig)
	if err != nil {
		return fmt.Errorf("marshal kind config: %w", err)
	}

	const configFilePerms = 0o600

	err = os.WriteFile(
		tmpFile.Name(),
		[]byte(configYAML),
		configFilePerms,
	)
	if err != nil {
		return fmt.Errorf("write temp config file: %w", err)
	}

	// Kind writes output through its logger interface - send directly to stdout
	logger := &streamLogger{writer: os.Stdout}

	// Set up IOStreams - kind commands may also write here
	streams := kindcmd.IOStreams{
		Out:    os.Stdout,
		ErrOut: os.Stderr,
	}

	cmd := createcluster.NewCommand(logger, streams)

	args := []string{"--name", target, "--config", tmpFile.Name()}
	if k.retainOnFailure {
		args = append(args, "--retain")
	}

	if k.kubeConfig != "" {
		args = append(args, "--kubeconfig", k.kubeConfig)
	}

	_, err = k.runner.Run(ctx, cmd, args)
	if err != nil {
		return fmt.Errorf("failed to create kind cluster%s: %w", kindBootstrapDiagnostic(err), err)
	}

	return nil
}

// Delete deletes a kind cluster using kind's Cobra command.
// Returns clustererr.ErrClusterNotFound if the cluster does not exist.
func (k *Provisioner) Delete(ctx context.Context, name string) error {
	target := setName(name, k.kindConfig.Name)

	// Check if cluster exists before attempting to delete
	exists, err := k.Exists(ctx, target)
	if err != nil {
		return fmt.Errorf("failed to check cluster existence: %w", err)
	}

	if !exists {
		return fmt.Errorf("%w: %s", clustererr.ErrClusterNotFound, target)
	}

	// Kind writes output through its logger interface - send directly to stdout
	logger := &streamLogger{writer: os.Stdout}

	// Set up IOStreams - kind commands may also write here
	streams := kindcmd.IOStreams{
		Out:    os.Stdout,
		ErrOut: os.Stderr,
	}

	cmd := deletecluster.NewCommand(logger, streams)

	args := []string{"--name", target}
	if k.kubeConfig != "" {
		args = append(args, "--kubeconfig", k.kubeConfig)
	}

	_, err = k.runner.Run(ctx, cmd, args)
	if err != nil {
		return fmt.Errorf("failed to delete kind cluster: %w", err)
	}

	return nil
}

// RefreshKubeconfig reads the kubeconfig from a running kind cluster and saves it. The other
// entries and the selected context of an existing file stay as they are.
// This implements the KubeconfigRefresher interface.
func (k *Provisioner) RefreshKubeconfig(_ context.Context, name string) error {
	target := setName(name, k.kindConfig.Name)

	data, err := k.kindSDKProvider.KubeConfig(target, false)
	if err != nil {
		return fmt.Errorf("read kubeconfig from kind cluster %q: %w", target, err)
	}

	err = k8s.MergeRefreshedKubeconfig(k.kubeConfig, []byte(data))
	if err != nil {
		return fmt.Errorf("save kubeconfig of kind cluster %q: %w", target, err)
	}

	return nil
}

// Start starts a kind cluster.
// Delegates to the infrastructure provider for container operations, then waits
// for the cluster to be genuinely ready (API reachable + a basic authorized
// read succeeds) so callers get a usable cluster rather than one that races the
// API server's authorizer warm-up.
func (k *Provisioner) Start(ctx context.Context, name string) error {
	err := k.withProvider(ctx, name, "start", func(ctx context.Context, clusterName string) error {
		return k.infraProvider.StartNodes(ctx, clusterName)
	})
	if err != nil {
		return err
	}

	target := setName(name, k.kindConfig.Name)

	err = k.waitForReady(ctx, k.kubeConfig, "kind-"+target)
	if err != nil {
		return fmt.Errorf("wait for kind cluster ready: %w", err)
	}

	return nil
}

// Stop stops a kind cluster.
// Delegates to the infrastructure provider for container operations.
func (k *Provisioner) Stop(ctx context.Context, name string) error {
	return k.withProvider(ctx, name, "stop", func(ctx context.Context, clusterName string) error {
		return k.infraProvider.StopNodes(ctx, clusterName)
	})
}

// List returns all kind clusters using kind's Cobra command.
func (k *Provisioner) List(ctx context.Context) ([]string, error) {
	// Use a buffer to capture output without displaying it
	var outBuf bytes.Buffer

	// Kind writes output through its logger interface - capture to buffer
	logger := &streamLogger{writer: &outBuf}

	// Set up IOStreams - capture kind commands output to buffer
	// Note: Kind's getclusters command writes to streams.Out directly (via fmt.Fprintln),
	// not through cmd.SetOut(), so we read from outBuf primarily.
	streams := kindcmd.IOStreams{
		Out:    &outBuf,
		ErrOut: io.Discard,
	}

	cmd := getclusters.NewCommand(logger, streams)

	result, err := k.runner.Run(ctx, cmd, []string{})
	if err != nil {
		return nil, fmt.Errorf("failed to list kind clusters: %w", err)
	}

	const noKindClustersMsg = "No kind clusters found."

	// Parse output - Kind writes cluster names via fmt.Fprintln(streams.Out, ...)
	// which goes to outBuf. If outBuf is empty (e.g., in mocked tests), fall back
	// to result.Stdout for compatibility.
	output := outBuf.Bytes()
	if len(output) == 0 {
		output = []byte(result.Stdout)
	}

	lines := bytes.Split(output, []byte("\n"))

	var clusters []string

	for _, line := range lines {
		name := string(bytes.TrimSpace(line))
		if name != "" && name != noKindClustersMsg {
			clusters = append(clusters, name)
		}
	}

	return clusters, nil
}

// Exists checks if a kind cluster exists.
func (k *Provisioner) Exists(ctx context.Context, name string) (bool, error) {
	clusters, err := k.List(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to list kind clusters: %w", err)
	}

	target := setName(name, k.kindConfig.Name)

	if slices.Contains(clusters, target) {
		return true, nil
	}

	return false, nil
}

// --- internals ---

// withProvider executes a provider operation with proper nil check and error wrapping.
func (k *Provisioner) withProvider(
	ctx context.Context,
	name string,
	operationName string,
	providerFunc func(ctx context.Context, clusterName string) error,
) error {
	target := setName(name, k.kindConfig.Name)

	err := clustererr.RunProviderOp(
		ctx, k.infraProvider, target, operationName, providerFunc,
	)
	if err != nil {
		return fmt.Errorf("kind provider op: %w", err)
	}

	return nil
}

// setName resolves the effective cluster name: the explicit name when given,
// otherwise the name declared in the kind config.
func setName(name string, kindConfigName string) string {
	target := name
	if target == "" {
		target = kindConfigName
	}

	return target
}
