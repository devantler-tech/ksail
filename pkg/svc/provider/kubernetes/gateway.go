package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// APIServiceName is the name of the Service that targets the nested API server port.
	APIServiceName = "apiserver"

	// GatewayName is the name of the Gateway resource created for API exposure.
	GatewayName = "ksail-apiserver"

	// TCPRouteName is the name of the TCPRoute resource.
	TCPRouteName = "ksail-apiserver"

	// gatewayNameKey is the JSON key for Gateway name in status.
	gatewayNameKey = "name"

	// gatewayReadyPollInterval is the interval between Gateway status checks.
	gatewayReadyPollInterval = 3 * time.Second

	// gatewayReadyTimeout is the maximum time to wait for Gateway address assignment.
	gatewayReadyTimeout = 120 * time.Second

	// lbReadyPollInterval is the interval between LoadBalancer Service status checks.
	lbReadyPollInterval = 3 * time.Second

	// lbReadyTimeout is the maximum time to wait for a LoadBalancer address. Kept short so the
	// NodePort fallback kicks in quickly when the host cluster has no LoadBalancer controller.
	lbReadyTimeout = 30 * time.Second
)

// Exposure kinds reported by ResolveExposure.
const (
	// ExposureGateway means the nested API server is exposed via a Gateway API Gateway + TCPRoute.
	ExposureGateway = "gateway"
	// ExposureLoadBalancer means it is exposed via a LoadBalancer Service.
	ExposureLoadBalancer = "loadbalancer"
	// ExposureNodePort means it is exposed via a NodePort Service.
	ExposureNodePort = "nodeport"
)

// APIExposureSpec describes how to expose a nested cluster's API server on the host cluster.
// It generalizes the exposure machinery beyond the DinD model so it also works for distributions
// that manage their own namespace and backend pods (k3k, vCluster).
type APIExposureSpec struct {
	// ClusterName is the nested cluster name (used for labels).
	ClusterName string
	// Namespace is the host-cluster namespace the exposure resources live in.
	// Defaults to NamespaceName(ClusterName) when empty.
	Namespace string
	// BackendSelector selects the pod(s) backing the API server Service.
	// Defaults to the DinD pod selector when nil.
	BackendSelector map[string]string
	// APIPort is the port the nested API server listens on.
	APIPort int32
	// GatewayClassName, when set, makes the Gateway API the preferred exposure tier.
	GatewayClassName string
	// HostAddress is the host cluster's reachable address (typically derived from the host
	// REST config). Used as a NodePort address fallback when no node ExternalIP is available.
	HostAddress string
	// SkipLoadBalancer, when true, skips the LoadBalancer exposure tier and falls through
	// directly to NodePort. Use this when the host cluster's LB controller (e.g. K3s
	// klipper-lb) would bind the API port on the node, conflicting with the host API server.
	SkipLoadBalancer bool

	// priorGrant is set by ResolveExposure when the host firewall already admits the
	// namespace before any tier runs, so a grant re-created during this resolution is never
	// removed as a new one.
	priorGrant bool
	// skipHetznerFirewall permits ordinary networking when the host cannot
	// be verified. An existing port hold still prevents releasing that port.
	skipHetznerFirewall bool
}

// ExposureResult is the resolved, stable endpoint for a nested cluster's API server.
type ExposureResult struct {
	// Address is the host/IP clients should connect to.
	Address string
	// Port is the port clients should connect to.
	Port int32
	// Kind is one of ExposureGateway, ExposureLoadBalancer, or ExposureNodePort.
	Kind         string
	cleanupGrant func(context.Context) error
}

// ServerURL returns the kubeconfig server URL for the resolved exposure.
func (r *ExposureResult) ServerURL() string {
	return "https://" + net.JoinHostPort(r.Address, strconv.FormatInt(int64(r.Port), 10))
}

// withDefaults fills in namespace and backend selector defaults for the DinD model.
func (s APIExposureSpec) withDefaults() APIExposureSpec {
	if s.Namespace == "" {
		s.Namespace = NamespaceName(s.ClusterName)
	}

	if s.BackendSelector == nil {
		s.BackendSelector = map[string]string{LabelApp: DinDPodName}
	}

	return s
}

// gatewayGVR returns the GroupVersionResource for Gateway API Gateway objects.
func gatewayGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    "gateway.networking.k8s.io",
		Version:  "v1",
		Resource: "gateways",
	}
}

// tcpRouteGVR returns the GroupVersionResource for Gateway API TCPRoute objects.
func tcpRouteGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    "gateway.networking.k8s.io",
		Version:  "v1alpha2",
		Resource: "tcproutes",
	}
}

// ResolveExposure creates a stable, server-side exposure for the nested cluster's API server and
// returns its address. It tries, in order:
//  1. Gateway API (when GatewayClassName is set and a TCPRoute-capable controller assigns an address),
//  2. a LoadBalancer Service (when SkipLoadBalancer is false and the host cluster assigns an external address),
//  3. a NodePort Service (universal last resort).
//
// When GatewayClassName is set the Gateway tier is preferred, but a Gateway failure still falls
// back to LoadBalancer/NodePort (a warning is emitted so the failure is not hidden). A nil dynamic
// client with GatewayClassName set is treated as a wiring error.
//
// The returned address survives the CLI process exit and should be written to the kubeconfig and
// added to the nested API server's certificate SANs.
func (p *Provider) ResolveExposure(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	spec APIExposureSpec,
) (*ExposureResult, error) {
	spec = spec.withDefaults()

	var result *ExposureResult

	err := p.WithNestedAPILifecycle(ctx, spec.Namespace, func(ctx context.Context) error {
		var err error

		result, err = p.resolveExposure(ctx, dynamicClient, spec)

		return err
	})

	return result, err
}

func (p *Provider) resolveExposure(
	ctx context.Context, dynamicClient dynamic.Interface, spec APIExposureSpec,
) (*ExposureResult, error) {
	err := p.readPriorExposureGrant(ctx, &spec)
	if err != nil {
		return nil, err
	}

	var priorPort nestedAPIPortRestore

	if spec.GatewayClassName != "" {
		if dynamicClient == nil {
			return nil, fmt.Errorf(
				"gateway exposure requested for %q: %w",
				spec.ClusterName,
				ErrDynamicClientRequired,
			)
		}

		result, retired, err := p.exposeViaGateway(ctx, dynamicClient, spec)
		if err == nil {
			return result, nil
		}

		priorPort = retired

		// Surface the Gateway failure (e.g. missing CRDs / GatewayClass) instead of hiding it,
		// then fall back to the LoadBalancer/NodePort tiers.
		_, _ = fmt.Fprintf(
			os.Stderr,
			"warning: Gateway API exposure failed (%v); falling back to LoadBalancer/NodePort\n",
			err,
		)
	}

	if !spec.SkipLoadBalancer {
		result, err := p.exposeViaLoadBalancer(ctx, spec)
		if err == nil {
			return result, nil
		}
	}

	result, err := p.exposeViaNodePort(ctx, spec)
	if err == nil || priorPort.port == 0 {
		return result, err
	}

	restoreErr := p.restoreNestedAPIPort(ctx, spec.Namespace, priorPort)
	if restoreErr != nil {
		err = errors.Join(err, fmt.Errorf("restore previous nested API port: %w", restoreErr))
	}

	return result, err
}

// exposeViaGateway ensures a ClusterIP Service, Gateway, and TCPRoute, then waits for the
// Gateway to be assigned an external address.
func (p *Provider) exposeViaGateway(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	spec APIExposureSpec,
) (*ExposureResult, nestedAPIPortRestore, error) {
	keepNodePort, err := p.prepareGatewayService(ctx, spec)
	if err != nil {
		return nil, nestedAPIPortRestore{}, err
	}

	err = p.ensureGateway(ctx, dynamicClient, spec)
	if err != nil {
		return nil, nestedAPIPortRestore{}, err
	}

	err = p.ensureTCPRoute(ctx, dynamicClient, spec)
	if err != nil {
		return nil, nestedAPIPortRestore{}, err
	}

	addr, port, err := p.waitForGateway(ctx, dynamicClient, spec.Namespace, keepNodePort)
	if err != nil {
		return nil, nestedAPIPortRestore{}, err
	}

	if keepNodePort {
		priorPort, err := p.rememberNestedAPIPort(ctx, spec)
		if err != nil {
			return nil, nestedAPIPortRestore{}, err
		}

		err = p.ensureGatewayService(ctx, spec)
		if err != nil {
			return nil, priorPort, err
		}
	}

	return &ExposureResult{
		Address: addr,
		Port:    port,
		Kind:    ExposureGateway,
	}, nestedAPIPortRestore{}, nil
}

func (p *Provider) prepareGatewayService(ctx context.Context, spec APIExposureSpec) (bool, error) {
	service, err := p.nestedAPIService(ctx, spec.Namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}

	if hasNestedAPIPortHold(service) || spec.priorGrant {
		if p.hetznerClient == nil {
			return false, p.checkNestedAPIPortWithoutCredential(ctx, spec.Namespace, service)
		}

		if spec.skipHetznerFirewall {
			return false, errUnverifiedNestedAPIPort
		}

		// TCPRoute can use the existing Service while the Gateway is coming up.
		// A failed Gateway must leave its port allocated for existing clients.
		return true, nil
	}

	return false, p.ensureGatewayService(ctx, spec)
}

func (p *Provider) ensureGatewayService(ctx context.Context, spec APIExposureSpec) error {
	// ClusterIP releases the NodePort. Verify its grant is gone first.
	err := p.retirePortForExposure(ctx, spec)
	if err != nil {
		return err
	}

	_, err = p.ensureService(ctx, spec, corev1.ServiceTypeClusterIP)

	return err
}

// exposeViaLoadBalancer ensures a LoadBalancer Service and waits for an external address.
func (p *Provider) exposeViaLoadBalancer(
	ctx context.Context,
	spec APIExposureSpec,
) (*ExposureResult, error) {
	// Preserve the existing Service when this caller cannot verify its held grant.
	if p.hetznerClient == nil || spec.skipHetznerFirewall {
		service, err := p.nestedAPIService(ctx, spec.Namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}

		if hasNestedAPIPortHold(service) {
			return nil, errUnverifiedNestedAPIPort
		}
	}

	_, err := p.ensureService(ctx, spec, corev1.ServiceTypeLoadBalancer)
	if err != nil {
		return nil, err
	}

	addr, err := p.waitForLoadBalancer(ctx, spec.Namespace)
	if err != nil {
		return nil, err
	}

	// A LoadBalancer Service keeps its NodePort, so an earlier NodePort grant is removed only
	// once clients reach the load balancer instead.
	err = p.retirePortForExposure(ctx, spec)
	if err != nil {
		return nil, err
	}

	return &ExposureResult{Address: addr, Port: spec.APIPort, Kind: ExposureLoadBalancer}, nil
}

func (p *Provider) retirePortForExposure(ctx context.Context, spec APIExposureSpec) error {
	if !spec.skipHetznerFirewall {
		return p.RevokeNestedAPIGrant(ctx, spec.Namespace)
	}

	service, err := p.nestedAPIService(ctx, spec.Namespace)
	if apierrors.IsNotFound(err) || serviceShowsNoNestedAPIPortHold(service) {
		return nil
	}

	if err != nil {
		return err
	}

	return errUnverifiedNestedAPIPort
}

// exposeViaNodePort ensures a NodePort Service and resolves a reachable node address.
func (p *Provider) exposeViaNodePort(
	ctx context.Context,
	spec APIExposureSpec,
) (*ExposureResult, error) {
	svc, err := p.ensureService(ctx, spec, corev1.ServiceTypeNodePort)
	if err != nil {
		return nil, err
	}

	port := serviceAPINodePort(svc)
	if port == 0 {
		return nil, ErrNodePortNotAssigned
	}

	addr, err := p.pickNodeAddress(ctx, spec.HostAddress)
	if err != nil {
		return nil, err
	}

	result := &ExposureResult{
		Address: addr,
		Port:    port,
		Kind:    ExposureNodePort,
	}

	if !spec.skipHetznerFirewall {
		err = p.grantNestedAPI(ctx, spec.priorGrant, svc, result)
		if err != nil {
			return nil, err
		}
	}

	warnNodePortReachability(result)

	return result, nil
}

// warnNodePortReachability surfaces a reachability caveat when the nested API
// server falls back to a NodePort. NodePort is the universal last-resort tier
// (no Gateway or LoadBalancer was available), and the resolved endpoint is only
// reachable from the host if the host cluster publishes that port — which Kind
// on macOS/Windows (Docker Desktop) does not do for arbitrary NodePorts, so the
// cluster is created but unusable from the host. The supported way to get a
// stable, host-reachable endpoint is to set
// spec.provider.kubernetes.gatewayClassName and install a TCPRoute-capable
// Gateway controller.
func warnNodePortReachability(result *ExposureResult) {
	endpoint := net.JoinHostPort(result.Address, strconv.FormatInt(int64(result.Port), 10))

	const guidance = "For a stable, host-reachable endpoint, set " +
		"spec.provider.kubernetes.gatewayClassName and install a TCPRoute-capable " +
		"Gateway controller (e.g. Envoy Gateway, Cilium, Istio)."

	if isLoopbackAddress(result.Address) {
		_, _ = fmt.Fprintf(os.Stderr,
			"⚠ nested API server exposed via NodePort at %s, a loopback address that is "+
				"typically NOT reachable from the host (common with Docker Desktop / Kind on "+
				"macOS/Windows). %s\n",
			endpoint, guidance,
		)

		return
	}

	_, _ = fmt.Fprintf(os.Stderr,
		"note: nested API server exposed via NodePort at %s; ensure this address is "+
			"reachable from your host. %s\n",
		endpoint, guidance,
	)
}

// isLoopbackAddress reports whether addr is a loopback endpoint. It covers both
// literal loopback IPs (127.0.0.0/8, ::1) and the "localhost" hostname
// (case-insensitive), which pickNodeAddress may return from the host REST
// config and which net.ParseIP cannot classify.
func isLoopbackAddress(addr string) bool {
	// RFC 6761 reserves localhost and every name beneath it for loopback.
	name := strings.ToLower(addr)
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}

	ip := net.ParseIP(addr)

	return ip != nil && ip.IsLoopback()
}

// ensureService creates or updates the API server Service with the given type and selector.
func (p *Provider) ensureService(
	ctx context.Context,
	spec APIExposureSpec,
	serviceType corev1.ServiceType,
) (*corev1.Service, error) {
	svc := buildAPIService(spec, serviceType)

	created, err := p.client.CoreV1().
		Services(spec.Namespace).
		Create(ctx, svc, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		existing, getErr := p.client.CoreV1().
			Services(spec.Namespace).
			Get(ctx, APIServiceName, metav1.GetOptions{})
		if getErr != nil {
			return nil, fmt.Errorf("get existing API server service: %w", getErr)
		}

		svc.UID = existing.UID
		svc.ResourceVersion = existing.ResourceVersion
		svc.Finalizers = existing.Finalizers
		svc.Annotations = existing.Annotations
		preserveImmutableServiceFields(svc, existing, serviceType)

		if hasNestedAPIPortHold(existing) &&
			serviceAPINodePort(svc) != serviceAPINodePort(existing) {
			return nil, errUnverifiedNestedAPIPort
		}

		created, err = p.client.CoreV1().
			Services(spec.Namespace).
			Update(ctx, svc, metav1.UpdateOptions{})
	}

	if err != nil {
		return nil, fmt.Errorf("ensure API server service: %w", err)
	}

	return created, nil
}

// preserveImmutableServiceFields copies cluster-assigned, immutable Service networking fields from
// an existing Service onto the desired spec so an Update is not rejected for changing them.
func preserveImmutableServiceFields(
	svc, existing *corev1.Service,
	serviceType corev1.ServiceType,
) {
	// ClusterIP(s) and IP-family settings are immutable / cluster-defaulted (notably on dual-stack
	// clusters); omitting them on update can be rejected as an immutable-field change.
	svc.Spec.ClusterIP = existing.Spec.ClusterIP
	svc.Spec.ClusterIPs = existing.Spec.ClusterIPs
	svc.Spec.IPFamilies = existing.Spec.IPFamilies
	svc.Spec.IPFamilyPolicy = existing.Spec.IPFamilyPolicy

	// Allocated node ports only exist for NodePort/LoadBalancer Services; copying a nodePort onto a
	// ClusterIP Service (e.g. when switching to the Gateway tier) would be rejected by the API.
	if serviceType != corev1.ServiceTypeNodePort && serviceType != corev1.ServiceTypeLoadBalancer {
		return
	}

	for i := range svc.Spec.Ports {
		for _, ep := range existing.Spec.Ports {
			if svc.Spec.Ports[i].Name == ep.Name && ep.NodePort != 0 {
				svc.Spec.Ports[i].NodePort = ep.NodePort
			}
		}
	}
}

func (p *Provider) ensureGateway(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	spec APIExposureSpec,
) error {
	gateway := buildGateway(spec)

	_, err := dynamicClient.Resource(gatewayGVR()).Namespace(spec.Namespace).Create(
		ctx, gateway, metav1.CreateOptions{},
	)
	if apierrors.IsAlreadyExists(err) {
		existing, getErr := dynamicClient.Resource(gatewayGVR()).Namespace(spec.Namespace).Get(
			ctx, GatewayName, metav1.GetOptions{},
		)
		if getErr != nil {
			return fmt.Errorf("get existing Gateway: %w", getErr)
		}

		gateway.SetResourceVersion(existing.GetResourceVersion())
		_, err = dynamicClient.Resource(gatewayGVR()).Namespace(spec.Namespace).Update(
			ctx, gateway, metav1.UpdateOptions{},
		)
	}

	if err != nil {
		return fmt.Errorf("ensure Gateway: %w", err)
	}

	return nil
}

func (p *Provider) ensureTCPRoute(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	spec APIExposureSpec,
) error {
	route := buildTCPRoute(spec)

	_, err := dynamicClient.Resource(tcpRouteGVR()).Namespace(spec.Namespace).Create(
		ctx, route, metav1.CreateOptions{},
	)
	if apierrors.IsAlreadyExists(err) {
		existing, getErr := dynamicClient.Resource(tcpRouteGVR()).Namespace(spec.Namespace).Get(
			ctx, TCPRouteName, metav1.GetOptions{},
		)
		if getErr != nil {
			return fmt.Errorf("get existing TCPRoute: %w", getErr)
		}

		route.SetResourceVersion(existing.GetResourceVersion())
		_, err = dynamicClient.Resource(tcpRouteGVR()).Namespace(spec.Namespace).Update(
			ctx, route, metav1.UpdateOptions{},
		)
	}

	if err != nil {
		return fmt.Errorf("ensure TCPRoute: %w", err)
	}

	return nil
}

// WaitForGateway waits for the Gateway in the given namespace to be assigned an external address.
// Returns the address (IP or hostname) and port.
func (p *Provider) WaitForGateway(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	namespace string,
) (string, int32, error) {
	return p.waitForGateway(ctx, dynamicClient, namespace, false)
}

func (p *Provider) waitForGateway(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	namespace string,
	verifyRoute bool,
) (string, int32, error) {
	var (
		addr    string
		port    int32
		condErr error
	)

	err := wait.PollUntilContextTimeout(
		ctx,
		gatewayReadyPollInterval,
		gatewayReadyTimeout,
		true, // check before the first wait, matching the legacy deadline loop.
		func(ctx context.Context) (bool, error) {
			gateway, getErr := dynamicClient.Resource(gatewayGVR()).Namespace(namespace).Get(
				ctx, GatewayName, metav1.GetOptions{},
			)
			if getErr != nil {
				condErr = fmt.Errorf("get Gateway: %w", getErr)

				return false, condErr
			}

			var found bool

			addr, port, found = extractGatewayAddress(gateway)
			if found && verifyRoute {
				found, condErr = gatewayCanRouteAPI(ctx, dynamicClient, namespace, gateway)
			}

			return found, condErr
		},
	)
	if err == nil {
		return addr, port, nil
	}

	return "", 0, mapWaitError(err, condErr, "waiting for Gateway", ErrGatewayNotReady)
}

// Before releasing an existing port, require status for the current Gateway
// listener and the current TCPRoute attached to that Gateway.
func gatewayCanRouteAPI(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	namespace string,
	object *unstructured.Unstructured,
) (bool, error) {
	var gateway gatewayv1.Gateway

	err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &gateway)
	if err != nil {
		return false, fmt.Errorf("decode Gateway status: %w", err)
	}

	if !currentGatewayCondition(
		gateway.Status.Conditions,
		gateway.Generation,
		string(gatewayv1.GatewayConditionProgrammed),
	) {
		return false, nil
	}

	for _, listener := range gateway.Status.Listeners {
		if listener.Name == APIServiceName && currentGatewayCondition(
			listener.Conditions, gateway.Generation, string(gatewayv1.ListenerConditionProgrammed),
		) {
			return tcpRouteAccepted(ctx, dynamicClient, namespace)
		}
	}

	return false, nil
}

func tcpRouteAccepted(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	namespace string,
) (bool, error) {
	object, err := dynamicClient.Resource(tcpRouteGVR()).Namespace(namespace).Get(
		ctx, TCPRouteName, metav1.GetOptions{},
	)
	if err != nil {
		return false, fmt.Errorf("get TCPRoute: %w", err)
	}

	var route gatewayv1.TCPRoute

	err = runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &route)
	if err != nil {
		return false, fmt.Errorf("decode TCPRoute status: %w", err)
	}

	for _, parent := range route.Status.Parents {
		if nestedGatewayParent(parent.ParentRef, namespace) &&
			currentGatewayCondition(
				parent.Conditions,
				route.Generation,
				string(gatewayv1.RouteConditionAccepted),
			) &&
			currentGatewayCondition(
				parent.Conditions,
				route.Generation,
				string(gatewayv1.RouteConditionResolvedRefs),
			) {
			return true, nil
		}
	}

	return false, nil
}

func nestedGatewayParent(ref gatewayv1.ParentReference, namespace string) bool {
	return ref.Name == GatewayName && ref.Port == nil &&
		(ref.Group == nil || *ref.Group == gatewayv1.Group(gatewayGVR().Group)) &&
		(ref.Kind == nil || *ref.Kind == "Gateway") &&
		(ref.Namespace == nil || *ref.Namespace == gatewayv1.Namespace(namespace)) &&
		(ref.SectionName == nil || *ref.SectionName == APIServiceName)
}

func currentGatewayCondition(
	conditions []metav1.Condition,
	generation int64,
	conditionType string,
) bool {
	condition := meta.FindStatusCondition(conditions, conditionType)

	return generation > 0 && condition != nil && condition.ObservedGeneration == generation &&
		condition.Status == metav1.ConditionTrue
}

// waitForLoadBalancer waits for the API server LoadBalancer Service to be assigned an ingress
// address (IP or hostname).
func (p *Provider) waitForLoadBalancer(ctx context.Context, namespace string) (string, error) {
	var (
		address string
		condErr error
	)

	err := wait.PollUntilContextTimeout(
		ctx,
		lbReadyPollInterval,
		lbReadyTimeout,
		true, // check before the first wait, matching the legacy deadline loop.
		func(ctx context.Context) (bool, error) {
			svc, getErr := p.client.CoreV1().
				Services(namespace).
				Get(ctx, APIServiceName, metav1.GetOptions{})
			if getErr != nil {
				condErr = fmt.Errorf("get LoadBalancer service: %w", getErr)

				return false, condErr
			}

			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP != "" {
					address = ingress.IP

					return true, nil
				}

				if ingress.Hostname != "" {
					address = ingress.Hostname

					return true, nil
				}
			}

			return false, nil
		},
	)
	if err == nil {
		return address, nil
	}

	return "", mapWaitError(err, condErr, "waiting for LoadBalancer", ErrLoadBalancerNotReady)
}

// pickNodeAddress chooses a host-reachable node address for NodePort exposure.
// Precedence: a node ExternalIP, then the host derived from the host REST config
// (unless it is loopback or unspecified), then a node InternalIP. A tunnel to
// the host API does not imply that NodePorts are published on that same address.
func (p *Provider) pickNodeAddress(ctx context.Context, hostAddress string) (string, error) {
	nodes, listErr := p.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if listErr == nil {
		if addr := firstNodeAddress(nodes.Items, corev1.NodeExternalIP); addr != "" {
			return addr, nil
		}
	}

	if host := hostnameOnly(hostAddress); host != "" {
		if usableNodePortHost(host) {
			return host, nil
		}
	}

	if listErr == nil {
		if addr := firstNodeAddress(nodes.Items, corev1.NodeInternalIP); addr != "" {
			return addr, nil
		}
	}

	if listErr != nil {
		return "", fmt.Errorf("list nodes for NodePort address: %w", listErr)
	}

	return "", ErrNoNodeAddress
}

func usableNodePortHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if isLoopbackAddress(host) {
		return false
	}

	ip := net.ParseIP(host)

	return ip == nil || !ip.IsUnspecified()
}

// firstNodeAddress returns the first usable address of the given type, or "".
// Node IP fields must contain an IP; loopback, wildcard and scoped addresses
// cannot expose a stable NodePort to clients outside the node.
func firstNodeAddress(nodes []corev1.Node, addrType corev1.NodeAddressType) string {
	for i := range nodes {
		for _, addr := range nodes[i].Status.Addresses {
			if addr.Type != addrType || addr.Address == "" {
				continue
			}

			if addrType == corev1.NodeExternalIP || addrType == corev1.NodeInternalIP {
				ip := net.ParseIP(addr.Address)
				if ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() {
					continue
				}
			}

			return addr.Address
		}
	}

	return ""
}

// hostnameOnly extracts the host portion (no scheme, no port) from a host address that may be a
// URL (https://host:port), a host:port pair, or a bare host.
func hostnameOnly(hostAddress string) string {
	if hostAddress == "" {
		return ""
	}

	parsed, err := url.Parse(hostAddress)
	if err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}

	host, _, err := net.SplitHostPort(hostAddress)
	if err == nil && host != "" {
		return host
	}

	return hostAddress
}

// UpdateAPIServiceTargetPort updates the target port of the API server Service so it routes to the
// port the nested API server is actually published on. This is used when that port is only known
// after the cluster is created (e.g. Talos's dynamically-mapped DinD port), while the exposure
// address/port the kubeconfig points at were resolved up-front.
func (p *Provider) UpdateAPIServiceTargetPort(
	ctx context.Context,
	clusterName string,
	targetPort int32,
) error {
	namespace := NamespaceName(clusterName)

	svc, err := p.client.CoreV1().Services(namespace).Get(ctx, APIServiceName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get API service: %w", err)
	}

	if len(svc.Spec.Ports) == 0 {
		return fmt.Errorf("update API exposure target port: %w", ErrNoServicePorts)
	}

	svc.Spec.Ports[0].TargetPort = intstr.FromInt32(targetPort)

	_, err = p.client.CoreV1().Services(namespace).Update(ctx, svc, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update API service target port: %w", err)
	}

	return nil
}

// DeleteAPIExposure removes all API exposure resources (Service, Gateway, TCPRoute) for a
// DinD-model cluster. For distributions that delete their whole namespace (k3k, vCluster) the
// namespace deletion already cascades these resources, so this call is defensive there.
func (p *Provider) DeleteAPIExposure(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	clusterName string,
) error {
	namespace := NamespaceName(clusterName)

	return p.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.deleteAPIExposure(ctx, dynamicClient, namespace, clusterName)
	})
}

func (p *Provider) deleteAPIExposure(
	ctx context.Context, dynamicClient dynamic.Interface, namespace, clusterName string,
) error {
	err := p.RevokeNestedAPIGrantForNamespaceDeletion(ctx, namespace, clusterName)
	if err != nil {
		return err
	}

	// Delete TCPRoute + Gateway (only present on the Gateway path).
	if dynamicClient != nil {
		err := dynamicClient.Resource(tcpRouteGVR()).Namespace(namespace).Delete(
			ctx, TCPRouteName, metav1.DeleteOptions{},
		)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete TCPRoute: %w", err)
		}

		err = dynamicClient.Resource(gatewayGVR()).Namespace(namespace).Delete(
			ctx, GatewayName, metav1.DeleteOptions{},
		)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete Gateway: %w", err)
		}
	}

	return p.deleteReleasableAPIService(ctx, namespace)
}

func (p *Provider) deleteReleasableAPIService(ctx context.Context, namespace string) error {
	service, err := p.nestedAPIService(ctx, namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	if hasNestedAPIPortHold(service) {
		return errUnverifiedNestedAPIPort
	}

	err = p.client.CoreV1().Services(namespace).Delete(ctx, APIServiceName, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{
			UID:             &service.UID,
			ResourceVersion: &service.ResourceVersion,
		},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete API service: %w", err)
	}

	return nil
}

func buildAPIService(spec APIExposureSpec, serviceType corev1.ServiceType) *corev1.Service {
	labels := CommonLabels(spec.ClusterName)

	return &corev1.Service{
		Name:      APIServiceName,
		Namespace: spec.Namespace,
		Labels:    labels,
		Spec: corev1.ServiceSpec{
			Type:     serviceType,
			Selector: spec.BackendSelector,
			Ports: []corev1.ServicePort{
				{
					Name:       "https",
					Port:       spec.APIPort,
					TargetPort: intstr.FromInt32(spec.APIPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

func buildGateway(spec APIExposureSpec) *unstructured.Unstructured {
	labels := CommonLabels(spec.ClusterName)

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1",
			"kind":       "Gateway",
			"metadata": map[string]any{
				gatewayNameKey: GatewayName,
				"labels":       toAnyMap(labels),
			},
			"spec": map[string]any{
				"gatewayClassName": spec.GatewayClassName,
				"listeners": []any{
					map[string]any{
						gatewayNameKey: APIServiceName,
						"protocol":     "TCP",
						"port":         int64(spec.APIPort),
					},
				},
			},
		},
	}
}

func buildTCPRoute(spec APIExposureSpec) *unstructured.Unstructured {
	labels := CommonLabels(spec.ClusterName)

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1alpha2",
			"kind":       "TCPRoute",
			"metadata": map[string]any{
				gatewayNameKey: TCPRouteName,
				"labels":       toAnyMap(labels),
			},
			"spec": map[string]any{
				"parentRefs": []any{
					map[string]any{
						gatewayNameKey: GatewayName,
						"namespace":    spec.Namespace,
					},
				},
				"rules": []any{
					map[string]any{
						"backendRefs": []any{
							map[string]any{
								"name": APIServiceName,
								"port": int64(spec.APIPort),
							},
						},
					},
				},
			},
		},
	}
}

// extractGatewayAddress extracts the first address and port from a Gateway's status.
func extractGatewayAddress(gateway *unstructured.Unstructured) (string, int32, bool) {
	addr, found := extractGatewayAddressValue(gateway)
	if !found {
		return "", 0, false
	}

	port := extractGatewayPort(gateway)

	return addr, port, true
}

// extractGatewayAddressValue extracts the address value from the Gateway status.
func extractGatewayAddressValue(gateway *unstructured.Unstructured) (string, bool) {
	status, found, _ := unstructured.NestedMap(gateway.Object, "status")
	if !found {
		return "", false
	}

	addresses, found, _ := unstructured.NestedSlice(status, "addresses")
	if !found || len(addresses) == 0 {
		return "", false
	}

	addrMap, isMap := addresses[0].(map[string]any)
	if !isMap {
		return "", false
	}

	value, isString := addrMap["value"].(string)
	if !isString || value == "" {
		return "", false
	}

	return value, true
}

// extractGatewayPort extracts the port from the Gateway status listeners.
func extractGatewayPort(gateway *unstructured.Unstructured) int32 {
	status, found, _ := unstructured.NestedMap(gateway.Object, "status")
	if !found {
		return DinDAPIServerPort
	}

	listeners, found, _ := unstructured.NestedSlice(status, "listeners")
	if !found || len(listeners) == 0 {
		return DinDAPIServerPort
	}

	listenerMap, isMap := listeners[0].(map[string]any)
	if !isMap {
		return DinDAPIServerPort
	}

	var port int64

	switch v := listenerMap["port"].(type) {
	case int64:
		port = v
	case float64:
		port = int64(v)
	default:
		return DinDAPIServerPort
	}

	if port < 1 || port > 65535 {
		return DinDAPIServerPort
	}

	return int32(port)
}

// toAnyMap converts a string map to an any map for unstructured objects.
func toAnyMap(m map[string]string) map[string]any {
	result := make(map[string]any, len(m))
	for k, v := range m {
		result[k] = v
	}

	return result
}
