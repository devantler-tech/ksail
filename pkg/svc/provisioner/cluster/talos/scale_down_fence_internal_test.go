package talosprovisioner

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

const (
	removalFixtureAPIServers = "/apiserver/"
	removalFixtureAdmission  = "/apis/admissionregistration.k8s.io/v1/"
	removalFixtureForeign    = "someone-elses-policy"
)

// removalFixtureFence models admission objects and API servers that pick them up separately.
type removalFixtureFence struct {
	objects map[string]bool
	history []string
	// lag is how many probes an API server answers before it enforces the fence.
	lag          map[int64]int
	probed       []int64
	answersLost  bool
	createsFail  bool
	deletesFail  bool
	accepts      bool
	onRaise      func(*removalFixture)
	onOtherError bool
	// trace is what the removal of the first target did, in order.
	trace []fenceStep
	// late are placements tried after the final Pod read; an unfenced one is stored.
	late    []runtime.Object
	refused []runtime.Object
	policy  *admissionv1.ValidatingAdmissionPolicy
	onProbe func(int64)
}

type fenceStep struct {
	name string
	at   time.Time
}

// traceFence records the requests whose order protects the target, one entry per run of them.
func (fixture *removalFixture) traceFence(request *http.Request) {
	fence := &fixture.fence
	path := request.URL.Path

	var name string

	switch {
	case strings.HasPrefix(path, removalFixtureAPIServers):
		name = "proof"
	case path == "/api/v1/pods":
		name = "pods"
	case request.Method == http.MethodDelete:
		name = fenceDeletion(path)
	}

	if name == "" {
		return
	}

	if len(fixture.leaves) > 0 {
		name += " after leave"
	}

	if len(fence.trace) == 0 || fence.trace[len(fence.trace)-1].name != name {
		fence.trace = append(fence.trace, fenceStep{name, time.Now()})
	}
}

// fenceDeletion names a deletion whose order matters, or returns nothing.
func fenceDeletion(path string) string {
	switch {
	case strings.HasPrefix(path, "/servers/"):
		return "delete server"
	case strings.HasPrefix(path, "/api/v1/nodes/"):
		return "delete node"
	case strings.HasPrefix(path, removalFixtureAdmission):
		return "release"
	default:
		return ""
	}
}

// placeAfterFinalRead tries the late placements in the window that no Pod check can see.
func (fixture *removalFixture) placeAfterFinalRead() {
	fence := &fixture.fence
	if len(fixture.leaves) != 1 || len(fence.late) == 0 {
		return
	}

	enforced := 0

	for key := range fence.objects {
		if !strings.HasSuffix(key, removalFixtureForeign) {
			enforced++
		}
	}

	if enforced == 2 {
		fence.refused = fence.late
	} else {
		fixture.pods = append(fixture.pods, applicationPod("late"))
	}

	fence.late = nil
}

func (fixture *removalFixture) openAPIServer(
	url string,
) func(string) (kubernetes.Interface, error) {
	fixture.fence.lag = map[int64]int{}

	return func(address string) (kubernetes.Interface, error) {
		return kubernetes.NewForConfig(&rest.Config{
			Host: url + removalFixtureAPIServers + strings.TrimPrefix(address, "192.0.2."),
		})
	}
}

func (fixture *removalFixture) refuse(
	response http.ResponseWriter, code int32, reason metav1.StatusReason, message string,
) {
	response.WriteHeader(int(code))
	fixture.respond(response, metav1.Status{
		APIVersion: "v1", Kind: "Status", Status: metav1.StatusFailure,
		Reason: reason, Code: code, Message: message,
	})
}

func (fixture *removalFixture) serveFence(response http.ResponseWriter, request *http.Request) {
	path := strings.TrimPrefix(request.URL.Path, removalFixtureAdmission)

	if fixture.fence.objects == nil {
		fixture.fence.objects = map[string]bool{}
	}

	switch request.Method {
	case http.MethodPost:
		fixture.createFenceObject(response, request, path)
	case http.MethodDelete:
		fixture.deleteFenceObject(response, path)
	default:
		response.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (fixture *removalFixture) createFenceObject(
	response http.ResponseWriter, request *http.Request, path string,
) {
	fence := &fixture.fence

	object, err := decodeFenceObject(request.Body)
	if err != nil || object.GetLabels()[removalFenceLabel] == "" {
		fixture.t.Errorf("unusable fence object: %v", err)
		response.WriteHeader(http.StatusBadRequest)

		return
	}

	if fence.createsFail {
		fixture.refuse(response, http.StatusForbidden, metav1.StatusReasonForbidden, "no")

		return
	}

	if policy, isPolicy := object.(*admissionv1.ValidatingAdmissionPolicy); isPolicy &&
		fence.policy == nil {
		fence.policy = policy
	}

	key := path + "/" + object.GetName()
	fence.objects[key] = true
	fence.history = append(fence.history, "create "+key)

	if path == "validatingadmissionpolicybindings" && fence.onRaise != nil {
		fence.onRaise(fixture)
		fence.onRaise = nil
	}

	if fence.answersLost {
		fixture.refuse(
			response, http.StatusInternalServerError, metav1.StatusReasonInternalError, "lost",
		)

		return
	}

	response.WriteHeader(http.StatusCreated)
	fixture.respond(response, object)
}

func (fixture *removalFixture) deleteFenceObject(response http.ResponseWriter, key string) {
	fence := &fixture.fence

	if fence.deletesFail {
		fixture.refuse(response, http.StatusForbidden, metav1.StatusReasonForbidden, "no")

		return
	}

	if !fence.objects[key] {
		fixture.refuse(response, http.StatusNotFound, metav1.StatusReasonNotFound, "gone")

		return
	}

	delete(fence.objects, key)

	fence.history = append(fence.history, "delete "+key)

	fixture.respond(response, metav1.Status{Status: metav1.StatusSuccess})
}

// decodeFenceObject reads the binary format that the generated client sends by default.
func decodeFenceObject(body io.Reader) (metav1.Object, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("read fence object: %w", err)
	}

	decoded, _, err := scheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("decode fence object: %w", err)
	}

	object, err := meta.Accessor(decoded)
	if err != nil {
		return nil, fmt.Errorf("read fence metadata: %w", err)
	}

	return object, nil
}

// readFenceProbe returns the API server that was asked and the Pod name in the request.
func (fixture *removalFixture) readFenceProbe(request *http.Request) (int64, string) {
	serverPath, path, _ := strings.Cut(
		strings.TrimPrefix(request.URL.Path, removalFixtureAPIServers), "/",
	)

	serverID, err := strconv.ParseInt(serverPath, 10, 64)
	parts := strings.Split(path, "/")

	if err != nil || len(parts) != 7 || parts[6] != "binding" ||
		request.Method != http.MethodPost ||
		request.URL.Query().Get("dryRun") != metav1.DryRunAll {
		fixture.t.Errorf("unexpected API server request: %s %s", request.Method, request.URL)

		return 0, ""
	}

	return serverID, parts[5]
}

func (fixture *removalFixture) serveFenceProbe(
	response http.ResponseWriter, request *http.Request,
) {
	fence := &fixture.fence
	serverID, name := fixture.readFenceProbe(request)
	fence.probed = append(fence.probed, serverID)

	if fence.onProbe != nil {
		fence.onProbe(serverID)
	}

	enforced := fence.lag[serverID] == 0 &&
		fence.objects["validatingadmissionpolicies/"+name] &&
		fence.objects["validatingadmissionpolicybindings/"+name]

	switch {
	case fence.accepts:
		response.WriteHeader(http.StatusCreated)
		fixture.respond(response, metav1.Status{Status: metav1.StatusSuccess})
	case fence.onOtherError:
		fixture.refuse(response, http.StatusForbidden, metav1.StatusReasonForbidden,
			"ValidatingAdmissionPolicy '"+removalFixtureForeign+"' with binding 'x' denied request")
	case enforced:
		fixture.refuse(response, http.StatusUnprocessableEntity, metav1.StatusReasonInvalid,
			"ValidatingAdmissionPolicy '"+name+"' with binding '"+name+"' denied request: removing")
	default:
		fence.lag[serverID]--

		fixture.refuse(response, http.StatusNotFound, metav1.StatusReasonNotFound, "pod not found")
	}
}

func newFencedFixture(t *testing.T) *removalFixture {
	t.Helper()

	fixture := newRemovalFixture(t)
	fixture.fence.objects = map[string]bool{
		"validatingadmissionpolicies/" + removalFixtureForeign: true,
	}

	return fixture
}

func requireOnlyForeignPolicy(t *testing.T, fixture *removalFixture) {
	t.Helper()
	require.Equal(t,
		[]string{"validatingadmissionpolicies/" + removalFixtureForeign},
		slices.Collect(maps.Keys(fixture.fence.objects)),
		"only the fence of this attempt may be removed",
	)
}

func applicationPod(name string) corev1.Pod {
	return corev1.Pod{
		Name: name, Namespace: "default",
		Spec: corev1.PodSpec{
			NodeName:    removalFixtureTarget,
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		},
	}
}

func TestControlPlaneRemovalFencesEachTargetAndReleasesIt(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1, 3}, fixture.deleted)
	requireOnlyForeignPolicy(t, fixture)
	require.Len(
		t,
		fixture.fence.history,
		8,
		"policy and binding, created and deleted, for two targets",
	)
	require.Equal(t,
		[]int64{1, 2, 3, 4, 5, 2, 3, 4, 5, 2, 3, 4, 5, 2, 4, 5}, fixture.fence.probed,
		"every API server before each leave, every remaining one before each deletion",
	)
}

// A Pod that arrives after the final Pod read is seen by no check, so only the fence stops it.
func TestControlPlaneRemovalRefusesPlacementsAfterFinalPodRead(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	pod := applicationPod("late")
	binding := corev1.Binding{
		Name: "late", Target: corev1.ObjectReference{Kind: "Node", Name: removalFixtureTarget},
	}
	fixture.fence.late = []runtime.Object{&pod, &binding}

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1, 3}, fixture.deleted)
	require.Len(t, fixture.fence.refused, 2)
	require.Empty(t, fixture.pods, "nothing was stored on the deleted server")
	require.False(t, evaluateRemovalFence(t, fixture.fence.policy, &pod, "pods", "", "someone"))
	require.False(t, evaluateRemovalFence(
		t, fixture.fence.policy, &binding, "pods", "binding", "system:kube-scheduler",
	))

	names := make([]string, 0, len(fixture.fence.trace))
	for _, step := range fixture.fence.trace {
		names = append(names, step.name)
	}

	first := slices.Index(names, "proof after leave")
	require.Positive(t, first)
	require.Equal(t, []string{
		"proof after leave", "pods after leave", "delete server after leave",
		"delete node after leave", "release after leave",
	}, names[first:first+5], "the fence is proven before the final Pod read and outlives the Node")
}

// A placement that was admitted just before the fence may be stored a little later.
func TestControlPlaneRemovalWaitsForEarlierPlacements(t *testing.T) {
	t.Parallel()
	require.Greater(t, defaultRemovalTiming().inFlight, 34*time.Second,
		"the API server gives a create request up to 34 seconds")

	const wait = 200 * time.Millisecond

	fixture := newFencedFixture(t)
	fixture.provisioner.removalTiming.inFlight = wait

	require.NoError(t, runRemovalScaleDown(fixture))

	proof := slices.IndexFunc(fixture.fence.trace, func(step fenceStep) bool {
		return step.name == "proof"
	})
	require.GreaterOrEqual(t, proof, 0)
	require.Equal(t, "pods", fixture.fence.trace[proof+1].name)
	require.GreaterOrEqual(t,
		fixture.fence.trace[proof+1].at.Sub(fixture.fence.trace[proof].at), wait)
}

func TestControlPlaneRemovalCancelledWhileWaitingReleasesFence(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.provisioner.removalTiming.inFlight = time.Hour

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fixture.fence.onProbe = func(serverID int64) {
		if serverID == 5 {
			time.AfterFunc(200*time.Millisecond, cancel)
		}
	}

	err := fixture.provisioner.removeHetznerNodes(
		ctx, "fixture", RoleControlPlane, 2, clusterupdate.NewEmptyUpdateResult(),
	)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "wait for earlier placements")
	require.Empty(t, fixture.leaves)
	require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
	requireOnlyForeignPolicy(t, fixture)
}

// Credentials that may not manage admission policies leave nothing behind to report.
func TestControlPlaneRemovalWithoutPolicyPermissionReportsNoLeftover(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.fence.createsFail = true
	fixture.fence.deletesFail = true

	err := runRemovalScaleDown(fixture)
	require.ErrorContains(t, err, "create placement fence")
	require.NotContains(t, err.Error(), "is not confirmed removed")
	require.Empty(t, fixture.leaves)
	require.NoFileExists(t, activeRemovalRecord(fixture))
}

func TestControlPlaneRemovalWaitsForEveryAPIServer(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.provisioner.removalTiming.settle = 10 * time.Second
	fixture.provisioner.removalTiming.interval = time.Millisecond
	fixture.fence.lag[4] = 3

	require.NoError(t, runRemovalScaleDown(fixture))
	require.Equal(t, []int64{1, 3}, fixture.deleted)
}

func TestControlPlaneRemovalRefusesUnprovenFence(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*removalFixture){
		"one API server never enforces it": func(f *removalFixture) { f.fence.lag[4] = -1 },
		"creation refused":                 func(f *removalFixture) { f.fence.createsFail = true },
		"creation answer lost":             func(f *removalFixture) { f.fence.answersLost = true },
		"test placement accepted":          func(f *removalFixture) { f.fence.accepts = true },
		"refused by another policy":        func(f *removalFixture) { f.fence.onOtherError = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFencedFixture(t)
			edit(fixture)

			require.ErrorContains(t, runRemovalScaleDown(fixture), "fence")
			require.Empty(t, fixture.leaves)
			require.Empty(t, fixture.deleted)
			require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
			requireOnlyForeignPolicy(t, fixture)
			require.NoFileExists(t, activeRemovalRecord(fixture))
		})
	}
}

func activeRemovalRecord(fixture *removalFixture) string {
	return filepath.Join(
		filepath.Dir(fixture.provisioner.options.KubeconfigPath), removalRecordName("fixture", 1),
	)
}

// A Pod that lands before every API server enforces the fence is found by the checks after it.
func TestControlPlaneRemovalRefusesPodPlacedWhileFenceRises(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.fence.onRaise = func(f *removalFixture) { f.pods = append(f.pods, applicationPod("raced")) }

	require.ErrorContains(t, runRemovalScaleDown(fixture), "application pods must be absent")
	require.Empty(t, fixture.leaves)
	require.Empty(t, fixture.deleted)
	require.Len(t, fixture.pods, 1, "the Pod is left alone")
	require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
	requireOnlyForeignPolicy(t, fixture)
}

func TestControlPlaneRemovalKeepsServerWhenFenceFailsAfterLeave(t *testing.T) {
	t.Parallel()

	for name, scenario := range map[string]struct {
		want string
		edit func(*removalFixture)
	}{
		"pod placed": {"application pods must be absent", func(f *removalFixture) {
			f.pods = append(f.pods, applicationPod("late"))
		}},
		"fence deleted by someone else": {"placement fence is not active", func(f *removalFixture) {
			maps.DeleteFunc(f.fence.objects, func(key string, _ bool) bool {
				return !strings.HasSuffix(key, removalFixtureForeign)
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFencedFixture(t)
			fixture.afterLeave = scenario.edit

			require.ErrorContains(t, runRemovalScaleDown(fixture), scenario.want)
			require.Equal(t, []int64{1}, fixture.leaves)
			require.Empty(t, fixture.deleted)
			require.True(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
			requireOnlyForeignPolicy(t, fixture)
			require.FileExists(t, activeRemovalRecord(fixture))
		})
	}
}

func TestControlPlaneRemovalKeepsFenceWhileDeletionIsUnconfirmed(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.deletionRefused = true

	require.ErrorContains(
		t,
		runRemovalScaleDown(fixture),
		"stays until the server deletion is resolved",
	)
	require.Len(t, fixture.fence.objects, 3)
	require.FileExists(t, activeRemovalRecord(fixture))
}

func TestControlPlaneRemovalReportsFenceItCannotRelease(t *testing.T) {
	t.Parallel()
	fixture := newFencedFixture(t)
	fixture.fence.onRaise = func(f *removalFixture) { f.pods = append(f.pods, applicationPod("raced")) }
	fixture.fence.deletesFail = true

	require.ErrorContains(t, runRemovalScaleDown(fixture), "is not confirmed removed")
	require.Empty(t, fixture.leaves)
	require.False(t, fixture.nodes[removalFixtureTarget].Spec.Unschedulable)
	require.FileExists(t, activeRemovalRecord(fixture), "a fence that may remain needs review")
}

// The expression decides about every new Pod in the cluster, so it is run by the API server's
// own evaluator, for all three resources it matches.
func TestRemovalFencePolicyDecidesPlacements(t *testing.T) {
	t.Parallel()

	const node, kubelet = "cp-1", "system:node:cp-1"

	pod := func(nodeName string) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{NodeName: nodeName}}
	}
	tolerating := pod(node)
	tolerating.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	binding := func(nodeName string) *corev1.Binding {
		return &corev1.Binding{Target: corev1.ObjectReference{Name: nodeName}}
	}

	for name, test := range map[string]struct {
		object      runtime.Object
		resource    string
		subresource string
		username    string
		allowed     bool
	}{
		"unscheduled pod":         {pod(""), "pods", "", "someone", true},
		"pod on another node":     {pod("cp-10"), "pods", "", "someone", true},
		"pod on the target":       {pod(node), "pods", "", "someone", false},
		"tolerating pod":          {tolerating, "pods", "", "someone", false},
		"static pod":              {pod(node), "pods", "", kubelet, true},
		"another node's kubelet":  {pod(node), "pods", "", "system:node:cp-2", false},
		"scheduled to the target": {binding(node), "pods", "binding", "system:kube-scheduler", false},
		"scheduled elsewhere":     {binding("cp-2"), "pods", "binding", "system:kube-scheduler", true},
		"older binding resource":  {binding(node), "bindings", "", "someone", false},
		"binding without a name":  {binding(""), "bindings", "", "someone", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.allowed, evaluateRemovalFence(
				t, removalFencePolicy("fence", node, 1),
				test.object, test.resource, test.subresource, test.username,
			))
		})
	}
}

func evaluateRemovalFence(
	t *testing.T, policy *admissionv1.ValidatingAdmissionPolicy,
	object runtime.Object, resource, subresource, username string,
) bool {
	t.Helper()

	kind := corev1.SchemeGroupVersion.WithKind("Pod")
	if _, isBinding := object.(*corev1.Binding); isBinding {
		kind = corev1.SchemeGroupVersion.WithKind("Binding")
	}

	matched := resource
	if subresource != "" {
		matched += "/" + subresource
	}

	require.True(t, slices.ContainsFunc(
		policy.Spec.MatchConstraints.ResourceRules,
		func(rule admissionv1.NamedRuleWithOperations) bool {
			return slices.Contains(rule.Resources, matched)
		},
	), "the policy must match %s", matched)

	versioned := schema.GroupVersionResource{Version: "v1", Resource: resource}
	attributes := &admission.VersionedAttributes{
		Attributes: admission.NewAttributesRecord(
			object, nil, kind, "default", "any", versioned, subresource, admission.Create,
			&metav1.CreateOptions{}, false, &user.DefaultInfo{Name: username},
		),
		VersionedKind:   kind,
		VersionedObject: object,
	}

	conditions := make([]cel.ExpressionAccessor, 0, len(policy.Spec.Validations))
	for _, validation := range policy.Spec.Validations {
		conditions = append(
			conditions,
			&validating.ValidationCondition{Expression: validation.Expression},
		)
	}

	evaluator := cel.NewConditionCompiler(
		environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()),
	).CompileCondition(
		conditions, cel.OptionalVariableDeclarations{HasAuthorizer: true}, environment.StoredExpressions,
	)
	results, _, err := evaluator.ForInput(
		t.Context(), attributes,
		cel.CreateAdmissionRequest(
			attributes.Attributes,
			metav1.GroupVersionResource(versioned),
			metav1.GroupVersionKind(kind),
		),
		cel.OptionalVariableBindings{}, nil, celconfig.RuntimeCELCostBudget,
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error, "an error would refuse Pods in the whole cluster")

	return results[0].EvalResult.Value() == true
}

func TestOpenRemovalAPIUsesTheControlPlaneAddress(t *testing.T) {
	t.Parallel()

	for address, want := range map[string]string{
		"192.0.2.7":   "https://192.0.2.7:6443/",
		"2001:db8::7": "https://[2001:db8::7]:6443/",
	} {
		config := &rest.Config{Host: "https://192.0.2.1:6443", BearerToken: "fixture"}
		client, err := (&Provisioner{}).openRemovalAPI(config, address)
		require.NoError(t, err)
		require.Contains(t, client.CoreV1().RESTClient().Get().URL().String(), want)
		require.Equal(t, "https://192.0.2.1:6443", config.Host, "the selected route is left alone")
	}
}
