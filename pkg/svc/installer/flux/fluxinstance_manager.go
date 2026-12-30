package fluxinstaller

import (
	"context"
	"fmt"
	"net"
	"path"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	fluxclient "github.com/devantler-tech/ksail/v7/pkg/client/flux"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector/gitops"
	registry "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultSourceDirectory   = "k8s"
	fluxIntervalFallback     = time.Minute
	fluxDistributionVersion  = "2.x"
	fluxDistributionRegistry = "ghcr.io/fluxcd"
)

// instanceManager handles FluxInstance lifecycle operations.
type instanceManager struct {
	restConfig *rest.Config
	apiWaiter  *apiWaiter
}

// newFluxInstanceManager creates a new FluxInstance manager.
func newFluxInstanceManager(
	restConfig *rest.Config,
	timeout, interval time.Duration,
) *instanceManager {
	return &instanceManager{
		restConfig: restConfig,
		apiWaiter:  newAPIWaiter(restConfig, timeout, interval),
	}
}

// setup waits for the FluxInstance CRD, creates the client, and upserts the FluxInstance.
// registryHostOverride replaces the default Docker container name in the OCI URL
// when non-empty. Pass empty string to use the default container name.
func (m *instanceManager) setup(
	ctx context.Context,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	registryHostOverride string,
) error {
	// Wait for FluxInstance API to be fully ready
	err := m.apiWaiter.waitForAPIReady(ctx, fluxInstanceGroupVersion, fluxInstanceCRDName)
	if err != nil {
		return err
	}

	// Brief stabilization delay to allow the API server to fully propagate the CRD
	// across all its endpoints. This addresses race conditions observed in slower
	// CI environments (e.g., Talos on GitHub Actions) where discovery reports the
	// API as ready slightly before Create operations can succeed.
	select {
	case <-ctx.Done():
		return fmt.Errorf(
			"context cancelled during FluxInstance API stabilization: %w",
			ctx.Err(),
		)
	case <-time.After(apiStabilizationDelay):
	}

	fluxInstance, err := buildInstance(clusterCfg, clusterName, registryHostOverride)
	if err != nil {
		return err
	}

	// Align the seeded distribution with ksail.yaml config and any repo-declared
	// FluxInstance so the bootstrap seed matches the GitOps steady-state owner
	// (prevents version flapping). The computed sync block is left untouched.
	err = applyDistributionOverride(fluxInstance, clusterCfg)
	if err != nil {
		return err
	}

	// Create a client factory that creates a fresh client on each retry.
	// This is necessary because the dynamic REST mapper caches discovery results,
	// and if the initial discovery happens before the API server fully propagates
	// the CRD, subsequent requests will fail until the cache expires.
	clientFactory := func() (client.Client, error) {
		return newFluxResourcesClient(m.restConfig)
	}

	return m.upsertWithRetry(ctx, clientFactory, fluxInstance)
}

// waitForReady waits for the FluxInstance to report a Ready condition.
// The FluxInstance controller sets this condition when Flux controllers are installed
// and the sync source (OCIRepository) is ready. It also waits for the manifests of the cluster, so the
// wait ends early, with the answer of Flux, when Flux keeps refusing them.
func (m *instanceManager) waitForReady(ctx context.Context) error {
	waitCtx, stop := context.WithCancel(ctx)
	defer stop()

	refusal := &syncRefusal{}

	return pollUntilReady(
		waitCtx,
		m.apiWaiter.timeout,
		m.apiWaiter.interval,
		"FluxInstance to be ready",
		func() (bool, error) {
			// Create a fresh client on each retry to avoid caching issues
			fluxClient, err := newFluxResourcesClient(m.restConfig)
			if err != nil {
				// Client creation errors are transient during CRD initialization.
				// Don't return error, just keep polling.
				//nolint:nilerr // Transient error - continue polling
				return false, nil
			}

			instance := &FluxInstance{}
			key := client.ObjectKey{
				Name:      fluxInstanceDefaultName,
				Namespace: fluxclient.DefaultNamespace,
			}

			err = fluxClient.Get(ctx, key, instance)
			if err != nil {
				// All Get errors are transient (NotFound, API not ready, etc)
				// Don't return error, just keep polling.
				//nolint:nilerr // Transient error - continue polling
				return false, nil
			}

			// Check for Ready condition
			for _, condition := range instance.Status.Conditions {
				if condition.Type == "Ready" {
					if condition.Status == metav1.ConditionTrue {
						return true, nil
					}
					// Ready=False or Unknown - continue polling
				}
			}

			// Not ready yet. Keep waiting, unless Flux has refused the manifests for some time.
			if refusal.observe(readSyncRefusal(waitCtx, m.restConfig), time.Now()) {
				stop()
			}

			return false, refusal.err()
		},
	)
}

// upsertWithRetry creates or updates a FluxInstance with retry logic
// to handle transient API errors during CRD initialization.
func (m *instanceManager) upsertWithRetry(
	ctx context.Context,
	clientFactory func() (client.Client, error),
	desired *FluxInstance,
) error {
	waitCtx, cancel := context.WithTimeout(ctx, m.apiWaiter.timeout)
	defer cancel()

	ticker := time.NewTicker(m.apiWaiter.interval)
	defer ticker.Stop()

	key := client.ObjectKeyFromObject(desired)

	var lastErr error

	for {
		fluxClient, clientErr := clientFactory()
		if clientErr != nil {
			lastErr = clientErr

			select {
			case <-waitCtx.Done():
				return fmt.Errorf(
					"timed out creating client for FluxInstance %s/%s: %w",
					key.Namespace, key.Name, lastErr,
				)
			case <-ticker.C:
				continue
			}
		}

		err := m.tryUpsert(waitCtx, fluxClient, key, desired)
		if err == nil {
			return nil
		}

		if !isTransientAPIError(err) {
			return err
		}

		lastErr = err

		select {
		case <-waitCtx.Done():
			return fmt.Errorf(
				"timed out upserting FluxInstance %s/%s: %w",
				key.Namespace, key.Name, lastErr,
			)
		case <-ticker.C:
			// Retry with a fresh client
		}
	}
}

// tryUpsert attempts to create or update a FluxInstance once.
func (m *instanceManager) tryUpsert(
	ctx context.Context,
	fluxClient client.Client,
	key client.ObjectKey,
	desired *FluxInstance,
) error {
	// Read the live object unstructured. KSail's FluxInstance type models only part of the
	// flux-operator spec, so a typed read would drop the rest (components, cluster, sharding,
	// storage, ...) and the update would write them away on every run.
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(fluxInstanceGroupVersion.WithKind(fluxInstanceKind))

	err := fluxClient.Get(ctx, key, existing)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.createAndVerify(ctx, fluxClient, key, desired)
		}

		return fmt.Errorf("failed to get FluxInstance %s/%s: %w", key.Namespace, key.Name, err)
	}

	err = replaceModelledSpec(existing, &desired.Spec)
	if err != nil {
		return fmt.Errorf("merge FluxInstance %s/%s spec: %w", key.Namespace, key.Name, err)
	}

	err = fluxClient.Update(ctx, existing)
	if err != nil {
		return fmt.Errorf("failed to update FluxInstance %s/%s: %w", key.Namespace, key.Name, err)
	}

	return nil
}

// replaceModelledSpec writes KSail's desired value for every spec field InstanceSpec models into
// the live object and leaves every other spec field as it was. KSail owns exactly what it models,
// one level down as well: see mergeModelledField for spec.distribution and spec.sync, and
// mergeKustomize for the patch list KSail shares with the consumer.
func replaceModelledSpec(existing *unstructured.Unstructured, desired *InstanceSpec) error {
	desiredSpec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return fmt.Errorf("convert desired spec: %w", err)
	}

	spec, _, err := unstructured.NestedMap(existing.Object, "spec")
	if err != nil {
		return fmt.Errorf("read live spec: %w", err)
	}

	if spec == nil {
		spec = map[string]any{}
	}

	for field := range reflect.TypeFor[InstanceSpec]().Fields() {
		key := jsonFieldName(field)
		if key == "" {
			continue
		}

		value, set := desiredSpec[key]
		if key == kustomizeSpecKey {
			mergeKustomize(spec, value)

			continue
		}

		mergeModelledField(spec, key, field.Type, value, set)
	}

	err = unstructured.SetNestedMap(existing.Object, spec, "spec")
	if err != nil {
		return fmt.Errorf("write merged spec: %w", err)
	}

	return nil
}

// modelledInstanceSpecKeys returns the JSON names of the spec fields InstanceSpec models. It is
// derived from the type so a newly modelled field is owned by KSail without a second edit.
func modelledInstanceSpecKeys() []string {
	return modelledJSONKeys(reflect.TypeFor[InstanceSpec]())
}

// createAndVerify creates a FluxInstance and verifies it was persisted.
func (m *instanceManager) createAndVerify(
	ctx context.Context,
	fluxClient client.Client,
	key client.ObjectKey,
	desired *FluxInstance,
) error {
	createErr := fluxClient.Create(ctx, desired)
	if createErr != nil {
		return fmt.Errorf("create FluxInstance %s/%s: %w", key.Namespace, key.Name, createErr)
	}

	// Verify the FluxInstance was actually created by reading it back.
	existing := &FluxInstance{}

	verifyErr := fluxClient.Get(ctx, key, existing)
	if verifyErr != nil {
		return fmt.Errorf(
			"FluxInstance %s/%s was not persisted after create (verification failed): %w",
			key.Namespace, key.Name, verifyErr,
		)
	}

	return nil
}

// buildInstance constructs a FluxInstance resource from cluster configuration.
// registryHostOverride replaces the default Docker container name when non-empty.
// This is needed for VCluster where pods cannot resolve Docker container names.
func buildInstance(
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	registryHostOverride string,
) (*FluxInstance, error) {
	localRegistry := clusterCfg.Spec.Cluster.LocalRegistry

	var repoURL, pullSecret, registryTag string

	if localRegistry.IsExternal() {
		repoURL, pullSecret, registryTag = buildExternalRegistryURL(localRegistry)
	} else {
		repoURL = buildLocalRegistryURL(
			localRegistry, clusterCfg, clusterName, registryHostOverride,
		)
	}

	// Resolve tag: workload tag > registry-embedded tag > default.
	tag := clusterCfg.Spec.Workload.Tag
	if tag == "" && registryTag != "" {
		tag = registryTag
	}

	if tag == "" {
		tag = registry.DefaultLocalArtifactTag
	}

	intervalPtr := &metav1.Duration{Duration: fluxIntervalFallback}

	syncKustomize, err := buildSyncKustomize(clusterCfg)
	if err != nil {
		return nil, err
	}

	return &FluxInstance{
		APIVersion: fluxInstanceGroupVersion.String(),
		Kind:       fluxInstanceKind,
		Name:       fluxInstanceDefaultName,
		Namespace:  fluxclient.DefaultNamespace,
		Spec: InstanceSpec{
			Distribution: Distribution{
				Version:  fluxDistributionVersion,
				Registry: fluxDistributionRegistry,
				Artifact: distributionArtifact(),
			},
			Kustomize: syncKustomize,
			Sync: &Sync{
				Kind:       fluxOCIRepositoryKind,
				URL:        repoURL,
				Ref:        tag,
				Path:       normalizeFluxPath(clusterCfg.Spec.Workload.KustomizationFile),
				Provider:   "generic",
				Interval:   intervalPtr,
				PullSecret: pullSecret,
			},
		},
	}, nil
}

// applyDistributionOverride aligns the FluxInstance's spec.distribution with the
// configured and repo-declared versions, following the precedence:
// repo-declared FluxInstance > spec.workload.flux.distributionVersion > default.
// Only spec.distribution is modified; the computed sync block is preserved.
func applyDistributionOverride(instance *FluxInstance, clusterCfg *v1alpha1.Cluster) error {
	// Config seed (spec.workload.flux.distributionVersion) overrides the default.
	configVersion := strings.TrimSpace(clusterCfg.Spec.Workload.Flux.DistributionVersion)
	if configVersion != "" {
		instance.Spec.Distribution.Version = configVersion
	}

	// A repo-declared FluxInstance is the steady-state owner; its distribution
	// block takes precedence over both the config seed and the default, so the
	// bootstrap seed matches what Flux will reconcile (no version flap).
	repoDist, err := repoFluxDistribution(clusterCfg)
	if err != nil {
		return err
	}

	if repoDist.Version != "" {
		instance.Spec.Distribution.Version = repoDist.Version
	}

	if repoDist.Registry != "" {
		instance.Spec.Distribution.Registry = repoDist.Registry
	}

	if repoDist.Artifact != "" {
		instance.Spec.Distribution.Artifact = repoDist.Artifact
	}

	return nil
}

// repoFluxDistribution resolves the distribution block of a repo-declared
// FluxInstance in the cluster's source directory. Returns a zero-value
// FluxDistribution when none is declared or the source directory is absent.
func repoFluxDistribution(clusterCfg *v1alpha1.Cluster) (gitops.FluxDistribution, error) {
	sourceDir := strings.TrimSpace(clusterCfg.Spec.Workload.SourceDirectory)
	if sourceDir == "" {
		sourceDir = v1alpha1.DefaultSourceDirectory
	}

	// Canonicalize for symlink safety. If the path cannot be resolved, skip repo
	// detection (no override) rather than walking a non-canonical path — falling
	// back to the raw path would reintroduce the symlink-escape risk this guards
	// against.
	canonical, err := fsutil.EvalCanonicalPath(sourceDir)
	if err != nil {
		return gitops.FluxDistribution{}, nil //nolint:nilerr // unresolved path => skip detection
	}

	dist, err := gitops.NewCRDetector(canonical).FindFluxInstanceDistribution()
	if err != nil {
		return gitops.FluxDistribution{}, fmt.Errorf("detect repo FluxInstance: %w", err)
	}

	return dist, nil
}

// buildExternalRegistryURL builds the OCI URL for an external registry.
// Returns the URL, pull secret name, and optional tag override.
func buildExternalRegistryURL(localRegistry v1alpha1.LocalRegistry) (string, string, string) {
	parsed := localRegistry.Parse()
	repoURL := fmt.Sprintf(
		"oci://%s/%s",
		v1alpha1.RegistryHTTPSHost(parsed.Host, parsed.Port),
		parsed.Path,
	)

	var pullSecret string
	if localRegistry.HasCredentials() {
		pullSecret = ExternalRegistrySecretName
	}

	return repoURL, pullSecret, parsed.Tag
}

// buildLocalRegistryURL builds the OCI URL for a local registry.
// registryHostOverride replaces the default Docker container name when non-empty.
// This is needed for VCluster where pods use CoreDNS which cannot resolve
// Docker container names.
func buildLocalRegistryURL(
	localRegistry v1alpha1.LocalRegistry,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	registryHostOverride string,
) string {
	sourceDir := strings.TrimSpace(clusterCfg.Spec.Workload.SourceDirectory)
	if sourceDir == "" {
		sourceDir = defaultSourceDirectory
	}

	projectName := registry.SanitizeRepoName(sourceDir)
	repoHost := registry.BuildLocalRegistryName(clusterName)
	repoPort := dockerclient.DefaultRegistryPort

	// Use the IP override for distributions where CoreDNS cannot resolve
	// Docker container names (e.g., VCluster).
	if override := strings.TrimSpace(registryHostOverride); override != "" {
		repoHost = override
	}

	if !localRegistry.Enabled() {
		hostPort := localRegistry.ResolvedPort()
		repoHost = registry.DefaultEndpointHost
		repoPort = int(hostPort)
	}

	return fmt.Sprintf(
		"oci://%s/%s",
		net.JoinHostPort(repoHost, strconv.Itoa(repoPort)),
		projectName,
	)
}

func normalizeFluxPath(kustomizationFile string) string {
	// Normalize all separators to forward slash first: Flux paths are always slash-based
	// and filepath functions are OS-dependent, so we validate using slash semantics.
	trimmed := strings.TrimSpace(strings.ReplaceAll(kustomizationFile, `\`, "/"))

	if isFluxPathRoot(trimmed) {
		return "./"
	}

	normalized := path.Clean(trimmed)

	if isFluxPathRoot(normalized) || isInvalidFluxPath(normalized) {
		return "./"
	}

	if !strings.HasPrefix(normalized, "./") {
		normalized = "./" + normalized
	}

	return normalized
}

// isFluxPathRoot reports whether p represents the artifact root ("./" semantics).
func isFluxPathRoot(p string) bool {
	return p == "" || p == "." || p == "./"
}

// isWindowsDriveLetter reports whether slashPath begins with a Windows drive-letter prefix
// (a letter A-Z or a-z followed by ':' and then '/' or end of string).
// slashPath must already be slash-normalized before calling this function.
func isWindowsDriveLetter(slashPath string) bool {
	if len(slashPath) < 2 { //nolint:mnd // minimum length for drive letter "X:"
		return false
	}

	first := slashPath[0]

	return ((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z')) &&
		slashPath[1] == ':' &&
		(len(slashPath) == 2 || slashPath[2] == '/')
}

// isInvalidFluxPath reports whether slashPath should be rejected and coerced to root.
// slashPath must already be slash-normalized before calling this function.
func isInvalidFluxPath(slashPath string) bool {
	return isWindowsDriveLetter(slashPath) ||
		path.IsAbs(slashPath) ||
		slashPath == ".." ||
		strings.HasPrefix(slashPath, "../")
}

// newFluxResourcesClient creates a client for FluxInstance and OCIRepository resources.
//
//nolint:gochecknoglobals // Allows mocking for tests
var newFluxResourcesClient = func(restConfig *rest.Config) (client.Client, error) {
	scheme := runtime.NewScheme()

	err := addFluxInstanceToScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add flux instance scheme: %w", err)
	}

	err = sourcev1.AddToScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add flux source scheme: %w", err)
	}

	return newDynamicClient(restConfig, scheme)
}
