package talosprovisioner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// removalFenceLabel marks the two admission objects of a placement fence, so a fence left
// behind by an interrupted removal can be found. Its value is the server ID.
const removalFenceLabel = "ksail.devantler.tech/control-plane-removal"

var errRemovalFenceInactive = errors.New("placement fence is not active on every API server")

// A cordon only stops the scheduler. A Pod created with its node already set, or bound
// directly, still starts on a cordoned Node. The placement fence is an admission policy that
// refuses both for one Node name. Unlike a NoExecute taint it also stops Pods that tolerate
// every taint, and it evicts nothing.

// removalFencePolicy refuses new placements on one Node. The Node's own kubelet is exempt: it
// publishes its static Pods that way, and hiding one would hide it from the workload checks.
func removalFencePolicy(
	name, nodeName string,
	serverID int64,
) *admissionv1.ValidatingAdmissionPolicy {
	node := strconv.Quote(nodeName)
	fail := admissionv1.Fail

	rule := func(resource string) admissionv1.NamedRuleWithOperations {
		return admissionv1.NamedRuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create},
			APIGroups:  []string{""}, APIVersions: []string{"v1"}, Resources: []string{resource},
		}
	}

	return &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: removalFenceMeta(name, serverID),
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					rule("pods"), rule("pods/binding"), rule("bindings"),
				},
			},
			Validations: []admissionv1.Validation{{
				// Only a Binding has a target. The policy sees every new Pod in the cluster, so
				// each optional field is tested before it is read.
				Expression: "has(object.target)" +
					" ? !has(object.target.name) || object.target.name != " + node +
					" : !has(object.spec.nodeName) || object.spec.nodeName != " + node +
					" || request.userInfo.username == " + strconv.Quote("system:node:"+nodeName),
				Message: "KSail is removing this control plane, so no Pod may be placed on it",
			}},
		},
	}
}

func removalFenceBinding(
	name string,
	serverID int64,
) *admissionv1.ValidatingAdmissionPolicyBinding {
	return &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: removalFenceMeta(name, serverID),
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
}

func removalFenceMeta(name string, serverID int64) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{removalFenceLabel: strconv.FormatInt(serverID, 10)},
	}
}

// raiseFence creates the fence, waits until every API server enforces it, and then until no
// request that was admitted earlier can still be stored. Its name is
// unique to this attempt, so whatever carries the name belongs to this attempt, also when the
// answer to a create was lost.
func (removal *controlPlaneRemoval) raiseFence(ctx context.Context) error {
	target := removal.state.target
	name := "ksail-control-plane-removal-" + strings.ToLower(rand.Text())
	policies := removal.clientset.AdmissionregistrationV1()

	createCtx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	removal.fenceName = name

	_, err := policies.ValidatingAdmissionPolicies().Create(
		createCtx, removalFencePolicy(name, target.ServerName, target.ServerID), metav1.CreateOptions{},
	)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		// Refused outright: nothing was created, so there is nothing to release.
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			removal.fenceName = ""
		}

		return fmt.Errorf("create placement fence: %w", err)
	}

	_, err = policies.ValidatingAdmissionPolicyBindings().Create(
		createCtx, removalFenceBinding(name, target.ServerID), metav1.CreateOptions{},
	)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("activate placement fence: %w", err)
	}

	err = removal.provisioner.settleRemoval(
		ctx, removal.provisioner.removalTiming.settle,
		func(ctx context.Context) error { return removal.proveFence(ctx, removal.state.servers) },
	)
	if err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for earlier placements: %w", ctx.Err())
	case <-time.After(removal.provisioner.removalTiming.inFlight):
		return nil
	}
}

// proveFence asks the API server on each given control plane to place a Pod on the target.
// API servers pick up a new policy independently, so reading the policy back from one of them
// proves nothing about the others.
func (removal *controlPlaneRemoval) proveFence(
	ctx context.Context,
	servers []*hcloud.Server,
) error {
	for _, server := range servers {
		address, err := removal.provisioner.hetznerNodeAddress(server)
		if err != nil {
			return err
		}

		client, err := removal.provisioner.openRemovalAPI(removal.apiConfig, address)
		if err != nil {
			return err
		}

		err = removal.probeFence(ctx, client)
		if err != nil {
			return fmt.Errorf("%w: %w: %s: %w",
				ErrControlPlaneScaleDownUnsafe, errRemovalFenceInactive, server.Name, err)
		}
	}

	return nil
}

// probeFence sends a dry-run binding for a Pod that does not exist. Admission runs before the
// Pod is looked up, so an enforced fence refuses it by name. Without the fence the API server
// answers that the Pod is not found. The request changes nothing either way.
func (removal *controlPlaneRemoval) probeFence(
	ctx context.Context, client kubernetes.Interface,
) error {
	ctx, cancel := context.WithTimeout(ctx, removalRequestTimeout)
	defer cancel()

	err := client.CoreV1().Pods(metav1.NamespaceSystem).Bind(ctx, &corev1.Binding{
		Name: removal.fenceName, Namespace: metav1.NamespaceSystem,
		Target: corev1.ObjectReference{Kind: "Node", Name: removal.state.target.ServerName},
	}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err == nil {
		return fmt.Errorf("%w: a test placement was accepted", ErrControlPlaneScaleDownUnsafe)
	}

	if (apierrors.IsInvalid(err) || apierrors.IsForbidden(err)) &&
		strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+removal.fenceName+"'") {
		return nil
	}

	return fmt.Errorf("test placement was not refused by the fence: %w", err)
}

// releaseFence removes only this attempt's admission objects and confirms they are gone. A
// fence left behind would refuse Pods on a later Node with the same name, so a failure is
// reported and keeps the attempt record active.
func (removal *controlPlaneRemoval) releaseFence(ctx context.Context) error {
	name := removal.fenceName
	if name == "" {
		return nil
	}

	removal.fenceName = ""

	policies := removal.clientset.AdmissionregistrationV1()

	var lastErr error

	err := wait.PollUntilContextTimeout(
		context.WithoutCancel(ctx), time.Second, time.Minute, true,
		func(ctx context.Context) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, removalRequestTimeout)
			defer cancel()

			// Deleting again until both are not found is the readback.
			bindingErr := policies.ValidatingAdmissionPolicyBindings().
				Delete(ctx, name, metav1.DeleteOptions{})
			policyErr := policies.ValidatingAdmissionPolicies().
				Delete(ctx, name, metav1.DeleteOptions{})
			lastErr = errors.Join(bindingErr, policyErr)

			return apierrors.IsNotFound(bindingErr) && apierrors.IsNotFound(policyErr), nil
		},
	)
	if err != nil {
		removal.fenceLeft = true

		return fmt.Errorf("%w: placement fence %s is not confirmed removed: %w",
			ErrControlPlaneScaleDownUnsafe, name, errors.Join(err, lastErr))
	}

	return nil
}

// releaseFenceAfterFailure keeps the fence only while the server may still be going away: a
// Pod placed then would be lost with it.
func (removal *controlPlaneRemoval) releaseFenceAfterFailure(ctx context.Context) error {
	if removal.deletionUnconfirmed {
		return fmt.Errorf("%w: placement fence %s stays until the server deletion is resolved",
			ErrControlPlaneScaleDownUnsafe, removal.fenceName)
	}

	return removal.releaseFence(ctx)
}

// openRemovalAPI connects to the API server on one control plane with the credentials of the
// selected kubeconfig context.
func (p *Provisioner) openRemovalAPI(
	config *rest.Config, address string,
) (kubernetes.Interface, error) {
	if p.removalAPIFactory != nil {
		return p.removalAPIFactory(address)
	}

	direct := rest.CopyConfig(config)
	direct.Host = "https://" + net.JoinHostPort(address, strconv.Itoa(kubernetesAPIPort))

	client, err := kubernetes.NewForConfig(direct)
	if err != nil {
		return nil, fmt.Errorf("create control-plane API client: %w", err)
	}

	return client, nil
}
