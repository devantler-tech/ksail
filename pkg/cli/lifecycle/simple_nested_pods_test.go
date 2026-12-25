package lifecycle_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

var errPodDeletionRefused = errors.New("pods is forbidden")

func ownedNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		Name: name,
		Labels: map[string]string{
			"ksail.io/managed-by": "ksail",
			"ksail.io/cluster":    "nested",
		},
	}
}

func nestedPod(namespace, name string) *corev1.Pod {
	return &corev1.Pod{Namespace: namespace, Name: name, UID: types.UID(name + "-uid")}
}

// requestsForPodsAndDeletions lists what a deletion asked the host for, without the reads that check
// who owns the namespace and whether the host is a Hetzner server.
func requestsForPodsAndDeletions(clientset *fake.Clientset) []string {
	var requests []string

	for _, action := range clientset.Actions() {
		if action.GetVerb() == "get" || action.Matches("list", "nodes") {
			continue
		}

		request := action.GetVerb() + " " + action.GetResource().Resource

		if deletion, ok := action.(k8stesting.DeleteActionImpl); ok {
			request += " " + deletion.GetName()
		}

		requests = append(requests, request)
	}

	return requests
}

// The namespace goes before its pods. While it terminates, no controller can replace a pod that
// stops. The pods are listed before that, while the namespace is known to belong to the cluster.
func TestNestedCleanupStopsPodsOnceTheirNamespaceTerminates(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(
		ownedNamespace("k3k-nested"),
		nestedPod("k3k-nested", "server"),
		nestedPod("k3k-nested", "agent"),
		nestedPod("other", "bystander"),
	)

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	assert.Equal(t, []string{
		"list pods", "delete namespaces k3k-nested", "delete pods agent", "delete pods server",
		"delete validatingadmissionpolicybindings ksail-k3k-nested-pod-security",
		"delete validatingadmissionpolicies ksail-k3k-nested-pod-security",
	}, requestsForPodsAndDeletions(clientset))

	for _, action := range clientset.Actions() {
		deletion, ok := action.(k8stesting.DeleteActionImpl)
		if !ok || deletion.GetResource().Resource != "pods" {
			continue
		}

		require.NotNil(t, deletion.DeleteOptions.GracePeriodSeconds)
		// Zero would drop the pods from the API before the kubelet has stopped them.
		assert.Equal(t, int64(1), *deletion.DeleteOptions.GracePeriodSeconds)

		// Someone may create the namespace again, with pods of the same name.
		require.NotNil(t, deletion.DeleteOptions.Preconditions)
		require.NotNil(t, deletion.DeleteOptions.Preconditions.UID)
		assert.Equal(
			t,
			types.UID(deletion.GetName()+"-uid"),
			*deletion.DeleteOptions.Preconditions.UID,
		)
	}
}

func TestNestedCleanupLeavesPodsInAnUnownedNamespace(t *testing.T) {
	t.Parallel()

	namespace := ownedNamespace("ksail-nested")
	namespace.Labels["ksail.io/managed-by"] = "someone-else"
	clientset := fake.NewClientset(namespace, nestedPod("ksail-nested", "server"))

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	assert.Empty(t, requestsForPodsAndDeletions(clientset))
}

// The pods stay when their namespace is not deleted: it is already gone, or the host refuses.
func TestNestedCleanupLeavesPodsWhenTheNamespaceIsNotDeleted(t *testing.T) {
	t.Parallel()

	resource := corev1.Resource("namespaces")
	for name, refusal := range map[string]error{
		"already gone": apierrors.NewNotFound(resource, "ksail-nested"),
		"replaced":     apierrors.NewConflict(resource, "ksail-nested", errPodDeletionRefused),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientset := fake.NewClientset(
				ownedNamespace("ksail-nested"), nestedPod("ksail-nested", "server"),
			)
			clientset.PrependReactor("delete", "namespaces",
				func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, refusal })

			err := lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested")
			assert.Equal(t, apierrors.IsConflict(refusal), err != nil)
			assert.Equal(t, []string{"list pods", "delete namespaces ksail-nested"},
				requestsForPodsAndDeletions(clientset))
		})
	}
}

// Without the right to list or delete pods, the namespace still removes them after their own grace
// period.
func TestNestedCleanupSucceedsWithoutPodRights(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{"list", "delete"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			clientset := fake.NewClientset(
				ownedNamespace("vcluster-nested"), nestedPod("vcluster-nested", "server"),
			)
			clientset.PrependReactor(verb, "pods",
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errPodDeletionRefused
				})

			require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))
			assert.Contains(t, requestsForPodsAndDeletions(clientset),
				"delete namespaces vcluster-nested")
		})
	}
}

// stalledPodsHost owns the namespace ksail-nested with three pods, and never answers one kind of pod
// request.
type stalledPodsHost struct {
	t             *testing.T
	stalledMethod string
}

func (h stalledPodsHost) RoundTrip(request *http.Request) (*http.Response, error) {
	isPods := strings.Contains(request.URL.Path, "/pods")
	if isPods && request.Method == h.stalledMethod {
		<-request.Context().Done()

		return nil, fmt.Errorf("host did not answer: %w", request.Context().Err())
	}

	status := http.StatusOK

	var answer any = metav1.Status{Status: metav1.StatusSuccess}

	switch {
	case request.Method == http.MethodDelete:
	case isPods:
		answer = corev1.PodList{Items: []corev1.Pod{
			*nestedPod("ksail-nested", "one"),
			*nestedPod("ksail-nested", "two"),
			*nestedPod("ksail-nested", "three"),
		}}
	case strings.HasSuffix(request.URL.Path, "/nodes"):
		answer = corev1.NodeList{}
	case strings.HasSuffix(request.URL.Path, "/ksail-nested"):
		answer = ownedNamespace("ksail-nested")
	default:
		status = http.StatusNotFound
		answer = metav1.Status{
			Status: metav1.StatusFailure,
			Reason: metav1.StatusReasonNotFound,
			Code:   http.StatusNotFound,
		}
	}

	body, err := json.Marshal(answer)
	require.NoError(h.t, err)

	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    request,
	}, nil
}

// The pod requests only save time, so a host that does not answer them must not hold up the rest.
func TestNestedCleanupDoesNotWaitForStalledPodRequests(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				clientset, err := kubernetes.NewForConfig(&rest.Config{
					Host:      "http://host.invalid",
					Transport: stalledPodsHost{t: t, stalledMethod: method},
				})
				require.NoError(t, err)

				start := time.Now()

				require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))
				assert.LessOrEqual(t, time.Since(start), 6*time.Second)
			})
		})
	}
}
