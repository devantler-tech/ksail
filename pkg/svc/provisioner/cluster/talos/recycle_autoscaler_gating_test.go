package talosprovisioner_test

import (
	"context"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// inPlaceDiff returns a diff carrying only an in-place change — the common config
// drift case that must NOT recycle autoscaler nodes.
func inPlaceDiff() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field:    "machine.config",
		Category: clusterupdate.ChangeCategoryInPlace,
	})

	return diff
}

// serverTypeDiff returns a diff carrying one rolling server-type change for the
// given field. It replaces only KSail-owned servers, so it must NOT recycle
// autoscaler nodes.
func serverTypeDiff(field string) *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.RollingRecreate = append(diff.RollingRecreate, clusterupdate.Change{
		Field:    field,
		OldValue: "cx33",
		NewValue: "cx43",
		Category: clusterupdate.ChangeCategoryRollingRecreate,
	})

	return diff
}

func TestAutoscalerRecycleRequired(t *testing.T) {
	t.Parallel()

	rebootDiff := clusterupdate.NewEmptyUpdateResult()
	rebootDiff.RebootRequired = append(rebootDiff.RebootRequired, clusterupdate.Change{})

	wipeDiff := clusterupdate.NewEmptyUpdateResult()
	wipeDiff.WipeRequired = append(wipeDiff.WipeRequired, clusterupdate.Change{})

	recreateDiff := clusterupdate.NewEmptyUpdateResult()
	recreateDiff.RecreateRequired = append(recreateDiff.RecreateRequired, clusterupdate.Change{})

	rollingDiff := clusterupdate.NewEmptyUpdateResult()
	rollingDiff.RollingRecreate = append(rollingDiff.RollingRecreate, clusterupdate.Change{})

	controlPlaneTypeDiff := serverTypeDiff("provider.hetzner.controlPlaneServerType")
	workerTypeDiff := serverTypeDiff("provider.hetzner.workerServerType")

	mixedRollingDiff := serverTypeDiff("provider.hetzner.controlPlaneServerType")
	mixedRollingDiff.RollingRecreate = append(
		mixedRollingDiff.RollingRecreate,
		clusterupdate.Change{},
	)

	tests := []struct {
		name         string
		diff         *clusterupdate.UpdateResult
		imageChanged bool
		want         bool
	}{
		{"in-place only does not recycle", inPlaceDiff(), false, false},
		{"boot image change forces recycle", inPlaceDiff(), true, true},
		{"reboot-required does not recycle", rebootDiff, false, false},
		{"reboot-required with image change recycles", rebootDiff, true, true},
		{"wipe-required recycles", wipeDiff, false, true},
		{"recreate-required recycles", recreateDiff, false, true},
		{"rolling-recreate recycles", rollingDiff, false, true},
		{"control-plane server type does not recycle", controlPlaneTypeDiff, false, false},
		{"worker server type does not recycle", workerTypeDiff, false, false},
		{"server type beside another rolling change recycles", mixedRollingDiff, false, true},
		{"control-plane server type with image change recycles", controlPlaneTypeDiff, true, true},
		{"nil diff without image change does not recycle", nil, false, false},
		{"nil diff with image change recycles", nil, true, true},
		{"empty diff does not recycle", clusterupdate.NewEmptyUpdateResult(), false, false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := talosprovisioner.AutoscalerRecycleRequiredForTest(
				testCase.diff, testCase.imageChanged,
			)
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestSnapshotImageIDFromSecret_RoundTrip(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset()
	snapshotID := "987654321"

	_, err := talosprovisioner.ApplyAutoscalerConfigSecret(
		context.Background(),
		clientset,
		snapshotID,
		singlePoolConfig([]byte("machine:\n  type: worker\n")),
	)
	require.NoError(t, err)

	secret, err := clientset.CoreV1().Secrets("kube-system").Get(
		context.Background(), "cluster-autoscaler-config", metav1.GetOptions{},
	)
	require.NoError(t, err)

	actualID, err := talosprovisioner.SnapshotImageIDFromSecretForTest(secret)
	require.NoError(t, err)
	assert.Equal(t, snapshotID, actualID)
}

func TestSnapshotImageIDFromSecret_RejectsUnreadable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		secret *corev1.Secret
	}{
		{"nil data", &corev1.Secret{}},
		{
			"missing key",
			&corev1.Secret{Data: map[string][]byte{"other": []byte("x")}},
		},
		{
			"incomplete legacy baseline",
			&corev1.Secret{Data: map[string][]byte{"hcloud_image": []byte("1")}},
		},
		{
			"empty modern key must not fall back to legacy",
			&corev1.Secret{Data: map[string][]byte{
				clusterConfigSecretKey: nil,
				"hcloud_image":         []byte("1"),
				"hcloud_cloud_init":    []byte("legacy-config"),
			}},
		},
		{
			"invalid base64",
			&corev1.Secret{Data: map[string][]byte{
				clusterConfigSecretKey: []byte("not base64!!"),
				"hcloud_image":         []byte("1"),
				"hcloud_cloud_init":    []byte("legacy-config"),
			}},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actualID, err := talosprovisioner.SnapshotImageIDFromSecretForTest(testCase.secret)
			require.Error(t, err)
			assert.Empty(t, actualID)
		})
	}
}

func TestCurrentAutoscalerSnapshotImageID_NoKubeconfigReturnsError(t *testing.T) {
	t.Parallel()

	prov := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

	actualID, err := prov.CurrentAutoscalerSnapshotImageIDForTest(context.Background())
	require.Error(t, err)
	assert.Empty(t, actualID)
}

func TestApplyInPlaceToAutoscalerNodes_NoopWhenNotHetzner(t *testing.T) {
	t.Parallel()

	prov := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

	err := prov.ApplyInPlaceToAutoscalerNodesForTest(
		context.Background(), "test-cluster", clusterupdate.NewEmptyUpdateResult(),
	)
	require.NoError(t, err)
}

func TestApplyInPlaceToAutoscalerNodes_NoopWhenAutoscalerDisabled(t *testing.T) {
	t.Parallel()

	prov := talosprovisioner.NewProvisioner(nil, nil).
		WithLogWriter(io.Discard).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled:   false,
			AutoscalerNodePoolNames: []string{"pool-a"},
		})

	err := prov.ApplyInPlaceToAutoscalerNodesForTest(
		context.Background(), "test-cluster", clusterupdate.NewEmptyUpdateResult(),
	)
	require.NoError(t, err)
}
