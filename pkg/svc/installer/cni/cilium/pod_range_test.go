package ciliuminstaller_test

import (
	"context"
	"fmt"
	"net/netip"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	ciliuminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/cni/cilium"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const podRangeKey = "ipam.operator.clusterPoolIPv4PodCIDRList"

func vcluster() driftCase {
	return driftCase{
		distribution: v1alpha1.DistributionVCluster,
		loadBalancer: v1alpha1.LoadBalancerDisabled,
	}
}

// vclusterReleaseWithPodRange returns the stored values of a VCluster release
// installed with the given pod range, or with none when podRange is nil (every
// release older than ksail#8474).
func vclusterReleaseWithPodRange(t *testing.T, podRange any) map[string]any {
	t.Helper()

	values := storedRenderedValues(t, newDriftInstaller(helm.NewMockInterface(t), vcluster()))
	delete(values, "ipam")

	if podRange != nil {
		values["ipam"] = map[string]any{
			"operator": map[string]any{"clusterPoolIPv4PodCIDRList": podRange},
		}
	}

	return values
}

// expectUpgradeWithPodRange expects one install whose pod range is want, or
// whose values carry none when want is empty.
func expectUpgradeWithPodRange(client *helm.MockInterface, want string) {
	client.EXPECT().AddRepository(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	client.EXPECT().
		InstallOrUpgradeChart(
			mock.Anything,
			mock.MatchedBy(func(spec *helm.ChartSpec) bool {
				got, found := spec.SetJSONVals[podRangeKey]

				return got == want && found == (want != "")
			}),
		).
		Return(nil, nil)
}

func newVClusterInstaller(client helm.Interface) *ciliuminstaller.Installer {
	installer := newDriftInstaller(client, vcluster())
	installer.SetGatewayAPICRDInstaller(func(context.Context) error { return nil })
	installer.SetAPIServerCheckerForTest(func(context.Context) error { return nil })

	return installer
}

// TestPodRange_NewVClusterAvoidsHostResolvers replays ksail#8474: with the
// chart's default range the only node gets 10.0.0.0/24, so a pod cannot reach
// the DNS server 10.0.0.2 of an AWS-hosted machine.
func TestPodRange_NewVClusterAvoidsHostResolvers(t *testing.T) {
	t.Parallel()

	rendered := storedRenderedValues(t, newDriftInstaller(helm.NewMockInterface(t), vcluster()))

	ranges, found, err := unstructured.NestedStringSlice(
		rendered, "ipam", "operator", "clusterPoolIPv4PodCIDRList",
	)
	require.NoError(t, err)
	require.True(t, found, "a new VCluster release must set its pod range")
	require.Len(t, ranges, 1)

	podRange, err := netip.ParsePrefix(ranges[0])
	require.NoError(t, err)

	for name, taken := range map[string]string{
		"the AWS resolver":          "10.0.0.2/32",
		"a common host pod range":   "10.244.0.0/16",
		"the K3s pod range":         "10.42.0.0/16",
		"host and KSail services":   "10.96.0.0/12",
		"the nested pod range":      v1alpha1.DefaultKubernetesPodCIDR,
		"the nested service range":  "10.128.0.0/16",
		"Docker's own address pool": "172.16.0.0/12",
	} {
		assert.False(t, podRange.Overlaps(netip.MustParsePrefix(taken)), name)
	}
}

// TestPodRange_OtherDistributionsKeepTheirs is the control: only VCluster changes.
func TestPodRange_OtherDistributionsKeepTheirs(t *testing.T) {
	t.Parallel()

	for _, distribution := range []v1alpha1.Distribution{
		v1alpha1.DistributionVanilla, v1alpha1.DistributionK3s, v1alpha1.DistributionTalos,
	} {
		rendered := storedRenderedValues(t, newDriftInstaller(
			helm.NewMockInterface(t), driftCase{distribution: distribution},
		))

		_, found, err := unstructured.NestedFieldNoCopy(
			rendered, "ipam", "operator", "clusterPoolIPv4PodCIDRList",
		)
		require.NoError(t, err)
		assert.False(t, found, distribution)
	}
}

func TestPodRange_InstallSetsItOnANewRelease(t *testing.T) {
	t.Parallel()

	client := helm.NewMockInterface(t)
	client.EXPECT().
		GetReleaseStorageLabels(mock.Anything, "cilium", "kube-system").
		Return(nil, nil)
	client.EXPECT().
		GetReleaseValues(mock.Anything, "cilium", "kube-system").
		Return(nil, fmt.Errorf("wrapped: %w", helm.ErrReleaseNotFound))
	expectUpgradeWithPodRange(client, `["10.65.0.0/16"]`)

	require.NoError(t, newVClusterInstaller(client).Install(context.Background()))
}

// TestPodRange_ExistingReleaseKeepsItsOwn proves neither an upgrade nor the
// drift check moves a running VCluster to another pod range, which Cilium does
// not support.
func TestPodRange_ExistingReleaseKeepsItsOwn(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		deployed any
		want     string
	}{
		"installed without a range":    {deployed: nil, want: ""},
		"installed with today's range": {deployed: []any{"10.65.0.0/16"}, want: `["10.65.0.0/16"]`},
		"installed with another range": {deployed: []any{"10.0.0.0/8"}, want: `["10.0.0.0/8"]`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			deployed := vclusterReleaseWithPodRange(t, test.deployed)

			client := helm.NewMockInterface(t)
			expectDeployedRelease(client, deployed)

			drifted, err := newVClusterInstaller(client).ValuesDrifted(context.Background())
			require.NoError(t, err)
			assert.False(t, drifted, "the pod range alone must not report drift")

			client = helm.NewMockInterface(t)
			// No ReleaseExists answer: it would be false for a release whose last
			// upgrade failed, and that cluster must keep its range too.
			client.EXPECT().
				GetReleaseStorageLabels(mock.Anything, "cilium", "kube-system").
				Return(map[string]string{"owner": "helm"}, nil)
			client.EXPECT().
				GetReleaseValues(mock.Anything, "cilium", "kube-system").
				Return(deployed, nil)
			expectUpgradeWithPodRange(client, test.want)

			require.NoError(t, newVClusterInstaller(client).Install(context.Background()))
		})
	}
}

// TestPodRange_OtherDriftIsStillReported proves keeping the range hides nothing else.
func TestPodRange_OtherDriftIsStillReported(t *testing.T) {
	t.Parallel()

	deployed := vclusterReleaseWithPodRange(t, nil)
	delete(deployed, "gatewayAPI")

	client := helm.NewMockInterface(t)
	expectDeployedRelease(client, deployed)

	drifted, err := newVClusterInstaller(client).ValuesDrifted(context.Background())
	require.NoError(t, err)
	assert.True(t, drifted)
}

// TestPodRange_UnreadableReleaseStopsTheInstall never guesses the range of a
// release it could not read: a wrong guess would move a running cluster.
func TestPodRange_UnreadableReleaseStopsTheInstall(t *testing.T) {
	t.Parallel()

	for name, expect := range map[string]func(*helm.MockInterface){
		"values": func(client *helm.MockInterface) {
			client.EXPECT().
				GetReleaseValues(mock.Anything, "cilium", "kube-system").
				Return(nil, errReleaseUnreadable)
		},
		"shape": func(client *helm.MockInterface) {
			client.EXPECT().
				GetReleaseValues(mock.Anything, "cilium", "kube-system").
				Return(map[string]any{"ipam": "not a map"}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := helm.NewMockInterface(t)
			client.EXPECT().
				GetReleaseStorageLabels(mock.Anything, "cilium", "kube-system").
				Return(nil, nil)
			expect(client)

			require.Error(t, newVClusterInstaller(client).Install(context.Background()))
			client.AssertNotCalled(t, "InstallOrUpgradeChart", mock.Anything, mock.Anything)
		})
	}
}
