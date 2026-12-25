package talosprovisioner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// removalCordonAnnotation marks a cordon as belonging to one removal attempt. Kubernetes
// changes a Node on its own right after a cordon, by adding the unschedulable taint, and on
// every status report, so the Node's version cannot prove who cordoned it.
const removalCordonAnnotation = "ksail.devantler.tech/control-plane-removal-attempt"

var errRemovalCordonConflict = errors.New("native target changed during the scheduling write")

// cordon returns the mark of the cordon this attempt placed, or no mark when the Node was
// already cordoned by someone else.
func (removal *controlPlaneRemoval) cordon(ctx context.Context) (string, error) {
	mark := rand.Text()
	owned := false

	err := removal.writeScheduling(ctx, func(node *corev1.Node) ([]removalPatch, error) {
		if node.Spec.Unschedulable {
			// Ours only when a write whose answer was refused had landed after all.
			owned = node.Annotations[removalCordonAnnotation] == mark

			return nil, nil
		}

		owned = true

		return cordonPatch(node, mark), nil
	})
	if err != nil {
		// A write was sent and its outcome never read back, so it may have landed.
		removal.cordonUncertain = owned && !errors.Is(err, ErrControlPlaneScaleDownUnsafe)

		return "", fmt.Errorf("cordon native identity: %w", err)
	}

	if !owned {
		return "", nil
	}

	return mark, nil
}

// uncordon releases the cordon only while the same Node still carries this attempt's mark.
func (removal *controlPlaneRemoval) uncordon(ctx context.Context) error {
	return removal.writeScheduling(ctx, func(node *corev1.Node) ([]removalPatch, error) {
		mark, marked := node.Annotations[removalCordonAnnotation]
		if !node.Spec.Unschedulable && !marked {
			return nil, nil // Already undone, for example by a write whose answer was refused.
		}

		if !node.Spec.Unschedulable || mark != removal.cordonMark {
			return nil, fmt.Errorf(
				"%w: the cordon no longer belongs to this removal",
				ErrControlPlaneScaleDownUnsafe,
			)
		}

		return uncordonPatch(), nil
	})
}

// writeScheduling applies a scheduling change to the exact version of the Node it was decided
// on, and decides again when the Node changed in between.
func (removal *controlPlaneRemoval) writeScheduling(
	ctx context.Context,
	decide func(*corev1.Node) ([]removalPatch, error),
) error {
	ctx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	target := removal.state.target

	const attempts = 5

	var err error

	for range attempts {
		var node *corev1.Node

		node, err = removal.clientset.CoreV1().Nodes().Get(
			ctx, target.ServerName, metav1.GetOptions{},
		)
		if err != nil {
			return fmt.Errorf("read native scheduling state: %w", err)
		}

		if node.UID != target.NodeUID || node.ResourceVersion == "" {
			return fmt.Errorf(
				"%w: scheduling change did not bind the planned native identity",
				ErrControlPlaneScaleDownUnsafe,
			)
		}

		var change []removalPatch

		change, err = decide(node)
		if err != nil || len(change) == 0 {
			return err
		}

		err = patchRemovalNode(ctx, removal.clientset, node, change)
		if !errors.Is(err, errRemovalCordonConflict) {
			return err
		}
	}

	return err
}

type removalPatch struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

const (
	removalPatchAdd           = "add"
	removalAnnotationsPath    = "/metadata/annotations"
	removalUnschedulablePath  = "/spec/unschedulable"
	removalResourceVersionRef = "/metadata/resourceVersion"
)

func removalAnnotationPath() string {
	return removalAnnotationsPath + "/" + strings.ReplaceAll(removalCordonAnnotation, "/", "~1")
}

func cordonPatch(node *corev1.Node, mark string) []removalPatch {
	change := []removalPatch{}
	if node.Annotations == nil {
		change = append(change, removalPatch{
			Op: removalPatchAdd, Path: removalAnnotationsPath, Value: map[string]string{},
		})
	}

	return append(
		change,
		removalPatch{Op: removalPatchAdd, Path: removalAnnotationPath(), Value: mark},
		removalPatch{Op: removalPatchAdd, Path: removalUnschedulablePath, Value: true},
	)
}

func uncordonPatch() []removalPatch {
	return []removalPatch{
		{Op: "remove", Path: removalAnnotationPath()},
		{Op: removalPatchAdd, Path: removalUnschedulablePath, Value: false},
	}
}

func patchRemovalNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	node *corev1.Node,
	change []removalPatch,
) error {
	const testOp = "test"

	patch, err := json.Marshal(append([]removalPatch{
		{Op: testOp, Path: "/metadata/uid", Value: node.UID},
		{Op: testOp, Path: removalResourceVersionRef, Value: node.ResourceVersion},
	}, change...))
	if err != nil {
		return fmt.Errorf("encode native scheduling change: %w", err)
	}

	_, err = clientset.CoreV1().
		Nodes().
		Patch(ctx, node.Name, types.JSONPatchType, patch, metav1.PatchOptions{})

	// The API server reports a failed "test" operation as an invalid request (422) and a
	// version that moved while it was writing as a conflict (409). The client may resend a
	// request by itself, so an earlier copy can have landed: the caller reads the Node again.
	if apierrors.IsConflict(err) || apierrors.IsInvalid(err) {
		return fmt.Errorf("%w: %w", errRemovalCordonConflict, err)
	}

	if err != nil {
		return fmt.Errorf("change native scheduling state: %w", err)
	}

	return nil
}
