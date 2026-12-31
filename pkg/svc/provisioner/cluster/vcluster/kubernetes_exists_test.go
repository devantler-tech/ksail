package vclusterprovisioner_test

import (
	"context"
	"errors"
	"testing"

	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var errHostUnavailable = errors.New("host cluster unavailable")

func TestKubernetesProvisionerExists(t *testing.T) {
	t.Parallel()

	const namespace = vclusterprovisioner.NamespacePrefix + "dev"

	meta := metav1.ObjectMeta{
		Name: "dev", Namespace: namespace,
		Labels: map[string]string{"app": "vcluster", "release": "dev"},
	}
	host := &corev1.Namespace{Name: namespace}

	for name, test := range map[string]struct {
		objects []runtime.Object
		// fails is the resource that the host cluster does not list.
		fails string
		want  bool
	}{
		"no namespace":      {},
		"empty namespace":   {objects: []runtime.Object{host}},
		"as a stateful set": {objects: []runtime.Object{host, &appsv1.StatefulSet{ObjectMeta: meta}}, want: true},
		"as a deployment":   {objects: []runtime.Object{host, &appsv1.Deployment{ObjectMeta: meta}}, want: true},
		"stateful set that cannot be listed": {
			objects: []runtime.Object{host, &appsv1.StatefulSet{ObjectMeta: meta}},
			fails:   "statefulsets",
		},
		"deployment that cannot be listed": {
			objects: []runtime.Object{host, &appsv1.Deployment{ObjectMeta: meta}},
			fails:   "deployments",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientset := fake.NewClientset(test.objects...)

			if test.fails != "" {
				clientset.PrependReactor("list", test.fails,
					func(clienttesting.Action) (bool, runtime.Object, error) {
						return true, nil, errHostUnavailable
					})
			}

			provisioner, err := vclusterprovisioner.NewKubernetesProvisioner(
				vclusterprovisioner.KubernetesProvisionerConfig{
					ClusterName: "dev", HostClientset: clientset,
					KubeconfigPath: t.TempDir() + "/config",
				},
			)
			require.NoError(t, err)

			exists, err := provisioner.Exists(context.Background(), "dev")
			if test.fails != "" {
				require.ErrorIs(t, err, errHostUnavailable)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, test.want, exists)
		})
	}
}
