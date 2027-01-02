package hetzner_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deleteControlPlaneID int64 = 1
	deleteWorkerID       int64 = 2
	deletePoolServerID   int64 = 3
)

func TestDeleteNodesWithAutoscaler(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name             string
		failWorker       bool
		attachedServerID int64
	}{
		{name: "waits for owned servers then pool servers before infrastructure"},
		{name: "failed owned deletion leaves pools and infrastructure untouched", failWorker: true},
		{
			name:             "server attached on the fresh network read prevents network deletion",
			attachedServerID: 42,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			api := &clusterDeleteAPI{
				actions:          make(map[int64]string),
				failWorker:       testCase.failWorker,
				attachedServerID: testCase.attachedServerID,
			}
			prov := hetzner.NewProvider(newTestHcloudClient(t, api.start(t).URL))
			err := prov.DeleteNodesWithAutoscaler(
				t.Context(), autoscalerTestCluster, []string{autoscalerPoolA},
			)

			api.mu.Lock()
			defer api.mu.Unlock()

			if testCase.failWorker {
				require.ErrorIs(t, err, hetzner.ErrHetznerActionFailed)
				assert.False(t, api.poolListed)
				assert.NotContains(t, api.actions, deletePoolServerID)
				assert.False(t, api.infrastructureStarted)
				assert.False(t, api.networkDeleted)

				return
			}

			if testCase.attachedServerID != 0 {
				assert.Equal(t, "success", api.actions[deletePoolServerID])
				assert.NotContains(t, api.actions, testCase.attachedServerID)
				assert.False(t, api.networkDeleted)
				require.ErrorContains(t, err, "servers still attached")

				return
			}

			require.NoError(t, err)
			assert.False(
				t,
				api.replacement,
				"a living control plane replaced the deleted pool node",
			)
			assert.True(t, api.networkDeleted)
		})
	}
}

type clusterDeleteAPI struct {
	mu                    sync.Mutex
	actions               map[int64]string
	failWorker            bool
	poolListed            bool
	replacement           bool
	attachedServerID      int64
	infrastructureStarted bool
	loadBalancersListed   bool
	networkDeleted        bool
}

func (api *clusterDeleteAPI) start(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /servers", func(writer http.ResponseWriter, request *http.Request) {
		writeJSONResponse(
			t,
			writer,
			schema.ServerListResponse{Servers: api.listServers(t, request)},
		)
	})
	mux.HandleFunc("DELETE /servers/{id}", api.deleteServer(t))
	mux.HandleFunc("GET /actions", api.finishAction(t))
	mux.HandleFunc("GET /networks", func(writer http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, writer, api.networkList())
	})
	mux.HandleFunc("DELETE /networks/{id}", func(writer http.ResponseWriter, _ *http.Request) {
		assert.Equal(
			t,
			"success",
			api.actions[deletePoolServerID],
			"pool deletion must finish first",
		)
		api.networkDeleted = true

		writer.WriteHeader(http.StatusNoContent)
	})

	resources := []string{"placement_groups", "firewalls", "floating_ips", "load_balancers"}
	for _, resource := range resources {
		mux.HandleFunc("GET /"+resource, func(writer http.ResponseWriter, _ *http.Request) {
			if !api.infrastructureStarted {
				assert.Equal(t, "success", api.actions[deletePoolServerID],
					"pool deletion must finish before infrastructure cleanup starts")
			}

			api.infrastructureStarted = true
			api.loadBalancersListed = api.loadBalancersListed || resource == "load_balancers"

			writeJSONResponse(t, writer, map[string][]any{resource: {}})
		})
	}

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()

		mux.ServeHTTP(writer, request)
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return srv
}

func (api *clusterDeleteAPI) networkList() schema.NetworkListResponse {
	network := schema.Network{
		ID: autoscalerNetworkID, Name: autoscalerTestNetwork,
		Labels: hetzner.ResourceLabels(autoscalerTestCluster),
	}
	// Only the fresh read after load balancer discovery reports the survivor.
	if api.loadBalancersListed && api.attachedServerID != 0 {
		network.Servers = []int64{api.attachedServerID}
	}

	return schema.NetworkListResponse{Networks: []schema.Network{network}}
}

func (api *clusterDeleteAPI) deleteServer(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, request *http.Request) {
		serverID, err := strconv.ParseInt(request.PathValue("id"), 10, 64)
		if !assert.NoError(t, err) {
			writer.WriteHeader(http.StatusBadRequest)

			return
		}

		if serverID == deletePoolServerID && api.actions[deleteControlPlaneID] != "success" {
			api.replacement = true
		}

		api.actions[serverID] = "running"
		writeJSONResponse(t, writer, schema.ServerDeleteResponse{
			Action: schema.Action{ID: serverID, Command: "delete_server", Status: "running"},
		})
	}
}

func (api *clusterDeleteAPI) finishAction(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, request *http.Request) {
		serverID, err := strconv.ParseInt(request.URL.Query().Get("id"), 10, 64)
		if !assert.NoError(t, err) {
			writer.WriteHeader(http.StatusBadRequest)

			return
		}

		action := schema.Action{ID: serverID, Command: "delete_server", Status: "success"}
		if serverID == deleteWorkerID && api.failWorker {
			action.Status = "error"
			action.Error = &schema.ActionError{Code: "action_failed", Message: "deletion failed"}
		}

		api.actions[serverID] = action.Status
		writeJSONResponse(t, writer, schema.ActionListResponse{Actions: []schema.Action{action}})
	}
}

func (api *clusterDeleteAPI) listServers(t *testing.T, request *http.Request) []schema.Server {
	t.Helper()

	query := request.URL.Query()
	controlPlane := schemaServer(deleteControlPlaneID, "cp-1", autoscalerNetworkID)
	controlPlane.Labels = hetzner.NodeLabels(autoscalerTestCluster, hetzner.NodeTypeControlPlane, 0)
	worker := schemaServer(deleteWorkerID, "worker-1", autoscalerNetworkID)
	worker.Labels = hetzner.NodeLabels(autoscalerTestCluster, hetzner.NodeTypeWorker, 0)
	owned := hetzner.LabelOwned + "=true," + hetzner.LabelClusterName + "=" + autoscalerTestCluster

	switch {
	case query.Get("label_selector") == owned:
		return []schema.Server{controlPlane, worker}
	case query.Get("label_selector") == poolSelector(autoscalerPoolA):
		api.poolListed = true
		assert.Equal(t, "success", api.actions[deleteControlPlaneID],
			"pool discovery must wait for the control plane")
		assert.Equal(
			t,
			"success",
			api.actions[deleteWorkerID],
			"pool discovery must wait for the worker",
		)

		poolNode := inPool(
			schemaServer(deletePoolServerID, "as-1", autoscalerNetworkID),
			autoscalerPoolA,
		)

		return []schema.Server{poolNode}
	case query.Get("name") == controlPlane.Name:
		return []schema.Server{controlPlane}
	case query.Get("name") == worker.Name:
		return []schema.Server{worker}
	default:
		t.Errorf("unexpected server query %q", request.URL.RawQuery)

		return nil
	}
}
