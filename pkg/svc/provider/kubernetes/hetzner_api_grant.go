package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var (
	// ErrInvalidHetznerHost identifies an ambiguous host identity that prevents safe grant management.
	ErrInvalidHetznerHost = errors.New("invalid Hetzner host identity")
	// ErrHetznerGrantCredentials means the host nodes are Hetzner servers but no Hetzner
	// credential is available to read their firewall, so deletion stops instead of possibly
	// leaving a nested API port open.
	ErrHetznerGrantCredentials = errors.New(
		"hetzner credential required to revoke nested API grant",
	)
	errOrphanedNestedAPINamespacePresent = errors.New("the nested namespace still exists")
	errOrphanedNestedAPIHostUnverified   = errors.New("the Hetzner host could not be verified")
)

// WithHetznerAPIFirewall enables source-restricted grants for owned Hetzner host nodes.
// Configure it before sharing the provider. Nil grants nothing and leaves exposure unchanged on
// hosts without Hetzner nodes. On a Hetzner host the firewall cannot be read without it, so a
// tier that would release a granted NodePort (Gateway, LoadBalancer) fails and exposure falls
// back to NodePort, and deletion stops (ErrHetznerGrantCredentials) when a grant
// cannot be ruled out with the caller's permissions.
func (p *Provider) WithHetznerAPIFirewall(client *hcloud.Client) *Provider {
	p.hetznerClient = client

	return p
}

// WithHetznerAPIFirewallFromEnvironment uses the same optional credential as cloud discovery.
// No token means no cloud reads or mutations, preserving other Kubernetes hosts' behavior.
func (p *Provider) WithHetznerAPIFirewallFromEnvironment() *Provider {
	token := (credentials.EnvResolver{}).Value(credentials.HetznerToken)
	if token != "" {
		p.hetznerClient = hcloud.NewClient(hcloud.WithToken(token))
	}

	return p
}

// priorNestedAPIGrant reports whether the owned host firewall already admits the nested
// cluster in namespace. The firewall is the only record of a grant, so a resolution reads it
// before any tier runs and compensation never removes a grant that predates the attempt.
func (p *Provider) priorNestedAPIGrant(ctx context.Context, namespace string) (bool, error) {
	if p == nil || p.hetznerClient == nil {
		return false, nil
	}

	host, err := p.ownedHetznerHost(ctx, readGrant)
	if apierrors.IsForbidden(err) {
		return false, nil
	}

	if err != nil || host == "" {
		return false, err
	}

	granted, err := hetzner.NewProvider(p.hetznerClient).HasNestedAPIGrant(ctx, host, namespace)
	if err != nil {
		return false, fmt.Errorf("read nested API grant: %w", err)
	}

	return granted, nil
}

// A credential that cannot see every host server must never authorize a firewall change.
// Exposure without a held port can still use the host's ordinary Kubernetes networking.
func (p *Provider) readPriorExposureGrant(ctx context.Context, spec *APIExposureSpec) error {
	scope := p.currentNestedAPIScope(ctx, spec.Namespace)
	if scope != nil && scope.hostReadUncertain {
		spec.skipHetznerFirewall = true

		return nil
	}

	prior, err := p.priorNestedAPIGrant(ctx, spec.Namespace)
	if errors.Is(err, errHetznerHostServersUnavailable) {
		service, readErr := p.nestedAPIService(ctx, spec.Namespace)
		if apierrors.IsNotFound(readErr) || serviceShowsNoNestedAPIPortHold(service) {
			spec.skipHetznerFirewall = true

			_, _ = fmt.Fprintf(
				os.Stderr,
				"warning: the Hetzner host firewall is left unchanged and may block the nested API: %v\n",
				err,
			)

			return nil
		}

		return errors.Join(err, readErr)
	}

	spec.priorGrant = prior

	return err
}

type nestedAPIPortRestore struct {
	host       string
	serviceUID types.UID
	port       int32
}

// Remember the held port immediately before the Gateway retires its grant.
func (p *Provider) rememberNestedAPIPort(
	ctx context.Context, spec APIExposureSpec,
) (nestedAPIPortRestore, error) {
	if !spec.priorGrant {
		return nestedAPIPortRestore{}, nil
	}

	service, err := p.nestedAPIService(ctx, spec.Namespace)
	if apierrors.IsNotFound(err) {
		return nestedAPIPortRestore{}, nil
	}

	if err != nil {
		return nestedAPIPortRestore{}, err
	}

	port := restorableNestedAPIPort(service)
	if port == 0 || !hasNestedAPIPortHold(service) {
		return nestedAPIPortRestore{}, nil
	}

	host, err := p.ownedHetznerHost(ctx, readGrant)
	if err != nil || host == "" {
		return nestedAPIPortRestore{}, err
	}

	cloud := hetzner.NewProvider(p.hetznerClient)

	granted, err := cloud.HasNestedAPIGrantForPort(ctx, host, spec.Namespace, int(port))
	if err != nil {
		return nestedAPIPortRestore{}, fmt.Errorf("verify previous nested API port: %w", err)
	}

	if !granted {
		return nestedAPIPortRestore{}, nil
	}

	return nestedAPIPortRestore{host: host, serviceUID: service.UID, port: port}, nil
}

func restorableNestedAPIPort(service *corev1.Service) int32 {
	if service.UID == "" || service.Labels[LabelManagedBy] != LabelManagedByValue ||
		!service.DeletionTimestamp.IsZero() {
		return 0
	}

	if service.Spec.Type != corev1.ServiceTypeNodePort &&
		service.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return 0
	}

	return serviceAPINodePort(service)
}

// Restore only if the same managed Service still reserves its previous port. The lifecycle
// lease remains held during compensation even if the request context has been canceled.
func (p *Provider) restoreNestedAPIPort(
	ctx context.Context, namespace string, prior nestedAPIPortRestore,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	service, err := p.nestedAPIService(ctx, namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	if service.UID != prior.serviceUID || restorableNestedAPIPort(service) != prior.port {
		return nil
	}

	host, err := p.ownedHetznerHost(ctx, addGrant)
	if err != nil || host != prior.host {
		return err
	}

	cloud := hetzner.NewProvider(p.hetznerClient)

	granted, err := cloud.HasNestedAPIGrant(ctx, host, namespace)
	if err != nil {
		return fmt.Errorf("verify nested API grant before restoring it: %w", err)
	}

	if granted {
		return nil
	}

	return p.grantOwnedNestedAPIPort(ctx, host, service, true, &ExposureResult{Port: prior.port})
}

// grantNestedAPI admits the NodePort of the nested cluster in namespace on its owned Hetzner
// host. The grant is keyed by namespace, which is unique on the host. Compensation removes
// it only when this attempt created it and the firewall held no grant for the namespace
// before the resolution started (prior), so a failed duplicate create keeps a running
// cluster's grant.
func (p *Provider) grantNestedAPI(
	ctx context.Context,
	prior bool,
	service *corev1.Service,
	result *ExposureResult,
) error {
	host, err := p.ownedHetznerHost(ctx, addGrant)
	if apierrors.IsForbidden(err) {
		return nil
	}

	if err != nil {
		return err
	}

	if host == "" {
		scope := p.currentNestedAPIScope(ctx, service.Namespace)
		if scope != nil && scope.leased {
			reason := "KSail does not manage every host server and its firewall"
			if p.hetznerClient == nil {
				reason = v1alpha1.DefaultHetznerTokenEnvVar + " is not set"
			}

			_, _ = fmt.Fprintf(
				os.Stderr,
				"note: the nested API port is not opened in a Hetzner firewall, because %s\n",
				reason,
			)
		}

		return nil
	}

	return p.grantOwnedNestedAPIPort(ctx, host, service, prior, result)
}

func (p *Provider) grantOwnedNestedAPIPort(
	ctx context.Context, host string, service *corev1.Service, prior bool, result *ExposureResult,
) error {
	namespace := service.Namespace

	scope := p.currentNestedAPIScope(ctx, namespace)
	if scope == nil || !scope.leased {
		return errNestedAPILifecycleScope
	}

	err := p.setNestedAPIPortHold(ctx, service, true)
	if err != nil {
		return err
	}

	cloud := hetzner.NewProvider(p.hetznerClient)

	created, err := cloud.GrantNestedAPIPort(ctx, host, namespace, int(result.Port))
	if created && !prior {
		result.cleanupGrant = func(ctx context.Context) error {
			if p.currentNestedAPIScope(ctx, namespace) != scope {
				return errNestedAPILifecycleScope
			}

			return p.revokeHeldNestedAPIPort(ctx, cloud, host, namespace, service.UID)
		}
	}

	if err != nil {
		// A failed action wait can follow an applied rule. Retain both failures if
		// compensating cleanup cannot establish removal.
		err = errors.Join(
			err,
			p.clearUnusedNestedAPIPortHold(ctx, cloud, host, service, prior, err),
		)
		err = result.CleanupOnFailure(ctx, err)

		return fmt.Errorf("grant nested API access: %w", err)
	}

	return nil
}

func (p *Provider) clearUnusedNestedAPIPortHold(
	ctx context.Context,
	cloud *hetzner.Provider,
	host string,
	service *corev1.Service,
	prior bool,
	grantErr error,
) error {
	if prior || hasNestedAPIPortHold(service) ||
		!errors.Is(grantErr, hetzner.ErrNestedAPIGrantNotAttempted) {
		return nil
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	granted, err := cloud.HasNestedAPIGrant(checkCtx, host, service.Namespace)
	if err != nil {
		return fmt.Errorf("verify unapplied nested API grant: %w", err)
	}

	if granted {
		return errUnverifiedNestedAPIPort
	}

	return p.clearNestedAPIPortHold(checkCtx, service.Namespace, service.UID)
}

// RevokeNestedAPIGrant removes the grant of the nested cluster in namespace. It discovers
// the host independently of the namespace, so deletion can retry after a failed create or
// after namespace removal. Firewall verification requires a Hetzner credential.
// Namespace-only clients can proceed when the managed Service shows no port reservation.
func (p *Provider) RevokeNestedAPIGrant(ctx context.Context, namespace string) error {
	return p.RevokeNestedAPIGrantForNamespaceDeletion(ctx, namespace, "")
}

// RecoverOrphanedNestedAPIGrant removes only the owned Hetzner firewall grant
// for a namespace confirmed absent while the lifecycle Lease is held.
func (p *Provider) RecoverOrphanedNestedAPIGrant(ctx context.Context, namespace string) error {
	if p.hetznerClient == nil {
		return ErrHetznerGrantCredentials
	}

	return p.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		scope := p.currentNestedAPIScope(ctx, namespace)
		if scope == nil || !scope.leased {
			return errOrphanedNestedAPIHostUnverified
		}

		_, err := p.client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return p.revokeVerifiedOrphanedNestedAPIGrant(ctx, namespace)
		case err != nil:
			return fmt.Errorf("verify orphaned nested API namespace: %w", err)
		default:
			return fmt.Errorf("%s: %w", namespace, errOrphanedNestedAPINamespacePresent)
		}
	})
}

func (p *Provider) revokeVerifiedOrphanedNestedAPIGrant(
	ctx context.Context,
	namespace string,
) error {
	host, err := p.ownedHetznerHost(ctx, removeGrant)
	if err != nil {
		return err
	}

	if host == "" {
		return errOrphanedNestedAPIHostUnverified
	}

	cloud := hetzner.NewProvider(p.hetznerClient)

	return revokeNestedAPIPort(ctx, cloud, host, namespace)
}

// RevokeNestedAPIGrantForNamespaceDeletion lets a caller that cannot read host
// nodes continue when the live KSail-owned namespace contains no API Service.
// For a missing namespace or a held Service, firewall verification still applies.
func (p *Provider) RevokeNestedAPIGrantForNamespaceDeletion(
	ctx context.Context,
	namespace, clusterName string,
) error {
	if p == nil {
		return nil
	}

	return p.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.revokeNestedAPIGrant(ctx, namespace, clusterName)
	})
}

func (p *Provider) revokeNestedAPIGrant(ctx context.Context, namespace, clusterName string) error {
	service, err := p.nestedAPIService(ctx, namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	if p.hetznerClient == nil {
		err = p.checkNestedAPIPortWithoutCredential(ctx, namespace, service)
	} else {
		err = p.revokeNestedAPIPortWithCredential(ctx, namespace, service)
	}

	scope := p.currentNestedAPIScope(ctx, namespace)
	if !apierrors.IsForbidden(err) || service != nil || clusterName == "" ||
		scope == nil || scope.leased {
		return err
	}

	owned, verifyErr := p.liveNamespaceOwnsNestedAPI(ctx, namespace, clusterName)
	if !owned {
		return errors.Join(err, verifyErr)
	}

	_, _ = fmt.Fprintf(
		os.Stderr,
		"warning: deleting the owned namespace %s without a host firewall inspection; its API Service is absent\n",
		namespace,
	)

	return nil
}

func (p *Provider) liveNamespaceOwnsNestedAPI(
	ctx context.Context, namespace, clusterName string,
) (bool, error) {
	active, err := p.client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("verify live namespace before restricted API cleanup: %w", err)
	}

	return active.UID != "" && active.Labels[LabelManagedBy] == LabelManagedByValue &&
		active.Labels[LabelClusterName] == clusterName, nil
}

func (p *Provider) checkNestedAPIPortWithoutCredential(
	ctx context.Context, namespace string, service *corev1.Service,
) error {
	if serviceShowsNoNestedAPIPortHold(service) {
		return nil
	}

	if hasNestedAPIPortHold(service) {
		return fmt.Errorf(
			"%w: set %s and retry",
			ErrHetznerGrantCredentials,
			v1alpha1.DefaultHetznerTokenEnvVar,
		)
	}

	return p.requireNoHetznerHost(ctx, namespace)
}

func (p *Provider) revokeNestedAPIPortWithCredential(
	ctx context.Context, namespace string, service *corev1.Service,
) error {
	host, err := p.ownedHetznerHost(ctx, removeGrant)
	// The port is held before the firewall changes, so a Service without a hold has no grant.
	if (apierrors.IsForbidden(err) || errors.Is(err, errHetznerHostServersUnavailable)) &&
		serviceShowsNoNestedAPIPortHold(service) {
		return nil
	}

	if err != nil {
		return err
	}

	held := hasNestedAPIPortHold(service)
	if host == "" {
		if held {
			return errUnverifiedNestedAPIPort
		}

		return nil
	}

	scope := p.currentNestedAPIScope(ctx, namespace)
	if scope == nil || !scope.leased {
		return errNestedAPILifecycleScope
	}

	cloud := hetzner.NewProvider(p.hetznerClient)
	if held {
		return p.revokeHeldNestedAPIPort(ctx, cloud, host, namespace, service.UID)
	}

	return revokeLeftoverNestedAPIPort(ctx, cloud, host, namespace)
}

// revokeLeftoverNestedAPIPort removes a rule whose port is no longer held. Older versions of KSail
// could release the port and leave its rule behind, so look for one.
// Without a rule there is nothing to lock: reserving the lock takes a firewall, and at the
// project's limit that would stop every cleanup.
func revokeLeftoverNestedAPIPort(
	ctx context.Context, cloud *hetzner.Provider, host, namespace string,
) error {
	granted, err := cloud.HasNestedAPIGrant(ctx, host, namespace)
	if err != nil {
		return fmt.Errorf("read nested API access: %w", err)
	}

	if !granted {
		return nil
	}

	return revokeNestedAPIPort(ctx, cloud, host, namespace)
}

func (p *Provider) revokeHeldNestedAPIPort(
	ctx context.Context, cloud *hetzner.Provider, host, namespace string, serviceUID types.UID,
) error {
	err := revokeNestedAPIPort(ctx, cloud, host, namespace)
	if err != nil {
		return err
	}

	return p.clearNestedAPIPortHold(ctx, namespace, serviceUID)
}

func (p *Provider) clearNestedAPIPortHold(
	ctx context.Context,
	namespace string,
	serviceUID types.UID,
) error {
	service, err := p.nestedAPIService(ctx, namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil || !hasNestedAPIPortHold(service) {
		return err
	}

	if service.UID != serviceUID {
		return errUnverifiedNestedAPIPort
	}

	return p.setNestedAPIPortHold(ctx, service, false)
}

func revokeNestedAPIPort(
	ctx context.Context,
	cloud *hetzner.Provider,
	host, namespace string,
) error {
	err := cloud.RevokeNestedAPIPort(ctx, host, namespace)
	if err != nil {
		return fmt.Errorf("revoke nested API access: %w", err)
	}

	return nil
}

// requireNoHetznerHost verifies the host when an absent or unowned Service cannot
// establish whether a firewall rule still admits a port.
func (p *Provider) requireNoHetznerHost(ctx context.Context, namespace string) error {
	nodes, err := p.hostNodes(ctx)
	if err != nil {
		return err
	}

	for _, node := range nodes {
		if strings.HasPrefix(node.Spec.ProviderID, "hcloud://") {
			return fmt.Errorf(
				"%w: host node %q is a Hetzner server whose firewall may admit %s; "+
					"set %s and retry",
				ErrHetznerGrantCredentials,
				node.Name,
				namespace,
				v1alpha1.DefaultHetznerTokenEnvVar,
			)
		}
	}

	return nil
}

// hostNodes preserves authorization errors so cleanup can distinguish an unreadable host
// from a host without Hetzner nodes.
func (p *Provider) hostNodes(ctx context.Context) ([]corev1.Node, error) {
	nodes, err := p.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("read host nodes for nested API grant: %w", err)
	}

	return nodes.Items, nil
}

const nestedGrantCleanupTimeout = 30 * time.Second

// CleanupOnFailure compensates only an exposure that actually granted access.
// It preserves the create error and bounds cleanup independently of cancelled readiness.
// Callers that can fail after ResolveExposure must perform both operations in the
// same WithNestedAPILifecycle callback and pass that callback's context here.
func (r *ExposureResult) CleanupOnFailure(ctx context.Context, createErr error) error {
	if !r.openedPort() || createErr == nil {
		return createErr
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	err := r.cleanupGrant(cleanupCtx)
	if err != nil {
		return errors.Join(createErr, fmt.Errorf("cleanup nested API grant: %w", err))
	}

	return createErr
}

const createdClusterCheckTimeout = 30 * time.Second

// CleanupUnlessCreated is CleanupOnFailure for a create that can report an error after it made the
// cluster. The port stays open when exists finds the cluster or cannot tell: the cluster can then
// still become healthy, and nothing opens its port again. Deletion closes it.
func (r *ExposureResult) CleanupUnlessCreated(
	ctx context.Context, createErr error, exists func(context.Context) (bool, error),
) error {
	if !r.openedPort() || createErr == nil {
		return createErr
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createdClusterCheckTimeout)
	defer cancel()

	created, err := exists(checkCtx)
	if err != nil {
		return errors.Join(createErr, fmt.Errorf("check for the nested cluster: %w", err))
	}

	if created {
		return createErr
	}

	return r.CleanupOnFailure(ctx, createErr)
}

func (r *ExposureResult) openedPort() bool {
	return r != nil && r.cleanupGrant != nil
}

// hetznerHostUse says what the caller does with the host, which decides how much proof it needs.
type hetznerHostUse int

const (
	readGrant hetznerHostUse = iota
	addGrant
	removeGrant
)

// ownedHetznerHost requires all servers that KSail created for the host to belong to one
// KSail cluster and, to add a grant, to have its owned firewall applied. Names and addresses
// alone grant no authority.
func (p *Provider) ownedHetznerHost(ctx context.Context, use hetznerHostUse) (string, error) {
	ids, err := p.hetznerHostNodeIDs(ctx, use == addGrant)
	if err != nil || len(ids) == 0 {
		return "", err
	}

	host, servers, err := p.ownedHetznerServers(ctx, ids, use)
	if err != nil || host == "" {
		return "", err
	}

	firewall, _, err := p.hetznerClient.Firewall.GetByName(ctx, host+hetzner.FirewallSuffix)
	if err != nil {
		return "", fmt.Errorf("read Hetzner host firewall: %w", err)
	}

	if !ownedHostFirewall(firewall, host) ||
		(use == addGrant && !hostFirewallApplied(servers, firewall.ID)) {
		return "", nil
	}

	return host, nil
}

// hetznerHostNodeIDs reads the host nodes' Hetzner server IDs. A grant needs every node to be
// a Hetzner server, so any other node means no grant. A revoke skips nodes without a Hetzner
// identity, such as a node that is still joining, so it cannot leave an opened port behind;
// the remaining servers and the firewall must still prove ownership.
func (p *Provider) hetznerHostNodeIDs(ctx context.Context, requireAll bool) ([]int64, error) {
	if p == nil || p.hetznerClient == nil {
		return nil, nil
	}

	nodes, err := p.hostNodes(ctx)
	if err != nil {
		return nil, err
	}

	ids := make([]int64, 0, len(nodes))

	for _, node := range nodes {
		text, ok := strings.CutPrefix(node.Spec.ProviderID, "hcloud://")
		if !ok {
			if requireAll {
				return nil, nil
			}

			continue
		}

		id, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil || id <= 0 || strconv.FormatInt(id, 10) != text {
			return nil, ErrInvalidHetznerHost
		}

		ids = append(ids, id)
	}

	return ids, nil
}

func ownedHostFirewall(firewall *hcloud.Firewall, host string) bool {
	return firewall != nil && firewall.Labels[hetzner.LabelOwned] == hetzner.LabelOwnedValue &&
		firewall.Labels[hetzner.LabelClusterName] == host
}

func hostFirewallApplied(servers []*hcloud.Server, firewallID int64) bool {
	for _, server := range servers {
		attached := false

		for _, status := range server.PublicNet.Firewalls {
			if status != nil && status.Firewall.ID == firewallID &&
				status.Status == hcloud.FirewallStatusApplied {
				attached = true

				break
			}
		}

		if !attached {
			return false
		}
	}

	return true
}

// ownedHetznerServers returns the host's KSail-owned servers and their cluster name. At least
// one owned server must prove the host. The Cluster Autoscaler's servers carry only their pool
// label and no KSail firewall, so they neither prove nor prevent it. Any other server prevents
// a new grant, while other uses skip it. A Node whose server is gone does not keep a grant from
// being removed while an owned server still proves the host.
func (p *Provider) ownedHetznerServers(
	ctx context.Context,
	ids []int64,
	use hetznerHostUse,
) (string, []*hcloud.Server, error) {
	servers := make([]*hcloud.Server, 0, len(ids))
	missing := 0

	for _, id := range ids {
		server, _, getErr := p.hetznerClient.Server.GetByID(ctx, id)
		if getErr != nil {
			return "", nil, fmt.Errorf("read Hetzner host server: %w", getErr)
		}

		if server == nil {
			missing++

			continue
		}

		if server.Labels[hetzner.LabelOwned] == hetzner.LabelOwnedValue {
			servers = append(servers, server)
		} else if use == addGrant && server.Labels[hetzner.LabelAutoscalerNodeGroup] == "" {
			return "", nil, nil
		}
	}

	if missing > 0 && (use != removeGrant || len(servers) == 0) {
		return "", nil, fmt.Errorf(
			"%w: %w: %d of %d, check that %s belongs to the host's project and "+
				"that no Node remains of a deleted server",
			ErrInvalidHetznerHost, errHetznerHostServersUnavailable,
			missing, len(ids), v1alpha1.DefaultHetznerTokenEnvVar,
		)
	}

	host, err := hostClusterName(servers)

	return host, servers, err
}

// hostClusterName returns the one cluster that all owned servers belong to, or "" without any.
func hostClusterName(servers []*hcloud.Server) (string, error) {
	host := ""

	for _, server := range servers {
		name := server.Labels[hetzner.LabelClusterName]
		if name == "" || (host != "" && host != name) {
			return "", ErrInvalidHetznerHost
		}

		host = name
	}

	return host, nil
}

var errHetznerHostServersUnavailable = errors.New(
	"host servers are unavailable in the selected Hetzner project",
)
