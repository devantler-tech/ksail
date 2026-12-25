package talosprovisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	// autoscalerRecyclePendingAnnotation marks autoscaler servers that still have to be
	// replaced. It sits on the cluster-autoscaler-config Secret and is either
	// autoscalerRecycleEveryServer or the Hetzner IDs of the servers with the old setup.
	autoscalerRecyclePendingAnnotation = "ksail.io/autoscaler-recycle-pending"
	// autoscalerRecycleEveryServer is saved together with a template that only new servers
	// can adopt. It stands until the IDs of the old servers are known, and no server is
	// deleted before that.
	autoscalerRecycleEveryServer = "all"
	// autoscalerRecycleRemovedPoolsAnnotation lists servers with the old setup whose pool is
	// no longer configured. KSail leaves them alone, so they are no unfinished work, and a
	// later change does not replace the other servers because of them. They return to the
	// pending annotation when their pool is configured again.
	autoscalerRecycleRemovedPoolsAnnotation = "ksail.io/autoscaler-recycle-removed-pools"
)

var (
	errAutoscalerRecycleTemplateChanged = errors.New(
		"the autoscaler settings changed while its servers were replaced; run the update again",
	)
	errAutoscalerRecycleMarkInvalid = errors.New(
		"the " + autoscalerRecyclePendingAnnotation + " or " +
			autoscalerRecycleRemovedPoolsAnnotation + " annotation on the " +
			autoscalerConfigSecretName + " Secret is neither \"" + autoscalerRecycleEveryServer +
			"\" nor a list of server IDs",
	)
)

// autoscalerRecycle is the replacement one update works on. It may only clear the mark for
// the settings and the list of servers it worked through itself.
type autoscalerRecycle struct {
	// template is the saved template the servers are replaced for.
	template map[string][]byte
	// mark is the mark selectServersToRecycle worked from. It lists server IDs, or is empty
	// when there is nothing to replace, and is never autoscalerRecycleEveryServer: another
	// update can write that again, and it would look the same.
	mark string
}

func hasPendingAutoscalerRecycle(secret *corev1.Secret) bool {
	return secret.Annotations[autoscalerRecyclePendingAnnotation] != ""
}

// markAutoscalerRecycle records, in the same update that saves the new template, that
// every existing server has to be replaced. A change during unfinished work starts the
// list over: servers an earlier attempt created have the previous setup.
func markAutoscalerRecycle(secret *corev1.Secret) {
	setAutoscalerRecycleMark(secret, autoscalerRecycleEveryServer)
}

func setAutoscalerRecycleMark(secret *corev1.Secret, mark string) {
	if mark == "" {
		delete(secret.Annotations, autoscalerRecyclePendingAnnotation)

		return
	}

	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}

	secret.Annotations[autoscalerRecyclePendingAnnotation] = mark
}

// startAutoscalerRecycle marks every existing server for replacement when an earlier pass
// of this update already saved the template, before the change was classified.
func (p *Provisioner) startAutoscalerRecycle(ctx context.Context) error {
	return p.updateAutoscalerRecycleMark(ctx, func(secret *corev1.Secret) error {
		markAutoscalerRecycle(secret)

		return nil
	})
}

// newAutoscalerRecycle starts from the saved template that servers are about to be replaced for.
func (p *Provisioner) newAutoscalerRecycle(ctx context.Context) (*autoscalerRecycle, error) {
	kubeclient, err := p.newSecretKubeclient("autoscaler server replacement")
	if err != nil {
		return nil, err
	}

	secret, err := kubeclient.CoreV1().Secrets(autoscalerConfigSecretNamespace).
		Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading autoscaler template: %w", err)
	}

	return &autoscalerRecycle{template: secret.Data}, nil
}

// completeAutoscalerRecycle removes the mark once every listed server is replaced. Servers
// of removed pools are not replaced, so those move to a list of their own: they still have
// the old setup if their pool is restored. It fails and keeps the mark when another update
// saved a different template or marked other servers in the meantime.
func (p *Provisioner) completeAutoscalerRecycle(
	ctx context.Context,
	recycle *autoscalerRecycle,
	removedPools []*hcloud.Server,
) error {
	return p.updateAutoscalerRecycleMark(ctx, func(secret *corev1.Secret) error {
		if !maps.EqualFunc(secret.Data, recycle.template, bytes.Equal) {
			return errAutoscalerRecycleTemplateChanged
		}

		mark := secret.Annotations[autoscalerRecyclePendingAnnotation]
		if mark == "" {
			return nil
		}

		// The settings can match again after two other updates, but then the mark is new.
		if mark != recycle.mark {
			return errAutoscalerRecycleTemplateChanged
		}

		left, err := markedServers(mark, removedPools)
		if err != nil {
			return err
		}

		listed, err := removedPoolServerIDs(secret)
		if err != nil {
			return err
		}

		for _, server := range left {
			listed = append(listed, server.ID)
		}

		delete(secret.Annotations, autoscalerRecyclePendingAnnotation)
		setRemovedPoolServerIDs(secret, listed)

		return nil
	})
}

// resumeRestoredPools marks the servers of a restored pool that still have the old setup for
// replacement, and forgets the listed servers that no longer exist. It runs before the
// template is saved, so that a change saved together with the pool reaches them as well.
//
// The servers are listed after the Secret was read, or a server that another update adds to
// the list in between would look deleted.
func (p *Provisioner) resumeRestoredPools(ctx context.Context, clusterName string) error {
	kubeclient, err := p.newSecretKubeclient("autoscaler servers of restored pools")
	if err != nil {
		return err
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return err
	}

	return updateAutoscalerConfigSecret(ctx, kubeclient, func(secret *corev1.Secret) error {
		servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, clusterName)
		if err != nil {
			return fmt.Errorf("listing autoscaler nodes of restored pools: %w", err)
		}

		return p.markRestoredPoolServers(secret, servers)
	})
}

// markRestoredPoolServers moves the listed servers whose pool is configured again to the mark.
func (p *Provisioner) markRestoredPoolServers(
	secret *corev1.Secret,
	servers []*hcloud.Server,
) error {
	listed, err := removedPoolServerIDs(secret)
	if err != nil {
		return err
	}

	restored, removed := p.splitRestoredPoolServers(listed, servers)

	setRemovedPoolServerIDs(secret, removed)

	mark := secret.Annotations[autoscalerRecyclePendingAnnotation]
	if len(restored) == 0 || mark == autoscalerRecycleEveryServer {
		return nil
	}

	// The replacement also ends a boot image change that is still unfinished, so it has to
	// reach every server that may have the old image.
	if _, imagePending := secret.Annotations[autoscalerImagePendingAnnotation]; imagePending {
		markAutoscalerRecycle(secret)

		return nil
	}

	if mark != "" {
		pending, parseErr := parseAutoscalerRecycleMark(mark)
		if parseErr != nil {
			return parseErr
		}

		restored = append(restored, pending...)
	}

	setAutoscalerRecycleMark(secret, joinServerIDs(restored))

	return nil
}

// splitRestoredPoolServers tells the listed servers that still exist apart: those whose pool
// is configured again, and those whose pool is still removed.
func (p *Provisioner) splitRestoredPoolServers(
	listed []int64,
	servers []*hcloud.Server,
) ([]int64, []int64) {
	var restored, removed []int64

	for _, server := range servers {
		if !slices.Contains(listed, server.ID) {
			continue
		}

		pool := server.Labels[hetzner.LabelAutoscalerNodeGroup]

		_, err := p.autoscalerNodePool(pool)
		if err == nil && !p.externallyManagedNodeGroup(pool) {
			restored = append(restored, server.ID)
		} else {
			removed = append(removed, server.ID)
		}
	}

	return restored, removed
}

func removedPoolServerIDs(secret *corev1.Secret) ([]int64, error) {
	listed := secret.Annotations[autoscalerRecycleRemovedPoolsAnnotation]
	if listed == "" {
		return nil, nil
	}

	return parseAutoscalerRecycleMark(listed)
}

func setRemovedPoolServerIDs(secret *corev1.Secret, serverIDs []int64) {
	if len(serverIDs) == 0 {
		delete(secret.Annotations, autoscalerRecycleRemovedPoolsAnnotation)

		return
	}

	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}

	secret.Annotations[autoscalerRecycleRemovedPoolsAnnotation] = joinServerIDs(serverIDs)
}

func (p *Provisioner) updateAutoscalerRecycleMark(
	ctx context.Context,
	change func(*corev1.Secret) error,
) error {
	kubeclient, err := p.newSecretKubeclient("autoscaler server replacement")
	if err != nil {
		return err
	}

	return updateAutoscalerConfigSecret(ctx, kubeclient, change)
}

// selectServersToRecycle returns the servers that still have the old setup. When the mark
// does not list them yet, it saves the ID of every given server first. The caller must have
// waited for the autoscaler to run with the new template, so that a server missing from the
// list has the new setup. Hetzner never reuses an ID, so a later attempt only has to look
// for the listed servers that still exist. Servers of removed pools are listed but never
// returned. Without a mark another update has finished the work, and nothing is returned. When
// another update saved a different template, it fails and leaves the mark to that update.
//
// The servers are listed after the mark was read, or a server that a newer mark names would
// look deleted. A mark for every server becomes the list of their IDs. Saving it fails, and the
// servers are listed again, when anything else wrote the Secret since.
// The mark it worked from is kept on recycle for completeAutoscalerRecycle.
func selectServersToRecycle(
	ctx context.Context,
	clientset kubernetes.Interface,
	recycle *autoscalerRecycle,
	list func() (configured, removedPools []*hcloud.Server, err error),
) ([]*hcloud.Server, error) {
	var selected []*hcloud.Server

	err := updateAutoscalerConfigSecret(ctx, clientset, func(secret *corev1.Secret) error {
		mark := secret.Annotations[autoscalerRecyclePendingAnnotation]
		recycle.mark = mark

		if mark == "" {
			selected = nil

			return nil
		}

		if !maps.EqualFunc(secret.Data, recycle.template, bytes.Equal) {
			return errAutoscalerRecycleTemplateChanged
		}

		configured, removedPools, err := list()
		if err != nil {
			return err
		}

		if mark == autoscalerRecycleEveryServer {
			selected = configured
			recycle.mark = listServerIDs(slices.Concat(configured, removedPools))
			setAutoscalerRecycleMark(secret, recycle.mark)

			return nil
		}

		selected, err = markedServers(mark, configured)

		return err
	})
	if err != nil {
		return nil, err
	}

	return selected, nil
}

// markedServers returns the given servers the mark says must be replaced.
func markedServers(mark string, servers []*hcloud.Server) ([]*hcloud.Server, error) {
	if mark == autoscalerRecycleEveryServer {
		return servers, nil
	}

	listed, err := parseAutoscalerRecycleMark(mark)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(slices.Clone(servers), func(server *hcloud.Server) bool {
		return !slices.Contains(listed, server.ID)
	}), nil
}

func listServerIDs(servers []*hcloud.Server) string {
	serverIDs := make([]int64, 0, len(servers))
	for _, server := range servers {
		serverIDs = append(serverIDs, server.ID)
	}

	return joinServerIDs(serverIDs)
}

// joinServerIDs lists every ID once, in ascending order.
func joinServerIDs(serverIDs []int64) string {
	sorted := slices.Compact(slices.Sorted(slices.Values(serverIDs)))
	fields := make([]string, 0, len(sorted))

	for _, serverID := range sorted {
		fields = append(fields, strconv.FormatInt(serverID, 10))
	}

	return strings.Join(fields, ",")
}

func parseAutoscalerRecycleMark(mark string) ([]int64, error) {
	fields := strings.Split(mark, ",")
	listed := make([]int64, 0, len(fields))

	for _, field := range fields {
		serverID, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errAutoscalerRecycleMarkInvalid, err)
		}

		listed = append(listed, serverID)
	}

	return listed, nil
}

// updateAutoscalerConfigSecret applies change to the latest cluster-autoscaler-config
// Secret, and saves it when that changed its annotations.
func updateAutoscalerConfigSecret(
	ctx context.Context,
	clientset kubernetes.Interface,
	change func(*corev1.Secret) error,
) error {
	secrets := clientset.CoreV1().Secrets(autoscalerConfigSecretNamespace)

	err := k8s.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := secrets.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
		if err != nil {
			return err //nolint:wrapcheck // wrapped below; RetryOnConflict inspects it
		}

		before := maps.Clone(secret.Annotations)

		err = change(secret)
		if err != nil || maps.Equal(secret.Annotations, before) {
			return err
		}

		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})

		return err //nolint:wrapcheck // wrapped below; RetryOnConflict inspects it
	})
	if err != nil {
		return fmt.Errorf("updating the list of autoscaler servers to replace: %w", err)
	}

	return nil
}

// autoscalerTemplateNeedsNewServers reports whether servers that booted the previous
// template can only follow the next one by being replaced. Disk encryption takes effect on
// an empty disk only. While a replacement is unfinished every change counts: the servers
// already replaced need it too, and no later update has to come that would bring it to them.
func autoscalerTemplateNeedsNewServers(
	previous, next map[string]hcloudNodeConfig,
	unfinished bool,
) bool {
	for pool, before := range previous {
		after, configured := next[pool]
		if !configured || before.CloudInit == after.CloudInit {
			continue
		}

		if unfinished {
			return true
		}

		beforeConfig, beforeErr := loadAutoscalerCloudInit(before.CloudInit)
		afterConfig, afterErr := loadAutoscalerCloudInit(after.CloudInit)

		if beforeErr == nil && afterErr == nil &&
			systemEncryptionDiffers(beforeConfig, afterConfig) {
			return true
		}
	}

	return false
}

func loadAutoscalerCloudInit(cloudInit string) (talosconfig.Provider, error) {
	workerYAML, err := decodeAutoscalerCloudInit(cloudInit)
	if err != nil {
		return nil, err
	}

	provider, err := configloader.NewFromBytes(workerYAML)
	if err != nil {
		return nil, fmt.Errorf("load autoscaler worker config: %w", err)
	}

	if provider.Machine() == nil {
		return nil, ErrNilWorkerConfig
	}

	return provider, nil
}

// systemEncryptionDiffers compares the encryption provider of the partitions a server gets
// at first boot, wherever the config declares it.
func systemEncryptionDiffers(before, after talosconfig.Provider) bool {
	return slices.ContainsFunc(
		[]string{constants.StatePartitionLabel, constants.EphemeralPartitionLabel},
		func(volume string) bool {
			return systemVolumeEncryptionProvider(before, volume) !=
				systemVolumeEncryptionProvider(after, volume)
		},
	)
}

func systemVolumeEncryptionProvider(provider talosconfig.Provider, volume string) string {
	encryption := systemVolumeEncryption(provider, volume)
	if encryption == nil {
		return ""
	}

	return encryption.Provider().String()
}

// PendingServerReplacement reports whether the next update deletes autoscaler servers although
// the configuration does not say so: an earlier update left them, or a removed pool whose
// servers have the old setup is configured again.
func (p *Provisioner) PendingServerReplacement(
	ctx context.Context,
	clusterName string,
) (bool, error) {
	if p.hetznerOpts == nil || p.omniOpts != nil || !p.hetznerOpts.NodeAutoscalerEnabled {
		return false, nil
	}

	clientset, err := p.newSecretKubeclient("unfinished autoscaler server replacement")
	if err != nil {
		return false, err
	}

	secret, err := readAutoscalerConfigSecret(ctx, clientset)
	if err != nil {
		return false, err
	}

	// The servers are not listed yet, and the autoscaler can create one at any moment.
	if secret.Annotations[autoscalerRecyclePendingAnnotation] == autoscalerRecycleEveryServer {
		return true, nil
	}

	return p.hasListedServers(ctx, clusterName, secret)
}

// hasListedServers reports whether a server that the Secret lists for replacement still exists
// in a configured pool. That includes the servers of a removed pool that is configured again.
func (p *Provisioner) hasListedServers(
	ctx context.Context,
	clusterName string,
	secret *corev1.Secret,
) (bool, error) {
	listed, err := removedPoolServerIDs(secret)
	if err != nil {
		return false, err
	}

	if mark := secret.Annotations[autoscalerRecyclePendingAnnotation]; mark != "" {
		marked, parseErr := parseAutoscalerRecycleMark(mark)
		if parseErr != nil {
			return false, parseErr
		}

		listed = append(listed, marked...)
	}

	if len(listed) == 0 {
		return false, nil
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return false, err
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, p.resolveClusterName(clusterName))
	if err != nil {
		return false, fmt.Errorf("listing servers to replace: %w", err)
	}

	configured, _ := p.splitRestoredPoolServers(listed, servers)

	return len(configured) > 0, nil
}
