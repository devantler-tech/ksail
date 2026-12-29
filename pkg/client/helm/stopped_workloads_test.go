package helm_test

import (
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	workloadNamespace = "kube-system"
	// workloadManifest names no namespace for the first two, as many charts do.
	workloadManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: server
spec:
  replicas: 1
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: agent
---
apiVersion: v1
kind: Service
metadata:
  name: server
`
	unsetReplicasManifest = `apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: store
  namespace: kube-system
`
)

var errClusterUnreadable = errors.New("the cluster cannot be read")

func workloadMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: workloadNamespace}
}

func liveDeployment(replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: workloadMeta("server"), Spec: appsv1.DeploymentSpec{Replicas: &replicas},
	}
}

func liveStatefulSet(replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: workloadMeta("store"), Spec: appsv1.StatefulSetSpec{Replicas: &replicas},
	}
}

func autoscalerOf(kind, name string) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: workloadMeta("scaler"),
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: kind, Name: name},
		},
	}
}

func TestStoppedWorkloads(t *testing.T) {
	t.Parallel()

	agent := &appsv1.DaemonSet{ObjectMeta: workloadMeta("agent")}

	for name, test := range map[string]struct {
		manifest string
		live     []runtime.Object
		want     []string
	}{
		"running, but not ready yet": {
			manifest: workloadManifest, live: []runtime.Object{liveDeployment(1), agent},
		},
		"both are gone": {
			manifest: workloadManifest, want: []string{"deployment/server", "daemonset/agent"},
		},
		"scaled to 0 by hand": {
			manifest: workloadManifest,
			live: []runtime.Object{
				liveDeployment(0), agent, autoscalerOf("Deployment", "other"),
			},
			want: []string{"deployment/server"},
		},
		"scaled to 0 by an autoscaler": {
			manifest: workloadManifest,
			live: []runtime.Object{
				liveDeployment(0), agent, autoscalerOf("Deployment", "server"),
			},
		},
		"the chart leaves the number open": {
			manifest: unsetReplicasManifest, live: []runtime.Object{liveStatefulSet(0)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stopped, err := helm.StoppedWorkloadsOf(
				t.Context(), fake.NewClientset(test.live...), test.manifest, workloadNamespace,
			)
			require.NoError(t, err)
			require.Equal(t, test.want, stopped)
		})
	}
}

func TestStoppedWorkloadsFailsWhenTheClusterCannotBeRead(t *testing.T) {
	t.Parallel()

	for _, resource := range []string{"deployments", "horizontalpodautoscalers"} {
		t.Run(resource, func(t *testing.T) {
			t.Parallel()

			clientset := fake.NewClientset(liveDeployment(0))
			clientset.PrependReactor("*", resource, func(k8stesting.Action) (
				bool, runtime.Object, error,
			) {
				return true, nil, errClusterUnreadable
			})

			_, err := helm.StoppedWorkloadsOf(
				t.Context(), clientset, workloadManifest, workloadNamespace,
			)
			require.ErrorIs(t, err, errClusterUnreadable)
		})
	}
}
