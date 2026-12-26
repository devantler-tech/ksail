package talosprovisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const removalFixtureTarget = "fixture-control-plane-1"

// failsRead answers a limited number of reads with a failure, as a provider or API that is
// briefly unavailable does. The status is one no client retries on its own.
func (fixture *removalFixture) failsRead(request *http.Request) bool {
	if request.Method != http.MethodGet {
		return false
	}

	if len(fixture.deleted) > 0 && fixture.failReadsAfterDelete > 0 {
		fixture.failReadsAfterDelete--

		return true
	}

	if len(fixture.leaves) > 0 && fixture.failReadsAfterLeave > 0 {
		fixture.failReadsAfterLeave--

		return true
	}

	return false
}

// hangs accepts a request after the leave, or after the server deletion, and never answers it.
func (fixture *removalFixture) hangs(request *http.Request) bool {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()

	key := request.Method + " " + request.URL.Path
	if len(fixture.leaves) == 0 || fixture.hangingRequests[key] == 0 ||
		(fixture.hangsAfterDeletion && len(fixture.deleted) == 0) {
		return false
	}

	fixture.hangingRequests[key]--

	return true
}

func (fixture *removalFixture) changeNodeBeforeCordon(node *corev1.Node) {
	if fixture.conflictsBeforeCordon > 0 {
		fixture.conflictsBeforeCordon--

		bumpNodeVersion(node)
	}

	if fixture.foreignCordonOnWrite {
		fixture.foreignCordonOnWrite = false
		node.Spec.Unschedulable = true

		bumpNodeVersion(node)
	}
}

// changeNodeAfterCordon models the node lifecycle controller, which answers every scheduling
// change by adding or removing the unschedulable taint.
func (fixture *removalFixture) changeNodeAfterCordon(node *corev1.Node) {
	if !fixture.taintsOnCordon {
		return
	}

	node.Spec.Taints = nil
	if node.Spec.Unschedulable {
		node.Spec.Taints = []corev1.Taint{
			{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule},
		}
	}

	bumpNodeVersion(node)
}

func (fixture *removalFixture) changeNodeOnVolumeRead(node *corev1.Node) {
	if fixture.changeNodeAfterRecord {
		node.ResourceVersion = "99"
	}

	if fixture.stealsCordon {
		node.Annotations[removalCordonAnnotation] = "other"
	}
}

func bumpNodeVersion(node *corev1.Node) {
	version, _ := strconv.Atoi(node.ResourceVersion)
	node.ResourceVersion = strconv.Itoa(version + 1)
}

func applyRemovalPatch(operations []removalPatchOperation, node *corev1.Node) error {
	annotation := strings.ReplaceAll(removalCordonAnnotation, "/", "~1")

	for _, operation := range operations {
		var err error

		switch operation.Op + " " + operation.Path {
		case "add /spec/unschedulable":
			err = json.Unmarshal(operation.Value, &node.Spec.Unschedulable)
		case "add /metadata/annotations":
			node.Annotations = map[string]string{}
		case "add /metadata/annotations/" + annotation:
			var mark string

			err = json.Unmarshal(operation.Value, &mark)
			node.Annotations[removalCordonAnnotation] = mark
		case "remove /metadata/annotations/" + annotation:
			delete(node.Annotations, removalCordonAnnotation)
		}

		if err != nil {
			return fmt.Errorf("apply fixture patch: %w", err)
		}
	}

	return nil
}

func settlingRemovalTiming() removalTiming {
	return removalTiming{
		settle: 10 * time.Second,
		pass:   time.Minute,

		catchUp:  5 * time.Second,
		interval: time.Millisecond,
	}
}

// Kubernetes taints a Node right after it is cordoned, so the undo must survive a Node that
// changed since. The record is archived and a later run may try again.
func TestControlPlaneRemovalReleasesItsCordonAfterKubernetesTaintsTheNode(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.taintsOnCordon = true
	fixture.volumesAfterRecord = true
	fixture.changeNodeAfterRecord = true

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "the cluster has 1 persistent volumes")
	require.NotContains(t, err.Error(), "restore scheduling")
	require.Empty(t, fixture.leaves)

	node := fixture.nodes[removalFixtureTarget]
	require.False(t, node.Spec.Unschedulable)
	require.NotContains(t, node.Annotations, removalCordonAnnotation)
	require.NoFileExists(t, removalFixtureRecord(fixture))
}

func removalFixtureRecord(fixture *removalFixture) string {
	return filepath.Join(
		filepath.Dir(fixture.provisioner.options.KubeconfigPath),
		removalRecordName("fixture", 1),
	)
}

func TestControlPlaneRemovalCordonsANodeThatKeepsChanging(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.conflictsBeforeCordon = 2

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1, 3}, fixture.deleted)
}

// The client can resend a write by itself, so one that landed can still be answered with a
// refusal. Both the cordon and its undo must recognise their own work.
func TestControlPlaneRemovalRecognisesAWriteThatLandedButWasRefused(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.landedWritesRefused = 2
	fixture.volumesAfterRecord = true

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "the cluster has 1 persistent volumes")
	require.NotContains(t, err.Error(), "restore scheduling")
	require.Zero(t, fixture.landedWritesRefused, "both the cordon and its undo must be written")
	require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
	require.NoFileExists(t, removalFixtureRecord(fixture))
}

func TestControlPlaneRemovalGivesTheLeaveItsOwnTimeLimit(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.afterTargetStatus = func(*removalFixture) { time.Sleep(2 * time.Second) }

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Len(t, fixture.leaveTimesLeft, 2)
	require.Greater(
		t, slices.Min(fixture.leaveTimesLeft), removalReadTimeout-time.Second,
		"time spent on the proofs must not shorten the leave",
	)
}

func TestControlPlaneRemovalRepeatsAFailedNodeDeletion(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.failNodeDeletes = 1

	require.NoError(t, runRemovalScaleDown(fixture))
	require.NotContains(t, fixture.nodes, removalFixtureTarget)
}

// A cordon that lands between the read and the write belongs to whoever placed it.
func TestControlPlaneRemovalNeverClaimsAForeignCordon(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.foreignCordonOnWrite = true
	fixture.volumesAfterRecord = true

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "the cluster has 1 persistent volumes")
	require.NotContains(t, err.Error(), "restore scheduling", "there is no cordon to undo")
	require.True(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
	require.NoFileExists(t, removalFixtureRecord(fixture))
	require.Empty(t, fixture.leaves)
}

func TestControlPlaneRemovalRidesOutMomentaryFailures(t *testing.T) {
	t.Parallel()

	for name, configure := range map[string]func(*removalFixture){
		"survivor behind before the leave": func(f *removalFixture) { f.laggingReads = map[int64]int{2: 3} },
		"target behind before the leave":   func(f *removalFixture) { f.laggingReads = map[int64]int{1: 3} },
		"survivor behind after the leave": func(f *removalFixture) {
			f.laggingAfterLeave = map[int64]int{2: 3}
		},
		"reads fail after the leave":           func(f *removalFixture) { f.failReadsAfterLeave = 4 },
		"reads fail after the server deletion": func(f *removalFixture) { f.failReadsAfterDelete = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			fixture.provisioner.removalTiming = settlingRemovalTiming()
			configure(fixture)

			require.NoError(t, runRemovalScaleDown(fixture))
			require.Equal(t, []int64{1, 3}, fixture.leaves, "the leave is never repeated")
			require.Equal(t, []int64{1, 3}, fixture.deleted)
		})
	}
}

// One unanswered request must leave time to repeat it, with the limits production uses.
func TestDefaultRemovalTimingLeavesTimeToRepeatAnUnansweredRequest(t *testing.T) {
	t.Parallel()

	timing := defaultRemovalTiming()
	require.GreaterOrEqual(t, timing.settle, 2*timing.pass)
	require.LessOrEqual(t, 3*removalRequestTimeout, time.Minute, "both polls last one minute")
	require.Positive(t, timing.interval)
}

// A short wait must not grow to the limit of a whole pass when one read is never answered.
func TestSettleRemovalKeepsAnUnansweredCheckWithinItsWait(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct{ wait, want time.Duration }{
		"one check":  {wait: 0, want: removalPassTimeout},
		"short wait": {wait: removalCatchUpTimeout, want: removalCatchUpTimeout},
		"long wait": {
			wait: removalSettleTimeout, want: removalSettleTimeout + removalPassTimeout,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				provisioner := &Provisioner{removalTiming: defaultRemovalTiming()}
				started := time.Now()

				err := provisioner.settleRemoval(
					t.Context(), test.wait, func(ctx context.Context) error {
						<-ctx.Done()

						return ctx.Err()
					},
				)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.LessOrEqual(t, time.Since(started), test.want)
			})
		})
	}
}

func TestUpdateRefusesFloatingIPChangeWithControlPlaneRemoval(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		before, after int32
		floatingIP    bool
		enabled       bool
		refusal       string
	}{
		"removal while enabling": {
			before: 5, after: 3, floatingIP: true, enabled: true,
			refusal: "keep the number of control planes while you update the floating IP",
		},
		"removal while disabling": {
			before: 5, after: 3, floatingIP: true,
			refusal: "keep floatingIPEnabled on while you remove control planes",
		},
		"removal only":         {before: 5, after: 3},
		"address only":         {before: 3, after: 3, floatingIP: true},
		"addition and address": {before: 3, after: 5, floatingIP: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result := clusterupdate.NewEmptyUpdateResult()
			if test.floatingIP {
				result.InPlaceChanges = append(
					result.InPlaceChanges, clusterupdate.Change{Field: floatingIPEnabledField},
				)
			}

			provisioner := &Provisioner{
				hetznerOpts: &v1alpha1.OptionsHetzner{FloatingIPEnabled: test.enabled},
			}
			steps := provisioner.updateApplySteps(
				"fixture",
				&v1alpha1.ClusterSpec{ControlPlanes: test.before},
				&v1alpha1.ClusterSpec{ControlPlanes: test.after},
				result, result, clusterupdate.UpdateOptions{},
			)

			err := steps[0].run(t.Context())
			if test.refusal == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, ErrFloatingIPChangeWithControlPlaneRemoval)
			require.ErrorContains(t, err, test.refusal)
		})
	}
}

func TestControlPlaneRemovalFinishesWhenTheDeletionAnswerIsLost(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.deletionAnswerLost = true

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1, 3}, fixture.deleted, "a deletion is never sent twice")
}

func TestControlPlaneRemovalReportsADeletionThatWasRefused(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.deletionRefused = true

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "failed to delete server "+removalFixtureTarget)
	require.ErrorContains(t, err, "confirm server absence")
	require.Equal(t, 1, fixture.refusedDeletions, "a deletion is never sent twice")
	require.Equal(t, []int64{1}, fixture.leaves, "the second target must not be touched")
	require.Contains(t, fixture.servers, int64(1))
	require.Contains(t, fixture.nodes, removalFixtureTarget, "the Node outlives its server")
	require.FileExists(t, removalFixtureRecord(fixture))
}

func TestControlPlaneRemovalSurvivesARequestThatIsNeverAnswered(t *testing.T) {
	t.Parallel()

	targetNode := "/api/v1/nodes/" + removalFixtureTarget

	for name, scenario := range map[string]struct {
		request       string
		afterDeletion bool
	}{
		"floating IP":                {"GET /floating_ips", false},
		"servers":                    {"GET /servers", false},
		"server":                     {"GET /servers/1", false},
		"target Node":                {"GET " + targetNode, false},
		"server after its deletion":  {"GET /servers/1", true},
		"Node deletion":              {"DELETE " + targetNode, true},
		"Node after the deletion":    {"GET " + targetNode, true},
		"servers after the deletion": {"GET /servers", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			fixture.provisioner.removalTiming = settlingRemovalTiming()
			fixture.provisioner.removalTiming.pass = 2 * time.Second

			fixture.hangingRequests = map[string]int{scenario.request: 1}
			fixture.hangsAfterDeletion = scenario.afterDeletion

			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()

			require.NoError(t, fixture.provisioner.removeHetznerNodes(
				ctx, "fixture", RoleControlPlane, 2, clusterupdate.NewEmptyUpdateResult(),
			))
			require.Zero(
				t,
				fixture.hangingRequests[scenario.request],
				"the request must have been left unanswered",
			)
			require.Equal(t, []int64{1, 3}, fixture.leaves)
			require.Equal(t, []int64{1, 3}, fixture.deleted)
		})
	}
}

func TestControlPlaneRemovalRefusesAMemberThatStaysBehind(t *testing.T) {
	t.Parallel()

	for name, scenario := range map[string]struct {
		server  int64
		refusal string
	}{
		"survivor": {2, "etcd member is not caught up"},
		"target":   {1, "does not prove the planned nonleader target"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			fixture.provisioner.removalTiming = removalTiming{
				settle:   20 * time.Millisecond,
				pass:     time.Minute,
				catchUp:  20 * time.Millisecond,
				interval: time.Millisecond,
			}
			fixture.laggingReads[scenario.server] = 1 << 30

			err := runRemovalScaleDown(fixture)
			require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
			require.ErrorContains(t, err, scenario.refusal)
			require.Empty(t, fixture.leaves)
			require.Empty(t, fixture.deleted)
		})
	}
}

func TestControlPlaneRemovalMovesLeadershipOffTheTarget(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.leader = removalMemberID(1)

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1}, fixture.forfeits, "only a leading target gives up leadership")
	require.Equal(t, []int64{1, 3}, fixture.deleted)
}

func TestControlPlaneRemovalRefusesATargetThatKeepsLeading(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.leader = removalMemberID(1)
	fixture.forfeitKeepsLeader = true

	err := runRemovalScaleDown(fixture)
	require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
	require.ErrorContains(t, err, "target is the current etcd leader")
	require.Empty(t, fixture.apiWrites, "nothing else may change while the target leads")
	require.Empty(t, fixture.leaves)
}

// Leadership can return to the target between the first proof and the leave.
func TestControlPlaneRemovalRefusesATargetThatStartsLeading(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.afterTargetStatus = func(f *removalFixture) { f.leader = removalMemberID(1) }

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "target is the current etcd leader")
	require.Empty(t, fixture.leaves)
	require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
}

func TestControlPlaneRemovalKeepsLeadershipWhenTheTargetIsNotRemovable(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)
	fixture.leader = removalMemberID(1)
	fixture.pods = []corev1.Pod{removalApplicationPod()}

	require.ErrorContains(t, runRemovalScaleDown(fixture), "application pods must be absent")
	require.Empty(t, fixture.forfeits)
}

func TestControlPlaneRemovalKeepsThreeControlPlanes(t *testing.T) {
	t.Parallel()
	fixture := newRemovalFixture(t)

	err := fixture.provisioner.removeHetznerNodes(
		t.Context(), "fixture", RoleControlPlane, 3, clusterupdate.NewEmptyUpdateResult(),
	)
	require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
	require.ErrorContains(t, err, "must retain at least three control planes")
	require.Empty(t, fixture.apiWrites)
	require.Empty(t, fixture.leaves)
}

func TestControlPlaneRemovalNeedsAnAssignedFloatingEndpoint(t *testing.T) {
	t.Parallel()

	for name, scenario := range map[string]struct {
		configure func(*removalFixture)
		refusal   string
	}{
		"absent": {
			func(f *removalFixture) { f.noFloatingIP = true }, "floating endpoint is required",
		},
		"unassigned": {
			func(f *removalFixture) { f.floatingHolder = 0 }, "floating endpoint is unassigned",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newRemovalFixture(t)
			scenario.configure(fixture)

			err := runRemovalScaleDown(fixture)
			require.ErrorIs(t, err, ErrControlPlaneScaleDownUnsafe)
			require.ErrorContains(t, err, scenario.refusal)
			require.Empty(t, fixture.apiWrites)
			require.Empty(t, fixture.leaves)
		})
	}
}

// An etcd voter without a server is a member nobody accounts for.
func TestControlPlaneRemovalRefusesAnUnknownEtcdMember(t *testing.T) {
	t.Parallel()

	servers := []*hcloud.Server{{ID: 2, Name: "fixture-control-plane-2"}}
	fixture := newRemovalFixture(t)

	quorum, err := fixture.provisioner.observeRemovalQuorum(
		t.Context(), []*hcloud.Server{fixture.servers[2], fixture.servers[4], fixture.servers[5]},
	)
	require.NoError(t, err)
	require.ErrorContains(
		t, proveRemovalMembership(servers, quorum), "provider and etcd inventories differ",
	)
}

func TestSameRemovalInventoryRefusesAChangedInventory(t *testing.T) {
	t.Parallel()

	first, second := &hcloud.Server{ID: 1, Name: "a"}, &hcloud.Server{ID: 2, Name: "b"}
	expected := []*hcloud.Server{first, second}

	require.NoError(t, sameRemovalInventory(expected, []*hcloud.Server{second, first}))
	require.ErrorContains(
		t, sameRemovalInventory(expected, []*hcloud.Server{first}), "inventory changed",
	)
	require.ErrorContains(
		t,
		sameRemovalInventory(expected, []*hcloud.Server{first, {ID: 3, Name: "b"}}),
		"identity changed",
	)
}
