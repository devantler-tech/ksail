package helm

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

const (
	appsGroup       = "apps"
	kindDeployment  = "Deployment"
	kindStatefulSet = "StatefulSet"
	kindDaemonSet   = "DaemonSet"
)

// StoppedWorkloads returns the workloads that the latest record of the release runs, but the
// cluster does not: those that are gone, and those that somebody scaled to 0. Helm's record alone
// does not show either. A workload that is only slow to start is not stopped, and neither is one
// that an autoscaler scales.
func (c *Client) StoppedWorkloads(
	ctx context.Context, releaseName, namespace string,
) ([]string, error) {
	return retryDroppedRead(ctx, func() ([]string, error) {
		// Each attempt gets its own deadline, so a retry never starts with an expired one.
		readCtx, cancel := context.WithTimeout(ctx, releaseManifestReadTimeout)
		defer cancel()

		config, err := c.settings.RESTClientGetter().ToRESTConfig()
		if err != nil {
			return nil, fmt.Errorf("get REST config for the workloads of a release: %w", err)
		}

		records, err := releaseRecords(readCtx, config, releaseName, namespace)
		if err != nil {
			return nil, err
		}

		declared, err := manifestObjects(records[0].Manifest)
		if err != nil {
			return nil, err
		}

		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			return nil, fmt.Errorf("create client for the workloads of a release: %w", err)
		}

		return stoppedWorkloads(readCtx, clientset, declared, namespace)
	})
}

// stoppedWorkloads compares the declared workloads with the cluster.
func stoppedWorkloads(
	ctx context.Context,
	clientset kubernetes.Interface,
	declared []*unstructured.Unstructured,
	releaseNamespace string,
) ([]string, error) {
	var stopped []string

	for _, object := range declared {
		if object.GroupVersionKind().Group != appsGroup {
			continue
		}

		if object.GetNamespace() == "" {
			object = object.DeepCopy()
			object.SetNamespace(releaseNamespace)
		}

		isStopped, err := workloadStopped(ctx, clientset, object)
		if err != nil {
			return nil, err
		}

		if isStopped {
			stopped = append(stopped, strings.ToLower(object.GetKind())+"/"+object.GetName())
		}
	}

	return stopped, nil
}

// workloadStopped reports whether the declared workload is gone or was scaled to 0.
func workloadStopped(
	ctx context.Context, clientset kubernetes.Interface, declared *unstructured.Unstructured,
) (bool, error) {
	replicas, known, err := liveReplicas(ctx, clientset, declared)
	if apierrors.IsNotFound(err) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf(
			"read %s %q: %w", declared.GetKind(), declared.GetName(), err,
		)
	}

	if !known || replicas > 0 || !declaresReplicas(declared) {
		return false, nil
	}

	scaled, err := isAutoscaled(ctx, clientset, declared)

	return !scaled, err
}

// liveReplicas reads how many replicas the cluster is asked to run. The boolean is false for a
// kind that has no such number.
func liveReplicas(
	ctx context.Context, clientset kubernetes.Interface, declared *unstructured.Unstructured,
) (int32, bool, error) {
	var (
		replicas *int32
		err      error
	)

	name, namespace, options := declared.GetName(), declared.GetNamespace(), metav1.GetOptions{}

	switch declared.GetKind() {
	case kindDeployment:
		live, getErr := clientset.AppsV1().Deployments(namespace).Get(ctx, name, options)

		err = getErr
		if err == nil {
			replicas = live.Spec.Replicas
		}
	case kindStatefulSet:
		live, getErr := clientset.AppsV1().StatefulSets(namespace).Get(ctx, name, options)

		err = getErr
		if err == nil {
			replicas = live.Spec.Replicas
		}
	case kindDaemonSet:
		_, err = clientset.AppsV1().DaemonSets(namespace).Get(ctx, name, options)
	}

	if err != nil || replicas == nil {
		return 0, false, err //nolint:wrapcheck // the caller names the workload
	}

	return *replicas, true, nil
}

// declaresReplicas reports whether the chart itself sets a number of replicas above 0. Without
// one, an upgrade would leave the live number as it is.
func declaresReplicas(declared *unstructured.Unstructured) bool {
	value, found, err := unstructured.NestedFieldNoCopy(declared.Object, "spec", "replicas")
	if err != nil || !found {
		return false
	}

	switch replicas := value.(type) {
	case int64:
		return replicas > 0
	case float64:
		return replicas > 0
	default:
		return false
	}
}

// isAutoscaled reports whether a HorizontalPodAutoscaler scales the workload. KEDA, which can
// scale to 0, makes one as well.
func isAutoscaled(
	ctx context.Context, clientset kubernetes.Interface, declared *unstructured.Unstructured,
) (bool, error) {
	autoscalers, err := clientset.AutoscalingV2().
		HorizontalPodAutoscalers(declared.GetNamespace()).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list the autoscalers of %q: %w", declared.GetName(), err)
	}

	for _, autoscaler := range autoscalers.Items {
		target := autoscaler.Spec.ScaleTargetRef
		if target.Kind == declared.GetKind() && target.Name == declared.GetName() {
			return true, nil
		}
	}

	return false, nil
}
