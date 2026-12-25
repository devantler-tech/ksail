//go:build !windows

package lifecycle_test

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// newHetznerHostClient serves a Hetzner host with one owned namespace per name.
func newHetznerHostClient(t *testing.T, namespaces ...string) *fake.Clientset {
	t.Helper()

	node := &corev1.Node{Spec: corev1.NodeSpec{ProviderID: "hcloud://42"}}
	node.Name = "fixture-node"

	objects := make([]runtime.Object, 0, 1+2*len(namespaces))
	objects = append(objects, node)

	for _, name := range namespaces {
		owned := &corev1.Namespace{}
		owned.Name = name
		owned.UID = "owned-id"
		owned.Labels = map[string]string{"ksail.io/managed-by": "ksail", "ksail.io/cluster": "demo"}
		// A managed Service without a reserved port needs no Hetzner credential.
		service := &corev1.Service{}
		service.Name = kubernetesprovider.APIServiceName
		service.Namespace = name
		service.UID = "service-id"
		service.Labels = kubernetesprovider.CommonLabels("demo")
		objects = append(objects, owned, service)
	}

	client := fake.NewSimpleClientset(objects...)
	client.PrependReactor("create", "leases",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			lease, ok := create.GetObject().(*coordinationv1.Lease)
			require.True(t, ok)

			lease.UID = "lease-id"
			lease.ResourceVersion = "1"

			return false, nil, nil
		})

	return client
}

// An interrupt while one namespace is deleted must not be followed by the next deletion.
func TestKubernetesCleanupStopsAtInterrupt(t *testing.T) {
	t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

	client := newHetznerHostClient(t, "ksail-demo", "vcluster-demo")
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(interrupted) })

	client.PrependReactor("delete", "namespaces",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
			<-interrupted
			// KSail's own handler runs beside this one.
			time.Sleep(100 * time.Millisecond)

			return false, nil, nil
		})

	provisioner := lifecycle.NewKubernetesCleanupProvisionerForTest(
		client, "demo", filepath.Join(t.TempDir(), "kubeconfig"),
	)

	require.ErrorContains(t, provisioner.Delete(t.Context(), "demo"), "interrupted")

	_, err := client.CoreV1().Namespaces().Get(t.Context(), "ksail-demo", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = client.CoreV1().Namespaces().Get(t.Context(), "vcluster-demo", metav1.GetOptions{})
	require.NoError(t, err, "the second namespace must stay")

	leases, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).
		List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, leases.Items)
}
