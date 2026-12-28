package talosprovisioner

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCountVolumeCopiesOnReplacementDisks(t *testing.T) {
	t.Parallel()

	const key = "longhorn-system/test-volume"

	replicas := []unstructured.Unstructured{
		testDiskReplica("reused-node", "removed-disk"),
		testDiskReplica("reused-node", "new-disk"),
		testDiskReplica("next-node", "next-disk"),
	}
	names := poolServerNames{
		outgoing:     []string{"next-node"},
		retiredDisks: map[string]bool{"removed-disk": true},
	}
	disks := map[string]map[string]bool{
		"reused-node": {"removed-disk": true, "new-disk": true},
		"next-node":   {"next-disk": true},
	}

	copies, err := countVolumeCopies(replicas, names, disks)

	require.NoError(t, err)
	assert.Equal(t, int64(1), copies.healthy[key])
	assert.Equal(t, map[string]bool{"reused-node": true}, copies.elsewhere[key])
	assert.True(t, copies.held[key])
	assert.Equal(t, map[string]bool{"next-disk": true}, copies.diskIDs)

	delete(disks["reused-node"], "new-disk")

	copies, err = countVolumeCopies(replicas, names, disks)

	require.NoError(t, err)
	assert.Zero(
		t,
		copies.healthy[key],
		"a stale replica cannot count after the old disk is removed",
	)
}

func testDiskReplica(node, disk string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "longhorn-system"},
		"spec": map[string]any{
			"volumeName": "test-volume",
			"nodeID":     node,
			"diskID":     disk,
			"active":     true,
			"healthyAt":  "2026-12-03T12:45:39Z",
		},
	}}
}
