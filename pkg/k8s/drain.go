package k8s

import (
	"context"
	"io"
	"time"

	"k8s.io/client-go/kubernetes"
	kubedrain "k8s.io/kubectl/pkg/drain"
)

// drainSkipWaitForDeleteSeconds tells the drain helper to stop waiting on a pod
// once its DeletionTimestamp is older than this many seconds. The node is about to
// be rebooted or destroyed, so a pod that has accepted eviction but is slow to
// terminate (e.g. a Job pod stuck in Terminating) must not consume the entire
// drain budget while the rest of the node waits behind it.
const drainSkipWaitForDeleteSeconds = 60

// drainEvictionRetryDelay is the pause before a refused eviction is tried again, as in
// kubectl. Without it, one pod that may not move makes the helper ask the API server
// without a break until the drain times out.
const drainEvictionRetryDelay = 5 * time.Second

// NewDrainHelper builds the kubectl drain helper for a node that is about to be
// rebooted or removed. When disableEviction is true the helper deletes pods directly
// instead of going through the Eviction API, bypassing PodDisruptionBudgets.
func NewDrainHelper(
	ctx context.Context,
	clientset kubernetes.Interface,
	timeout time.Duration,
	disableEviction bool,
	logWriter io.Writer,
) *kubedrain.Helper {
	return &kubedrain.Helper{
		Ctx:    ctx,
		Client: clientset,
		// Force is kubectl-drain's flag to also remove standalone pods not backed by
		// a controller; it is unrelated to KSail's --force (which sets disableEviction).
		Force:                           true,
		IgnoreAllDaemonSets:             true,
		DeleteEmptyDirData:              true,
		Timeout:                         timeout,
		GracePeriodSeconds:              -1, // use pod's terminationGracePeriodSeconds
		SkipWaitForDeleteTimeoutSeconds: drainSkipWaitForDeleteSeconds,
		EvictErrorRetryDelay:            drainEvictionRetryDelay,
		DisableEviction:                 disableEviction,
		Out:                             logWriter,
		ErrOut:                          logWriter,
	}
}
