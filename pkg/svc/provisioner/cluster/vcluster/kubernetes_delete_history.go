package vclusterprovisioner

import (
	"context"
	"fmt"
	"strconv"

	helmaction "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/release/common"
	helmrelease "helm.sh/helm/v4/pkg/release/v1"
	helmstorage "helm.sh/helm/v4/pkg/storage"
	helmdriver "helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
)

func purgeUninstalledNestedVClusterHistory(
	ctx context.Context,
	host kubernetes.Interface,
	cfg *helmaction.Configuration,
	release *helmrelease.Release,
) error {
	list := metav1.ListOptions{LabelSelector: "owner=helm,name=" + release.Name}

	var (
		stored       runtime.Object
		deleteRecord func(context.Context, string, metav1.DeleteOptions) error
		err          error
	)

	switch cfg.Releases.Driver.(type) {
	case *helmdriver.ConfigMaps:
		maps := host.CoreV1().ConfigMaps(release.Namespace)
		stored, err = maps.List(ctx, list)
		deleteRecord = maps.Delete
	case *helmdriver.Secrets:
		secrets := host.CoreV1().Secrets(release.Namespace)
		stored, err = secrets.List(ctx, list)
		deleteRecord = secrets.Delete
	default:
		return nestedVClusterHistoryChanged(release)
	}

	if err != nil {
		return fmt.Errorf("list uninstalled vCluster Helm records: %w", err)
	}

	records, err := nestedVClusterHistoryRecords(stored, release)
	if err != nil {
		return err
	}

	for _, record := range records {
		uid, version := record.GetUID(), record.GetResourceVersion()

		err = deleteRecord(ctx, record.GetName(), metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("remove uninstalled vCluster Helm record: %w", err)
		}
	}

	return nil
}

// Keep the newest record until all other history is removed. If deletion
// fails partway through, the uninstalled revision still describes the retry.
func nestedVClusterHistoryRecords(
	stored runtime.Object,
	release *helmrelease.Release,
) ([]metav1.Object, error) {
	items, err := meta.ExtractList(stored)
	if err != nil {
		return nil, fmt.Errorf("read uninstalled vCluster Helm records: %w", err)
	}

	records := make([]metav1.Object, 0, len(items))

	var latest metav1.Object

	for _, item := range items {
		record, err := meta.Accessor(item)
		if err != nil {
			return nil, fmt.Errorf("read uninstalled vCluster Helm record identity: %w", err)
		}

		version, err := strconv.Atoi(record.GetLabels()["version"])
		if err != nil || version > release.Version ||
			!isNestedVClusterHistoryRecord(record, release, version) {
			return nil, nestedVClusterHistoryChanged(release)
		}

		if version == release.Version {
			latest = record

			continue
		}

		records = append(records, record)
	}

	if latest == nil || latest.GetLabels()["status"] != common.StatusUninstalled.String() {
		return nil, nestedVClusterHistoryChanged(release)
	}

	return append(records, latest), nil
}

func isNestedVClusterHistoryRecord(
	record metav1.Object, release *helmrelease.Release, version int,
) bool {
	labels := record.GetLabels()
	expected := fmt.Sprintf("%s.%s.v%d", helmstorage.HelmStorageType, release.Name, version)

	return version > 0 && record.GetNamespace() == release.Namespace &&
		record.GetName() == expected && labels["owner"] == "helm" && labels["name"] == release.Name &&
		record.GetUID() != "" && record.GetResourceVersion() != ""
}

func nestedVClusterHistoryChanged(release *helmrelease.Release) error {
	return fmt.Errorf(
		"%q in %q: %w",
		release.Name,
		release.Namespace,
		errNestedVClusterReleaseRestored,
	)
}
