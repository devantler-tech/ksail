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
)

var (
	errAutoscalerRecycleTemplateChanged = errors.New(
		"the autoscaler settings changed while its servers were replaced; run the update again",
	)
	errAutoscalerRecycleMarkInvalid = errors.New(
		"the " + autoscalerRecyclePendingAnnotation + " annotation on the " +
			autoscalerConfigSecretName + " Secret is neither \"" + autoscalerRecycleEveryServer +
			"\" nor a list of server IDs",
	)
)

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

// autoscalerTemplate returns the saved template that servers are about to be replaced for, or
// nothing when none are.
func (p *Provisioner) autoscalerTemplate(
	ctx context.Context,
	recycle bool,
) (map[string][]byte, error) {
	if !recycle {
		return nil, nil //nolint:nilnil // no template is needed
	}

	kubeclient, err := p.newSecretKubeclient("autoscaler server replacement")
	if err != nil {
		return nil, err
	}

	secret, err := kubeclient.CoreV1().Secrets(autoscalerConfigSecretNamespace).
		Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading autoscaler template: %w", err)
	}

	return secret.Data, nil
}

// completeAutoscalerRecycle removes the mark once every listed server is replaced. Servers
// of removed pools are not replaced, so those stay listed: they still have the old setup if
// their pool is restored. It fails and keeps the mark when another update saved a different
// template in the meantime.
func (p *Provisioner) completeAutoscalerRecycle(
	ctx context.Context,
	template map[string][]byte,
	removedPools []*hcloud.Server,
) error {
	return p.updateAutoscalerRecycleMark(ctx, func(secret *corev1.Secret) error {
		if !maps.EqualFunc(secret.Data, template, bytes.Equal) {
			return errAutoscalerRecycleTemplateChanged
		}

		mark := secret.Annotations[autoscalerRecyclePendingAnnotation]
		if mark == "" {
			return nil
		}

		left, err := markedServers(mark, removedPools)
		if err != nil {
			return err
		}

		if len(left) > 0 {
			setAutoscalerRecycleMark(secret, listServerIDs(left))
		} else {
			delete(secret.Annotations, autoscalerRecyclePendingAnnotation)
		}

		return nil
	})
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
func selectServersToRecycle(
	ctx context.Context,
	clientset kubernetes.Interface,
	template map[string][]byte,
	servers, removedPools []*hcloud.Server,
) ([]*hcloud.Server, error) {
	var selected []*hcloud.Server

	err := updateAutoscalerConfigSecret(ctx, clientset, func(secret *corev1.Secret) error {
		mark := secret.Annotations[autoscalerRecyclePendingAnnotation]
		if mark == "" {
			selected = nil

			return nil
		}

		if !maps.EqualFunc(secret.Data, template, bytes.Equal) {
			return errAutoscalerRecycleTemplateChanged
		}

		if mark == autoscalerRecycleEveryServer {
			setAutoscalerRecycleMark(
				secret, listServerIDs(slices.Concat(servers, removedPools)),
			)
		}

		var err error

		selected, err = markedServers(mark, servers)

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
	ids := make([]string, 0, len(servers))
	for _, server := range servers {
		ids = append(ids, strconv.FormatInt(server.ID, 10))
	}

	return strings.Join(ids, ",")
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
// Secret, and saves it when that changed its mark.
func updateAutoscalerConfigSecret(
	ctx context.Context,
	clientset kubernetes.Interface,
	change func(*corev1.Secret) error,
) error {
	secrets := clientset.CoreV1().Secrets(autoscalerConfigSecretNamespace)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := secrets.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
		if err != nil {
			return err //nolint:wrapcheck // wrapped below; RetryOnConflict inspects it
		}

		before := secret.Annotations[autoscalerRecyclePendingAnnotation]

		err = change(secret)
		if err != nil || secret.Annotations[autoscalerRecyclePendingAnnotation] == before {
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
