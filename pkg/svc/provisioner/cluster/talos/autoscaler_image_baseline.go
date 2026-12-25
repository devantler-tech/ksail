package talosprovisioner

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const autoscalerImagePendingAnnotation = "ksail.io/autoscaler-image-rollout-pending"

var errAutoscalerImageBaselineChanged = errors.New(
	"autoscaler image baseline changed during convergence",
)

var errAutoscalerSnapshotImageUnavailable = errors.New("autoscaler snapshot image is unavailable")

// readAutoscalerConfigSecret returns the saved autoscaler settings, or an empty Secret when none
// are saved yet.
func readAutoscalerConfigSecret(
	ctx context.Context,
	clientset kubernetes.Interface,
) (*corev1.Secret, error) {
	secret, err := clientset.CoreV1().Secrets(autoscalerConfigSecretNamespace).
		Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &corev1.Secret{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("checking pending autoscaler rollout: %w", err)
	}

	return secret, nil
}

// hasPendingAutoscalerRollout reports whether an earlier update stopped before every
// autoscaler server had the new boot image or was replaced.
func hasPendingAutoscalerRollout(
	ctx context.Context,
	clientset kubernetes.Interface,
) (bool, error) {
	secret, err := readAutoscalerConfigSecret(ctx, clientset)
	if err != nil {
		return false, err
	}

	_, pending := secret.Annotations[autoscalerImagePendingAnnotation]

	return pending || hasPendingAutoscalerRecycle(secret), nil
}

// Activate the saved template independently of worker count. Even a zero-capacity
// pool must not acknowledge a template while a present autoscaler still runs an old
// Deployment generation. A missing Deployment reads the current Secret on install.
func (p *Provisioner) activateAutoscalerTemplate(ctx context.Context, restart bool) error {
	clientset, err := p.newSecretKubeclient("pending autoscaler template activation")
	if err != nil {
		return err
	}

	if restart {
		err = p.restartAutoscalerAfterConfigChange(ctx, clientset)
		if err != nil {
			return err
		}
	}

	return p.waitForAutoscalerRollout(ctx, clientset)
}

func autoscalerImageChanged(changed, pending bool, previousImage, desiredImage string) bool {
	return pending || (changed && previousImage != "" && previousImage != desiredImage)
}

// mergeAutoscalerSecretData records pending image convergence in the same Secret
// update as the desired boot image. Saving the new template alone cannot prove
// that running nodes adopted it; a failed restart or recycle must survive a fresh
// invocation whose Secret and static-node diff are already unchanged.
//
// A change that only new servers can adopt marks every existing server for replacement. The
// caller says so when it classified the change (needsNewServers), and the saved and the new
// template are compared as well: an update can save the template before it classifies the
// change, or stop after the other nodes adopted it, and then nothing else tells.
// A new boot image marks them too while such work is unfinished: the servers the earlier
// attempt created then have the wrong image.
func mergeAutoscalerSecretData(
	secret *corev1.Secret,
	desiredData map[string][]byte,
	needsNewServers bool,
) bool {
	previousImage, previousErr := snapshotImageIDFromSecret(secret)
	previousNodes := installedAutoscalerNodeConfigs(secret)
	unfinished := hasPendingAutoscalerRecycle(secret)

	if !k8s.MergeSecretData(secret, desiredData) {
		return false
	}

	desiredImage, desiredErr := snapshotImageIDFromSecret(secret)
	imageChanged := previousErr == nil && desiredErr == nil && previousImage != desiredImage

	if needsNewServers || (imageChanged && unfinished) || autoscalerTemplateNeedsNewServers(
		previousNodes, installedAutoscalerNodeConfigs(secret), unfinished,
	) {
		markAutoscalerRecycle(secret)
	}

	if imageChanged {
		if secret.Annotations == nil {
			secret.Annotations = make(map[string]string)
		}

		secret.Annotations[autoscalerImagePendingAnnotation] = desiredImage
	}

	return true
}

// completeAutoscalerImageBaseline acknowledges successful node convergence. A
// concurrent desired-image change is left pending and fails this invocation;
// unrelated Secret data and annotations are preserved by the conflict retry.
func (p *Provisioner) completeAutoscalerImageBaseline(ctx context.Context, imageID string) error {
	kubeclient, err := p.newSecretKubeclient("autoscaler image convergence")
	if err != nil {
		return err
	}

	return acknowledgeAutoscalerImage(
		ctx, kubeclient.CoreV1().Secrets(autoscalerConfigSecretNamespace), imageID,
	)
}

func acknowledgeAutoscalerImage(
	ctx context.Context,
	secrets corev1client.SecretInterface,
	imageID string,
) error {
	err := k8s.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, getErr := secrets.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("reading converged autoscaler Secret: %w", getErr)
		}

		currentImage, decodeErr := snapshotImageIDFromSecret(secret)
		if decodeErr != nil {
			return decodeErr
		}

		pendingImage, pending := secret.Annotations[autoscalerImagePendingAnnotation]
		if currentImage != imageID || (pending && pendingImage != imageID) {
			return errAutoscalerImageBaselineChanged
		}

		if !pending {
			return nil
		}

		delete(secret.Annotations, autoscalerImagePendingAnnotation)

		_, updateErr := secrets.Update(ctx, secret, metav1.UpdateOptions{})
		if updateErr != nil {
			return fmt.Errorf("clearing pending autoscaler image rollout: %w", updateErr)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("acknowledging autoscaler image convergence: %w", err)
	}

	return nil
}
