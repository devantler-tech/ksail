package vclusterprovisioner_test

import (
	"context"
	"errors"
	"testing"

	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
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

// The vCluster library leaves the namespace of a failed create behind.
func TestKubernetesProvisionerDeletesOnlyItsOwnLeftoverNamespace(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		labels map[string]string
		stays  bool
	}{
		"created by KSail":    {labels: kubernetesprovider.CommonLabels("dev")},
		"without labels":      {stays: true},
		"for another cluster": {labels: kubernetesprovider.CommonLabels("prod"), stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientset := fake.NewClientset(&corev1.Namespace{
				Name: vclusterprovisioner.NamespacePrefix + "dev", Labels: test.labels,
			})
			provisioner, err := vclusterprovisioner.NewKubernetesProvisioner(
				vclusterprovisioner.KubernetesProvisionerConfig{
					ClusterName: "dev", HostClientset: clientset,
					KubeconfigPath: t.TempDir() + "/config",
				},
			)
			require.NoError(t, err)

			require.NoError(t, provisioner.Delete(context.Background(), "dev"))

			namespaces, err := clientset.CoreV1().Namespaces().
				List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Equal(t, test.stays, len(namespaces.Items) == 1)
		})
	}
}
