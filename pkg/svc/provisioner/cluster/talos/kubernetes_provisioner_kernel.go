package talosprovisioner

import (
	"context"
	"fmt"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/notify"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CheckCreate checks the possible hosts for a new DinD pod. During recreation the current pod is
// deleted, so the node it runs on does not constrain the replacement.
func (p *KubernetesProvisioner) CheckCreate(ctx context.Context) error {
	return p.checkNestedHostKernel(ctx, "")
}

func (p *KubernetesProvisioner) checkNestedHostKernel(
	ctx context.Context,
	clusterName string,
) error {
	if p.inner == nil || !usesNewContainerLayout(p.inner.options.TalosImage) {
		return nil
	}

	if p.hostClientset == nil {
		p.warnUnknownNestedKernel("the host Kubernetes client is unavailable")

		return nil
	}

	if clusterName != "" {
		pod, err := p.hostClientset.CoreV1().Pods(kubernetesprovider.NamespaceName(clusterName)).
			Get(ctx, kubernetesprovider.DinDPodName, metav1.GetOptions{})
		if err == nil && pod.Spec.NodeName != "" && pod.DeletionTimestamp == nil {
			return p.checkAssignedDinDHostKernel(ctx, pod.Spec.NodeName)
		}
	}

	return p.checkNewDinDHostKernels(ctx)
}

func (p *KubernetesProvisioner) checkAssignedDinDHostKernel(
	ctx context.Context,
	name string,
) error {
	node, err := p.hostClientset.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return p.handleNestedKernelReadError(
			ctx,
			fmt.Errorf("get Kubernetes node %q: %w", name, err),
		)
	}

	kernel := node.Status.NodeInfo.KernelVersion

	supported, err := supportsTalosDockerKernel(kernel)
	if err != nil {
		p.warnUnknownNestedKernel(fmt.Sprintf("Kubernetes node %q reports kernel %q", name, kernel))

		return nil //nolint:nilerr // The scheduled Docker daemon supplies its kernel version.
	}

	if supported {
		return nil
	}

	return nestedKernelTooOld(fmt.Sprintf(
		"the existing DinD pod is on node %q with Linux %s", name, kernel,
	))
}

func (p *KubernetesProvisioner) checkNewDinDHostKernels(ctx context.Context) error {
	nodes, err := p.hostClientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return p.handleNestedKernelReadError(ctx, fmt.Errorf("list Kubernetes nodes: %w", err))
	}

	if nodes.Continue != "" {
		p.warnUnknownNestedKernel("the Kubernetes node list is incomplete")

		return nil
	}

	return p.checkEligibleDinDHostKernels(nodes.Items)
}

func (p *KubernetesProvisioner) checkEligibleDinDHostKernels(nodes []corev1.Node) error {
	var (
		incompatible int
		unknown      bool
	)

	for i := range nodes {
		node := &nodes[i]
		if !eligibleDinDHost(node) {
			continue
		}

		supported, err := supportsTalosDockerKernel(node.Status.NodeInfo.KernelVersion)
		if supported {
			return nil
		}

		if err != nil {
			unknown = true

			continue
		}

		incompatible++
	}

	if unknown || incompatible == 0 {
		p.warnUnknownNestedKernel(
			"no supported kernel could be confirmed on the eligible Kubernetes nodes",
		)

		return nil
	}

	return nestedKernelTooOld(fmt.Sprintf(
		"none of the %d eligible Kubernetes nodes meets the minimum", incompatible,
	))
}

// eligibleDinDHost rules out nodes that the default DinD pod cannot run on. Resource availability,
// storage topology, and scheduler/admission rules can further constrain placement.
func eligibleDinDHost(node *corev1.Node) bool {
	if node.Spec.Unschedulable || node.DeletionTimestamp != nil {
		return false
	}

	operatingSystem := node.Status.NodeInfo.OperatingSystem
	if operatingSystem == "" {
		operatingSystem = node.Labels[corev1.LabelOSStable]
	}

	if operatingSystem != "" && operatingSystem != "linux" {
		return false
	}

	return !slices.ContainsFunc(node.Spec.Taints, func(taint corev1.Taint) bool {
		switch taint.Effect {
		case corev1.TaintEffectNoSchedule:
			return true
		case corev1.TaintEffectNoExecute:
			// Kubernetes adds these NoExecute tolerations to ordinary pods by default.
			return taint.Key != corev1.TaintNodeNotReady && taint.Key != corev1.TaintNodeUnreachable
		case corev1.TaintEffectPreferNoSchedule:
			// A soft scheduling preference leaves the host eligible.
			return false
		}

		return false
	})
}

func (p *KubernetesProvisioner) handleNestedKernelReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("check the host Kubernetes kernel: %w", ctx.Err())
	}

	p.warnUnknownNestedKernel(err.Error())

	return nil
}

func (p *KubernetesProvisioner) warnUnknownNestedKernel(reason string) {
	notify.Warningf(
		p.progressWriter(),
		"could not check the host Kubernetes kernel (%s); checking the DinD Docker host after scheduling",
		reason,
	)
}

func nestedKernelTooOld(detail string) error {
	return fmt.Errorf(
		"%w: Talos 1.14 and newer need Linux %d.%d or newer; %s. "+
			"Upgrade the host Kubernetes nodes or set spec.cluster.talos.version to a 1.13 version "+
			"such as v1.13.10",
		ErrDockerHostKernelTooOld, minKernelMajor, minKernelMinor, detail,
	)
}
