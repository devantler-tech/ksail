package kubeconfighook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	omniprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// expiryBuffer is subtracted from the token's exp claim so that refresh
	// happens a short while before the token actually expires.
	expiryBuffer = 5 * time.Minute

	// kubeconfigDirMode is the directory mode used when creating the parent
	// directory for the kubeconfig on initial fetch (e.g. fresh CI runners).
	kubeconfigDirMode = 0o700

	// jwtParts is the expected number of dot-separated segments in a JWT
	// (header.payload.signature). Requiring exactly 3 prevents non-JWT
	// bearer tokens that happen to contain a dot from being parsed.
	jwtParts = 3

	// staleCheckTimeout is the timeout for the lightweight API health check
	// used to detect stale kubeconfigs (e.g., after cluster recreation).
	staleCheckTimeout = 3 * time.Second

	// unreachableCheckAttempts and unreachableCheckPause keep one lost connection from
	// reading as an offline API server.
	unreachableCheckAttempts = 3
	unreachableCheckPause    = time.Second
)

// MaybeRefreshOmniKubeconfig checks whether the current kubeconfig's service-account
// token is expired or stale for Omni-managed clusters and transparently refreshes it.
// It also performs an initial fetch when the kubeconfig file does not yet exist
// (e.g. on a fresh CI runner) so downstream Helm/Flux/GitOps operations have a
// kubeconfig to work against.
//
// This function is designed to be called from Cobra PersistentPreRunE hooks.
// It is a fast no-op when:
//   - No KSail config is found or the provider is not Omni
//   - The user passed --kubeconfig explicitly (they manage it themselves)
//
// When the kubeconfig file exists, this function first checks JWT token expiry
// (~1ms, local-only). If the token is still valid, a lightweight API server
// probe (up to staleCheckTimeout) detects credentials that are structurally
// valid but rejected by a recreated cluster.
//
// Refresh is triggered when:
//   - The kubeconfig file does not yet exist (initial fetch)
//   - The JWT token in the kubeconfig is expired or about to expire
//   - The kubeconfig credentials are rejected by the API server (e.g., after
//     cluster recreation with the same name)
//
// On refresh failure, a warning is logged but the error is not propagated —
// the command proceeds with whatever (if any) kubeconfig is on disk.
func MaybeRefreshOmniKubeconfig(cmd *cobra.Command) {
	cfg, distCfg, canonicalPath := resolveOmniKubeconfigPath(cmd)
	if cfg == nil {
		return
	}

	clusterName := resolveClusterName(distCfg, canonicalPath)

	desiredContext := cfg.Spec.Cluster.Connection.Context
	checkedContext := desiredContext

	if desiredContext == "" && clusterName != "" {
		desiredContext = cfg.Spec.Cluster.Distribution.ContextName(clusterName)

		// The selected context may belong to another cluster, whose credentials say nothing about this
		// one. Without an entry for this cluster it is still the best guess. Without a usable selection
		// the empty name counts as stale, and the refresh then selects this cluster.
		if selectsAnyAndHasContext(canonicalPath, desiredContext) {
			checkedContext = desiredContext
		}
	}

	fileExists, shouldRefresh := evaluateKubeconfigRefresh(canonicalPath, checkedContext)
	if !shouldRefresh {
		return
	}

	performOmniKubeconfigRefresh(
		cmd, cfg.Spec.Provider.Omni, clusterName, desiredContext, canonicalPath, fileExists,
	)
}

// selectsAnyAndHasContext reports whether the kubeconfig selects a context that exists and also has
// an entry for contextName.
func selectsAnyAndHasContext(kubeconfigPath, contextName string) bool {
	cfg, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		return false
	}

	_, selected := cfg.Contexts[cfg.CurrentContext]
	_, exists := cfg.Contexts[contextName]

	return selected && exists
}

// evaluateKubeconfigRefresh determines whether the Omni kubeconfig at
// canonicalPath needs to be (re)fetched. It returns whether the file currently
// exists and whether a refresh should be triggered.
func evaluateKubeconfigRefresh(canonicalPath, kubeconfigContext string) (bool, bool) {
	_, statErr := os.Stat(canonicalPath)

	switch {
	case statErr == nil:
		if IsTokenExpired(canonicalPath, kubeconfigContext) {
			return true, true
		}

		// When the token is not expired, check if the credentials are still
		// accepted by the API server. After cluster recreation the token may
		// be structurally valid (not expired) but rejected by the new cluster.
		return true, IsKubeconfigStale(canonicalPath, kubeconfigContext)
	case os.IsNotExist(statErr):
		// Fresh runner: no kubeconfig yet. Fetch it from Omni so downstream
		// operations (component detection, Helm, Flux) can connect.
		return false, true
	default:
		// Some other stat error (e.g. permission). Leave it alone — a later
		// step will surface the real error.
		return false, false
	}
}

// performOmniKubeconfigRefresh runs the actual Omni refresh/fetch and reports
// progress via cmd's output. It is only invoked after evaluateKubeconfigRefresh
// has decided a refresh is warranted.
func performOmniKubeconfigRefresh(
	cmd *cobra.Command,
	omniOpts v1alpha1.OptionsOmni,
	clusterName, desiredContext, canonicalPath string,
	fileExists bool,
) {
	if clusterName == "" {
		if !fileExists {
			notify.Warningf(cmd.OutOrStderr(),
				"cannot auto-fetch Omni kubeconfig: unable to determine cluster name from config")
		}

		return
	}

	if !fileExists {
		mkErr := fsutil.MkdirAll(filepath.Dir(canonicalPath), kubeconfigDirMode)
		if mkErr != nil {
			notify.Warningf(cmd.OutOrStderr(),
				"failed to create kubeconfig directory: %v", mkErr)

			return
		}
	}

	refreshErr := refreshKubeconfig(
		cmd.Context(),
		omniOpts,
		clusterName,
		desiredContext,
		canonicalPath,
	)
	if refreshErr != nil {
		notify.Warningf(cmd.OutOrStderr(), "failed to refresh Omni kubeconfig: %v", refreshErr)

		return
	}

	if !fileExists {
		notify.Activityf(cmd.OutOrStderr(),
			"fetched Omni kubeconfig to %s", canonicalPath)
	}
}

// resolveOmniKubeconfigPath loads the KSail config, verifies the provider is
// Omni, and returns the canonicalized kubeconfig path together with the
// cluster config and distribution config.
//
// Returns nils when a refresh/fetch is not applicable: non-Omni provider,
// missing config, or path resolution failure. Does NOT skip when the
// kubeconfig file is absent — callers decide whether to trigger an initial
// fetch in that case.
func resolveOmniKubeconfigPath(
	cmd *cobra.Command,
) (*v1alpha1.Cluster, *clusterprovisioner.DistributionConfig, string) {
	// If the user explicitly passed --kubeconfig, they are managing the
	// kubeconfig themselves — skip auto-refresh.
	if isKubeconfigFlagExplicit(cmd) {
		return nil, nil, ""
	}

	cfgManager := kubeconfig.NewSilentConfigManager(cmd)

	cfg, loadErr := cfgManager.Load(configmanager.LoadOptions{Silent: true, SkipValidation: true})
	if loadErr != nil || cfg == nil || !cfgManager.IsConfigFileFound() {
		return nil, nil, ""
	}

	if cfg.Spec.Cluster.Provider != v1alpha1.ProviderOmni {
		return nil, nil, ""
	}

	kubeconfigPath, pathErr := kubeconfig.GetKubeconfigPathFromConfig(cfg)
	if pathErr != nil {
		return nil, nil, ""
	}

	// Canonicalize for containment-safety, but fall back to filepath.Abs only
	// when the parent directory does not exist yet (e.g. on a fresh CI runner
	// where ~/.kube/ is still missing). EvalCanonicalPath requires the parent
	// to exist, and without this fallback the initial-fetch branch would be
	// silently skipped — the exact regression #4112 is about. For any other
	// error (permission denied, I/O error, etc.) we bail out rather than
	// bypass canonicalization on a non-canonical path.
	canonicalPath, canonErr := fsutil.EvalCanonicalPath(kubeconfigPath)
	if canonErr != nil {
		if !errors.Is(canonErr, fs.ErrNotExist) {
			return nil, nil, ""
		}

		absPath, absErr := filepath.Abs(kubeconfigPath)
		if absErr != nil {
			return nil, nil, ""
		}

		canonicalPath = absPath
	}

	return cfg, cfgManager.DistributionConfig, canonicalPath
}

// isKubeconfigFlagExplicit returns true when the command has a --kubeconfig
// flag and the user explicitly set it on the command line.
func isKubeconfigFlagExplicit(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}

	kubeconfigFlag := cmd.Flag("kubeconfig")

	return kubeconfigFlag != nil && kubeconfigFlag.Changed
}

// resolveClusterName determines the Omni cluster name from available sources.
// Priority: distribution config → kubeconfig current context.
//
// This delegates to the shared lifecycle.ResolveClusterName resolver, encoding
// the Omni-specific distconfig-over-kubeconfig priority via
// WithDistConfigPriority (so the Talos distribution config name wins and
// metadata.name / connection.context are not consulted) and the
// kubeconfig-current-context fallback via WithClusterNameFallback.
func resolveClusterName(
	distCfg *clusterprovisioner.DistributionConfig,
	kubeconfigPath string,
) string {
	var talosCfg any
	if distCfg != nil && distCfg.Talos != nil {
		talosCfg = distCfg.Talos
	}

	// Errors cannot occur on this option path (fallback always provided), but
	// the resolver returns one in its signature; treat any as "no name".
	name, err := lifecycle.ResolveClusterName(
		nil,
		talosCfg,
		lifecycle.WithDistConfigPriority(),
		// Omni kubeconfig uses the cluster name as the context name.
		lifecycle.WithClusterNameFallback(func() string {
			return clusterNameFromKubeconfig(kubeconfigPath)
		}),
	)
	if err != nil {
		return ""
	}

	return name
}

// clusterNameFromKubeconfig extracts the cluster name from the kubeconfig file.
// Only returns a cluster name when the current context follows the Talos "admin@<name>"
// convention. Returns empty for arbitrary/renamed context names since those cannot
// reliably map to Omni cluster names.
func clusterNameFromKubeconfig(kubeconfigPath string) string {
	cfg, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		return ""
	}

	if after, ok := strings.CutPrefix(cfg.CurrentContext, "admin@"); ok {
		return after
	}

	return ""
}

// refreshKubeconfig creates an Omni client, fetches a fresh kubeconfig and saves it.
func refreshKubeconfig(
	ctx context.Context,
	omniOpts v1alpha1.OptionsOmni,
	clusterName string,
	desiredContext string,
	kubeconfigPath string,
) error {
	prov, err := omniprovider.NewProviderFromOptions(omniOpts)
	if err != nil {
		return fmt.Errorf("create Omni provider: %w", err)
	}

	defer func() {
		if c := prov.Client(); c != nil {
			_ = c.Close()
		}
	}()

	data, err := prov.GetKubeconfig(ctx, clusterName, omniprovider.DefaultKubeconfigTTL)
	if err != nil {
		return fmt.Errorf("fetch kubeconfig: %w", err)
	}

	return saveRefreshedKubeconfig(data, desiredContext, kubeconfigPath)
}

// saveRefreshedKubeconfig renames the context that Omni generated to desiredContext, so that it matches
// spec.cluster.connection.context, and merges it into the kubeconfig. The other clusters in the file
// stay, and so does the cluster the user selected.
func saveRefreshedKubeconfig(data []byte, desiredContext, kubeconfigPath string) error {
	if desiredContext != "" {
		renamed, err := k8s.RenameKubeconfigContext(data, desiredContext)
		if err != nil {
			return fmt.Errorf("rename kubeconfig context: %w", err)
		}

		data = renamed
	}

	err := k8s.MergeRefreshedKubeconfig(kubeconfigPath, data)
	if err != nil {
		return fmt.Errorf("merge kubeconfig: %w", err)
	}

	return nil
}

// IsKubeconfigStale performs a lightweight API server health check to detect
// kubeconfigs with valid (non-expired) tokens that are rejected by the server.
// This happens when a cluster is recreated with the same name — the old token
// is structurally valid but the new cluster does not accept it.
//
// Returns true when:
//   - The kubeconfig cannot be loaded or the configured context is missing
//     (subsequent K8s operations would fail anyway, so a refresh is warranted)
//   - The API server explicitly rejects the credentials (HTTP 401/403)
//
// Returns false when:
//   - The API server responds successfully (credentials are valid)
//   - A non-auth error occurs (connection refused, timeout, TLS errors) —
//     the cluster is simply unreachable, not necessarily using stale credentials
func IsKubeconfigStale(kubeconfigPath, kubeconfigContext string) bool {
	restConfig, err := k8s.BuildRESTConfig(kubeconfigPath, kubeconfigContext)
	if err != nil {
		// The kubeconfig cannot be loaded or the configured context is
		// missing. A refresh is warranted since downstream operations
		// using this kubeconfig would fail.
		return true
	}

	restConfig.Timeout = staleCheckTimeout

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		// The REST config is unusable (e.g., missing cert/key files,
		// invalid host). A refresh is warranted since downstream
		// operations would fail with the same config.
		return true
	}

	_, err = clientset.Discovery().ServerVersion()
	if err == nil {
		return false
	}

	return apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err)
}

// IsAPIServerUnreachable reports whether the server the kubeconfig names cannot be connected
// to in several attempts. An answer of any kind, a rejected credential or certificate
// included, means that it is reachable. So does a kubeconfig that cannot be loaded: that is
// for IsKubeconfigStale to report.
func IsAPIServerUnreachable(
	ctx context.Context,
	kubeconfigPath, kubeconfigContext string,
) bool {
	return IsAPIServerUnreachableWithInterval(
		ctx,
		kubeconfigPath,
		kubeconfigContext,
		unreachableCheckPause,
	)
}

// IsAPIServerUnreachableWithInterval probes the same endpoint with a caller-supplied
// pause between attempts. A zero interval still performs every connection attempt.
func IsAPIServerUnreachableWithInterval(
	ctx context.Context,
	kubeconfigPath, kubeconfigContext string,
	interval time.Duration,
) bool {
	restConfig, err := k8s.BuildRESTConfig(kubeconfigPath, kubeconfigContext)
	if err != nil {
		return false
	}

	restConfig.Timeout = staleCheckTimeout

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return false
	}

	for attempt := 1; ; attempt++ {
		_, err = clientset.Discovery().ServerVersion()
		if !isConnectionFailure(err) {
			return false
		}

		if attempt == unreachableCheckAttempts {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

// isConnectionFailure reports whether err means that no server answered.
func isConnectionFailure(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}

	var netErr net.Error

	return errors.As(err, &netErr) && netErr.Timeout()
}

// IsTokenExpired checks whether the bearer token in the kubeconfig's specified
// context has expired (or will expire within the expiryBuffer).
//
// When kubeconfigContext is non-empty, the token for that context is checked.
// When empty, the kubeconfig's CurrentContext is used.
//
// Returns false (not expired) when the kubeconfig cannot be parsed, has no
// token, or the token is not a JWT — erring on the side of not refreshing
// unnecessarily.
func IsTokenExpired(kubeconfigPath, kubeconfigContext string) bool {
	cfg, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		return false
	}

	contextName := kubeconfigContext
	if contextName == "" {
		contextName = cfg.CurrentContext
	}

	currentCtx, contextExists := cfg.Contexts[contextName]
	if !contextExists {
		return false
	}

	authInfo, authExists := cfg.AuthInfos[currentCtx.AuthInfo]
	if !authExists || authInfo.Token == "" {
		return false
	}

	expiry, err := jwtExpiry(authInfo.Token)
	if err != nil {
		return false
	}

	return time.Now().After(expiry.Add(-expiryBuffer))
}

// jwtExpiry extracts the "exp" claim from a JWT token without verifying the
// signature. This is safe because we only need the expiry time for a
// locally-stored kubeconfig — the token's authenticity is verified by the
// API server, not by this function.
func jwtExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != jwtParts {
		return time.Time{}, errNotJWT
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("decode JWT payload: %w", err)
	}

	var claims struct {
		Exp int64 `json:"exp"`
	}

	unmarshalErr := json.Unmarshal(payload, &claims)
	if unmarshalErr != nil {
		return time.Time{}, fmt.Errorf("unmarshal JWT claims: %w", unmarshalErr)
	}

	if claims.Exp == 0 {
		return time.Time{}, errNoExpClaim
	}

	return time.Unix(claims.Exp, 0), nil
}
