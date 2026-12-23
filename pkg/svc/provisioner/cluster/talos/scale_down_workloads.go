package talosprovisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

func (p *Provisioner) proveRemovalWorkloads(
	ctx context.Context,
	clientset kubernetes.Interface,
	target replacementTarget,
	nodes []corev1.Node,
) error {
	ctx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	err := proveNoRemovalNodeVolumes(nodes, target)
	if err != nil {
		return err
	}

	pods, err := clientset.CoreV1().
		Pods("").
		List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + target.ServerName})
	if err != nil {
		return fmt.Errorf("read removal workloads: %w", err)
	}

	if pods.ResourceVersion == "" {
		return fmt.Errorf(
			"%w: workload inventory has no resource version",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	for _, pod := range pods.Items {
		err = proveRemovalPod(&pod, target)
		if err != nil {
			return err
		}
	}

	err = proveNoRemovalPersistentVolumes(ctx, clientset)
	if err != nil {
		return err
	}

	err = proveNoRemovalStorageNode(ctx, clientset, target.ServerName)
	if err != nil {
		return err
	}

	return nil
}

// proveNoRemovalPersistentVolumes refuses removal while the cluster has any PersistentVolume.
// A volume can keep its data, or the server that exports it, on the target long after the
// application pod stops, and neither pods nor the node volume inventory show it. Proving each
// storage type safe from cluster state is not attempted: automatic control-plane removal
// supports clusters without PersistentVolumes, and every other cluster gets a clear refusal.
func proveNoRemovalPersistentVolumes(ctx context.Context, clientset kubernetes.Interface) error {
	volumes, err := clientset.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("read removal persistent volumes: %w", err)
	}

	if volumes.ResourceVersion == "" {
		return fmt.Errorf(
			"%w: persistent volume inventory has no resource version",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	if len(volumes.Items) > 0 {
		return fmt.Errorf(
			"%w: the cluster has %d persistent volumes; automatic control-plane removal "+
				"supports only clusters without persistent volumes",
			ErrControlPlaneScaleDownUnsafe, len(volumes.Items),
		)
	}

	return nil
}

func proveNoRemovalNodeVolumes(nodes []corev1.Node, target replacementTarget) error {
	for _, node := range nodes {
		if node.UID == target.NodeUID &&
			(len(node.Status.VolumesAttached) > 0 || len(node.Status.VolumesInUse) > 0) {
			return fmt.Errorf(
				"%w: target still uses storage volumes",
				ErrControlPlaneScaleDownUnsafe,
			)
		}
	}

	return nil
}

func removalNodeAgent(pod *corev1.Pod, target replacementTarget) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		return false
	}

	if owner.Kind == "DaemonSet" {
		return true
	}

	return removalMirrorPod(pod, target)
}

func removalMirrorPod(pod *corev1.Pod, target replacementTarget) bool {
	owner := metav1.GetControllerOf(pod)

	return owner != nil && pod.Namespace == metav1.NamespaceSystem &&
		pod.Annotations[corev1.MirrorPodAnnotationKey] != "" &&
		owner.Kind == "Node" && owner.UID == target.NodeUID && owner.Name == target.ServerName
}

func proveRemovalPod(pod *corev1.Pod, target replacementTarget) error {
	if !removalNodeAgent(pod, target) {
		return fmt.Errorf(
			"%w: application pods must be absent before automatic removal, including terminating pods",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	for _, volume := range pod.Spec.Volumes {
		err := proveRemovalVolume(pod, target, volume)
		if err != nil {
			return err
		}
	}

	return nil
}

func proveRemovalVolume(pod *corev1.Pod, target replacementTarget, volume corev1.Volume) error {
	switch {
	case volume.HostPath != nil:
		if !removalSystemPath(pod, target, volume) {
			return refusedRemovalHostPath(pod, target, volume)
		}
	case volume.EmptyDir != nil, volume.Secret != nil, volume.ConfigMap != nil,
		volume.Projected != nil, volume.DownwardAPI != nil:
		// Only proven node-agent/static pods reach here. These sources are
		// rebuilt by Kubernetes and carry no application persistence claim.
	default:
		return fmt.Errorf(
			"%w: target hosts an unqualified storage volume",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return nil
}

// Report only fixed categories so the refusal is useful in shared logs without
// disclosing the workload, node, or host path.
func refusedRemovalHostPath(pod *corev1.Pod, target replacementTarget, volume corev1.Volume) error {
	workload := "DaemonSet outside kube-system"

	switch {
	case removalMirrorPod(pod, target):
		workload = "control-plane static Pod"

		component, _ := strings.CutSuffix(pod.Name, "-"+target.ServerName)
		switch component {
		case "etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler":
			workload += " (" + component + ")"
		}
	case pod.Namespace == metav1.NamespaceSystem:
		workload = "kube-system DaemonSet"
	}

	mounted, writable := removalMountState(pod, volume.Name)

	use := "unmounted"

	switch {
	case writable:
		use = "writable"
	case mounted:
		use = "read-only"
	}

	clean := path.Clean(volume.HostPath.Path)
	class := "other host path"

	switch {
	case clean == "/var/log" || strings.HasPrefix(clean, "/var/log/"):
		class = "system logs"
	case clean == "/var/lib/kubelet" || strings.HasPrefix(clean, "/var/lib/kubelet/"):
		class = "kubelet state"
	}

	return fmt.Errorf(
		"%w: unqualified node-local hostPath on target (%s, %s, %s)",
		ErrControlPlaneScaleDownUnsafe, workload, use, class,
	)
}

// removalSystemPath accepts a hostPath only when its contents are rebuilt without the node's
// disk. Kernel and tmpfs paths are rebuilt on every boot. In kube-system, node-agent working
// directories are rebuilt from the cluster and may be written; host configuration and kubelet
// state may only be read, so an agent cannot keep its own state under them. Any namespace may
// read system logs. Every other path, and any other write, is refused.
// talosAPIServerAuditDir is where Talos writes kube-apiserver audit logs on a control plane.
const talosAPIServerAuditDir = "/var/log/audit/kube"

func removalSystemPath(pod *corev1.Pod, target replacementTarget, volume corev1.Volume) bool {
	clean := path.Clean(volume.HostPath.Path)
	within := func(prefix string) bool { return clean == prefix || strings.HasPrefix(clean, prefix+"/") }

	if slices.ContainsFunc([]string{"/proc", "/sys", "/run", "/var/run"}, within) {
		return true
	}

	mounted, writable := removalMountState(pod, volume.Name)

	if pod.Namespace == metav1.NamespaceSystem &&
		removalKubeSystemPath(pod, target, within, writable) {
		return true
	}

	return within("/var/log") && mounted && !writable
}

// removalKubeSystemPath reports whether a kube-system node agent or static Pod mounts a
// host path that is rebuilt with the node or holds only node-local data.
func removalKubeSystemPath(
	pod *corev1.Pod, target replacementTarget, within func(string) bool, writable bool,
) bool {
	if slices.ContainsFunc([]string{
		"/dev",
		"/opt/cni/bin",
		"/etc/cni/net.d",
		"/var/lib/cni",
		"/var/lib/cilium",
		"/var/lib/kubelet/plugins",
		"/var/lib/kubelet/plugins_registry",
		"/var/lib/kubelet/pods",
	}, within) {
		return true
	}

	// Talos mounts the kube-apiserver audit directory writable in its static Pod. That
	// audit history is node-local by design and is discarded with the removed server.
	if within(talosAPIServerAuditDir) && pod.Name == "kube-apiserver-"+target.ServerName &&
		removalMirrorPod(pod, target) {
		return true
	}

	if !writable && slices.ContainsFunc([]string{
		"/lib/modules",
		// Talos' built-in kube-proxy and Flannel mount these two from its read-only image.
		"/usr/lib/modules",
		"/etc/ssl/certs",
		"/var/lib/kubelet",
		"/system/config/kubernetes",
		"/system/secrets/kubernetes",
		"/var/etc/kubernetes",
		"/etc/kubernetes",
	}, within) {
		return true
	}

	return false
}

// removalMountState reports whether any container mounts the volume and whether any mount of
// it is writable.
func removalMountState(pod *corev1.Pod, volumeName string) (bool, bool) {
	mounts := []corev1.VolumeMount{}
	for _, container := range pod.Spec.Containers {
		mounts = append(mounts, container.VolumeMounts...)
	}

	for _, container := range pod.Spec.InitContainers {
		mounts = append(mounts, container.VolumeMounts...)
	}

	for _, container := range pod.Spec.EphemeralContainers {
		mounts = append(mounts, container.VolumeMounts...)
	}

	mounted, writable := false, false

	for _, mount := range mounts {
		if mount.Name == volumeName {
			mounted = true
			writable = writable || !mount.ReadOnly
		}
	}

	return mounted, writable
}

func proveNoRemovalStorageNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	// Discover the group before treating a missing resource as absence: a
	// present backend under an unsupported version is unknown, not clearance.
	groupBytes, err := clientset.CoreV1().RESTClient().Get().AbsPath("/apis/longhorn.io").DoRaw(ctx)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("discover storage membership API: %w", err)
	}

	var group metav1.APIGroup

	err = json.Unmarshal(groupBytes, &group)
	if err != nil {
		return fmt.Errorf("decode storage membership API: %w", err)
	}

	if !slices.ContainsFunc(group.Versions, func(version metav1.GroupVersionForDiscovery) bool {
		return version.GroupVersion == "longhorn.io/v1beta2"
	}) {
		return fmt.Errorf(
			"%w: storage membership version is unproven",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return proveRemovalStorageList(ctx, clientset, nodeName)
}

func proveRemovalStorageList(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	raw, err := clientset.CoreV1().
		RESTClient().
		Get().
		AbsPath("/apis/longhorn.io/v1beta2/nodes").
		DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("read storage membership: %w", err)
	}

	var list struct {
		Kind  string `json:"kind"`
		Items []struct {
			Metadata metav1.ObjectMeta `json:"metadata"`
		} `json:"items"`
	}

	err = json.Unmarshal(raw, &list)
	if err != nil {
		return fmt.Errorf("decode storage membership: %w", err)
	}

	if list.Kind != "NodeList" || list.Items == nil {
		return fmt.Errorf(
			"%w: storage membership response is incomplete",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	for _, node := range list.Items {
		if node.Metadata.Name == nodeName {
			return fmt.Errorf(
				"%w: target is a storage backend member",
				ErrControlPlaneScaleDownUnsafe,
			)
		}
	}

	return nil
}

// patchRemovalScheduling binds the scheduling write to one observed Node.
// To uncordon, require the exact version returned by this invocation's cordon.
func patchRemovalScheduling(
	ctx context.Context,
	clientset kubernetes.Interface,
	target replacementTarget,
	version string,
	unschedulable bool,
) (string, error) {
	if version == "" {
		return "", fmt.Errorf(
			"%w: Node scheduling state has no resource version",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	ctx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	type operation struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}

	const testOp = "test"

	operations := []operation{
		{Op: testOp, Path: "/metadata/uid", Value: target.NodeUID},
		{Op: testOp, Path: "/metadata/resourceVersion", Value: version},
	}
	if !unschedulable {
		operations = append(operations, operation{
			Op: testOp, Path: "/spec/unschedulable", Value: true,
		})
	}

	operations = append(operations, operation{
		Op: "add", Path: "/spec/unschedulable", Value: unschedulable,
	})

	patch, err := json.Marshal(operations)
	if err != nil {
		return "", fmt.Errorf("encode native scheduling change: %w", err)
	}

	current, err := clientset.CoreV1().
		Nodes().
		Patch(ctx, target.ServerName, types.JSONPatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return "", fmt.Errorf("change native scheduling state: %w", err)
	}

	if current.UID != target.NodeUID || current.Spec.Unschedulable != unschedulable ||
		current.ResourceVersion == "" {
		return "", fmt.Errorf(
			"%w: scheduling change did not bind the planned native identity",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return current.ResourceVersion, nil
}
