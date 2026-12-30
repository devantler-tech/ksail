package fluxinstaller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	fluxclient "github.com/devantler-tech/ksail/v7/pkg/client/flux"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

// syncRefusalGrace is how long Flux may refuse the manifests before KSail stops waiting. Flux tries
// again every minute, so a cause that goes away by itself, such as a webhook that is still
// starting, gets a few attempts.
const syncRefusalGrace = 3 * time.Minute

// syncAttemptTime is how long Flux may be busy with a new attempt before its last refusal no longer
// counts. A refusal comes within seconds. After that, Flux waits for the workloads it applied.
const syncAttemptTime = 30 * time.Second

// errSyncRefused is Flux's own answer about the manifests, which the FluxInstance does not repeat.
var errSyncRefused = errors.New("flux can't apply your manifests")

// syncRefusal follows whether Flux refuses the manifests of the cluster.
type syncRefusal struct {
	reason string
	since  time.Time
	seen   time.Time
}

// observe records the current answer, empty when Flux refuses nothing right now, and reports whether
// Flux has given the same one for longer than the grace period.
func (r *syncRefusal) observe(reason string, now time.Time) bool {
	switch {
	case reason != "":
		if reason != r.reason {
			r.reason, r.since = reason, now
		}

		r.seen = now
	case now.Sub(r.seen) > syncAttemptTime:
		r.reason = ""
	}

	return r.reason != "" && now.Sub(r.since) >= syncRefusalGrace
}

// err is what the user reads when the wait ends.
func (r *syncRefusal) err() error {
	if r.reason == "" {
		return nil
	}

	return fmt.Errorf("%w: %s", errSyncRefused, r.reason)
}

// readSyncRefusal returns why Flux refuses the manifests of the cluster, or an empty string when it
// doesn't or when that can't be read. The FluxInstance waits for the Kustomization without a reason.
func readSyncRefusal(ctx context.Context, restConfig *rest.Config) string {
	dynamicClient, err := newUnstructuredClient(restConfig)
	if err != nil {
		return ""
	}

	kustomization, err := dynamicClient.
		Resource(kustomizev1.GroupVersion.WithResource("kustomizations")).
		Namespace(fluxclient.DefaultNamespace).
		Get(ctx, fluxclient.DefaultNamespace, metav1.GetOptions{})
	if err != nil {
		return ""
	}

	conditions, _, err := unstructured.NestedSlice(kustomization.Object, "status", "conditions")
	if err != nil {
		return ""
	}

	refusals := []any{fluxmeta.BuildFailedReason, fluxmeta.ReconciliationFailedReason}

	for _, item := range conditions {
		condition, isObject := item.(map[string]any)
		if !isObject || condition["type"] != "Ready" || condition["status"] != "False" ||
			!slices.Contains(refusals, condition["reason"]) {
			continue
		}

		message, _ := condition["message"].(string)

		return strings.TrimSpace(message)
	}

	return ""
}
