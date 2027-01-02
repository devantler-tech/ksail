package talosprovisioner_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/firewalllocktest"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ clusterprovisioner.UpdateChecker = (*talosprovisioner.Provisioner)(nil)

var errFixtureNodeUnread = errors.New("fixture node cannot be read")

const updateEncryptionPatch = "machine:\n  systemDiskEncryption:\n    ephemeral:\n" +
	"      provider: luks2\n      keys:\n        - nodeID: {}\n          slot: 0\n"

// The update command calls CheckUpdate before it upgrades any version, so a refusal has to come
// from there and not only from Update.
func TestCheckUpdateRefusesBeforeAnyChange(t *testing.T) {
	encrypted := sysctlPatch(updateEncryptionPatch)

	for name, test := range map[string]struct {
		patches []talosconfigmanager.Patch
		worker  string
		opts    clusterupdate.UpdateOptions
		readErr error
		refusal error
	}{
		"nothing to refuse": {worker: "cx22"},
		"a configuration that cannot be read": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			readErr: errFixtureNodeUnread, refusal: errFixtureNodeUnread,
		},
		"disk encryption": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			opts:    clusterupdate.UpdateOptions{AllowRollingRecreate: true},
			refusal: clusterupdate.ErrWipeRequired,
		},
		"disk encryption, allowed": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			opts: clusterupdate.UpdateOptions{Force: true},
		},
		"other workers": {
			worker: "cx32", refusal: clusterupdate.ErrRollingRecreateRequired,
		},
		"other workers, allowed": {
			worker: "cx32", opts: clusterupdate.UpdateOptions{AllowRollingRecreate: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

			provisioner, calls := checkUpdateFixture(t, test.patches, test.worker, test.readErr)

			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}

			err := provisioner.CheckUpdate(t.Context(), "fip-cluster", spec, spec, test.opts)
			require.ErrorIs(t, err, test.refusal)
			assert.Zero(t, calls.create.Load()+calls.assign.Load()+calls.del.Load())
		})
	}
}

func TestUpdateRefusesUnreadTalosConfig(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		patch    string
		field    string
		category clusterupdate.ChangeCategory
	}{
		"reboot": {
			patch:    "machine:\n  features:\n    diskQuotaSupport: false\n",
			field:    "machine.features.diskQuotaSupport",
			category: clusterupdate.ChangeCategoryRebootRequired,
		},
		"wipe": {
			patch:    updateEncryptionPatch,
			field:    talosprovisioner.FieldEphemeralEncryption,
			category: clusterupdate.ChangeCategoryWipeRequired,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(
				[]talosconfigmanager.Patch{sysctlPatch(test.patch)},
			)
			require.NoError(t, err)

			fixture := &updateInspectionFixture{}
			provisioner := fixture.newProvisioner(t, configs, "cx22")
			running := runningWithHostname(t, talosprovisioner.RoleControlPlane, "fip-cluster-cp-0")

			provisioner.WithNodeConfigFetcherForTest(
				func(context.Context, string) (talosconfig.Provider, error) { return running, nil },
			)

			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}
			plan, err := provisioner.DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
			require.NoError(t, err)
			require.True(
				t,
				slices.ContainsFunc(plan.AllChanges(), func(change clusterupdate.Change) bool {
					return change.Field == test.field && change.Category == test.category
				}),
				"expected %s in the plan",
				test.field,
			)

			provisioner.WithNodeConfigFetcherForTest(
				func(context.Context, string) (talosconfig.Provider, error) { return nil, errFixtureNodeUnread },
			)
			result, err := provisioner.Update(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
				clusterupdate.UpdateOptions{Planned: plan, Force: true, RollingReboot: true})
			require.ErrorIs(t, err, errFixtureNodeUnread)
			require.NotNil(t, result)
			assert.Empty(t, result.AppliedChanges)
			assert.Zero(t, fixture.firewallReads.Load(), "update must stop before apply")
			assert.Zero(t, fixture.writes.Load(), "update must issue no provider writes")
		})
	}
}

func TestUpdateRechecksHetznerServerTypes(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]bool{
		"inventory cannot be read": true,
		"worker already matches":   false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := &updateInspectionFixture{}
			// Use only the server inventory so this test isolates server-type inspection.
			provisioner := fixture.newProvisioner(t, nil, "cx32")
			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}
			plan, err := provisioner.Update(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
				clusterupdate.UpdateOptions{DryRun: true})
			require.NoError(t, err)
			require.Equal(
				t,
				[]string{"provider.hetzner.workerServerType"},
				changedFields(plan.RollingRecreate),
			)

			fixture.inventoryUnread.Store(unread)
			fixture.workerAlreadyReplaced.Store(!unread)

			result, err := provisioner.Update(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
				clusterupdate.UpdateOptions{Planned: plan, AllowRollingRecreate: true})
			require.NotNil(t, result)
			assert.Empty(t, result.AppliedChanges)
			assert.Empty(t, result.RollingRecreate)

			if unread {
				require.ErrorContains(t, err, "fixture server inventory cannot be read")
				assert.Zero(t, fixture.firewallReads.Load(), "update must stop before apply")
				assert.Zero(t, fixture.writes.Load(), "update must issue no provider writes")

				return
			}

			require.NoError(t, err)
			assert.EqualValues(t, 1, fixture.firewallReads.Load(), "update must reach apply")
			assert.EqualValues(
				t,
				2,
				fixture.writes.Load(),
				"only the firewall lock is created and released",
			)
		})
	}
}

type updateInspectionFixture struct {
	inventoryUnread       atomic.Bool
	workerAlreadyReplaced atomic.Bool
	// The firewall lookup is the first cloud request in the apply sequence.
	firewallReads atomic.Int32
	writes        atomic.Int32
}

func (fixture *updateInspectionFixture) newProvisioner(
	t *testing.T, configs *talosconfigmanager.Configs, workerType string,
) *talosprovisioner.Provisioner {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /floating_ips", fipUpdateFloatingIPsHandler(false, &fipUpdateCalls{}))
	mux.HandleFunc("GET /networks", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"networks":[]}`)
	})
	mux.HandleFunc("GET /firewalls", func(writer http.ResponseWriter, _ *http.Request) {
		fixture.firewallReads.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"firewalls":[]}`)
	})
	mux.HandleFunc("GET /servers", fixture.serveServers)

	var locks firewalllocktest.Store

	resources := locks.Wrap(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			assert.Equal(
				t,
				http.MethodGet,
				request.Method,
				"unexpected mutation of %s",
				request.URL.Path,
			)
			mux.ServeHTTP(writer, request)
		}),
	)
	url := serveCountingWrites(t, resources, &fixture.writes)

	return talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			ControlPlaneServerType: "cx22", WorkerServerType: workerType,
		}).
		WithInfraProvider(newFipUpdateProvider(url)).
		WithLogWriter(io.Discard)
}

func (fixture *updateInspectionFixture) serveServers(
	writer http.ResponseWriter,
	request *http.Request,
) {
	if fixture.inventoryUnread.Load() {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(writer, `{"error":{"code":"forbidden","message":`+
			`"fixture server inventory cannot be read"}}`)

		return
	}

	worker := fipUpdateWorkerServerJSON
	if fixture.workerAlreadyReplaced.Load() {
		worker = strings.Replace(worker, `"name":"cx22"`, `"name":"cx32"`, 1)
	}

	fipUpdateServersHandler([]string{fipUpdateControlPlaneServerJSON, worker})(writer, request)
}

// checkUpdateFixture returns a cluster of one control plane and one cx22 worker.
func checkUpdateFixture(
	t *testing.T, patches []talosconfigmanager.Patch, worker string, readErr error,
) (*talosprovisioner.Provisioner, *fipUpdateCalls) {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(patches)
	require.NoError(t, err)

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServerWithServers(
		t, false, calls, fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON,
	)
	running := runningWithHostname(t, talosprovisioner.RoleControlPlane, "fip-cluster-cp-0")
	provisioner := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			ControlPlaneServerType: "cx22", WorkerServerType: worker,
		}).
		WithInfraProvider(newFipUpdateProvider(server.URL)).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running, readErr
			},
		).
		WithLogWriter(io.Discard)
	withUnreachableEndpointProbe(provisioner)

	return provisioner, calls
}
