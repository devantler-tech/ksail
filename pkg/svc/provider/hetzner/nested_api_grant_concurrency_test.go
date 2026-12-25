package hetzner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/testutil/firewalllocktest"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statefulFirewallServer serves one owned firewall for "test-cluster" whose rules
// set_rules replaces, so overlapping read-build-write sequences can be observed.
type statefulFirewallServer struct {
	*httptest.Server

	locks        firewalllocktest.Store
	mu           sync.Mutex
	rules        []schema.FirewallRule
	actionStatus string
}

func newStatefulFirewallServer(
	t *testing.T,
	readDelay time.Duration,
	actionStatus string,
) *statefulFirewallServer {
	t.Helper()

	sourceIPs := []string{"203.0.113.0/24"}
	state := &statefulFirewallServer{actionStatus: actionStatus, rules: []schema.FirewallRule{{
		Direction: "in",
		Protocol:  "tcp",
		Port:      new("6443"),
		SourceIPs: sourceIPs,
	}}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /firewalls", func(writer http.ResponseWriter, _ *http.Request) {
		state.mu.Lock()
		rules := append([]schema.FirewallRule(nil), state.rules...)
		state.mu.Unlock()

		// Answer late, so a second caller can read the same snapshot before this one writes.
		time.Sleep(readDelay)

		writeJSONResponse(t, writer, map[string]any{
			"firewalls": []map[string]any{{
				"id":     9,
				"name":   "test-cluster" + hetzner.FirewallSuffix,
				"labels": ownedFirewallLabels(),
				"rules":  rules,
			}},
		})
	})
	mux.HandleFunc(
		"POST /firewalls/9/actions/set_rules",
		func(writer http.ResponseWriter, request *http.Request) {
			state.setRules(t, writer, request)
		},
	)

	state.Server = httptest.NewServer(state.locks.Wrap(mux))
	t.Cleanup(state.Close)

	return state
}

func (s *statefulFirewallServer) grantedNestedClusters() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	granted := []string{}

	for _, rule := range s.rules {
		if rule.Description != nil {
			granted = append(granted, *rule.Description)
		}
	}

	return granted
}

func TestGrantNestedAPIPortConcurrentGrantsAreAllKept(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 50*time.Millisecond, "success")

	const grants = 4

	var workers sync.WaitGroup

	errs := make([]error, grants)

	for i := range grants {
		workers.Go(func() {
			// Each grant uses its own Provider: the guard must hold across instances.
			prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))
			_, errs[i] = prov.GrantNestedAPIPort(
				context.Background(), "test-cluster", "nested-"+strconv.Itoa(i), 30000+i,
			)
		})
	}

	workers.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}

	assert.Zero(t, srv.locks.Active(), "finished writers release their reservations")

	assert.ElementsMatch(t, []string{
		nestedGrantPrefix + "nested-0",
		nestedGrantPrefix + "nested-1",
		nestedGrantPrefix + "nested-2",
		nestedGrantPrefix + "nested-3",
	}, srv.grantedNestedClusters(), "no grant may be lost to an overlapping rule write")
}

func TestGrantNestedAPIPortKeepsReservationWhenActionCannotBeObserved(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 0, "running")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	_, err := prov.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-a", 30000)

	require.ErrorContains(t, err, "rule update outcome is unknown, firewall lock retained")
	assert.Equal(t, 1, srv.locks.Active())
	assert.Equal(t, 1, srv.locks.ActiveWithLabel(hetzner.LabelClusterName, "test-cluster"),
		"the cluster's own cleanup must be able to find a lock that stays behind")
}

func TestGrantNestedAPIPortKeepsReservationWhenProviderReportsLocked(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 0, "locked")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	_, err := prov.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-a", 30000)

	require.ErrorContains(t, err, "rule update outcome is unknown, firewall lock retained")
	assert.Equal(t, 1, srv.locks.Active())
}

func TestGrantNestedAPIPortRecoversReservationAfterCreateResponseFails(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 0, "success")
	handler := srv.Config.Handler
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodPost && request.URL.Path == "/firewalls" {
				handler.ServeHTTP(httptest.NewRecorder(), request)
				writeHcloudError(writer, http.StatusInternalServerError, "server_error")

				return
			}

			handler.ServeHTTP(writer, request)
		}),
	)
	t.Cleanup(server.Close)

	prov := hetzner.NewProvider(newTestHcloudClient(t, server.URL))

	_, err := prov.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-a", 30000)

	require.NoError(t, err)
	assert.Contains(t, srv.grantedNestedClusters(), nestedGrantPrefix+"nested-a")
	assert.Zero(t, srv.locks.Active(), "the recovered reservation is released")
}

func TestHostSyncAndNestedGrantChangesShareFirewallReservation(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 25*time.Millisecond, "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))
	_, err := prov.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-a", 30000)
	require.NoError(t, err)

	nextSources := []string{"198.51.100.0/24"}
	operations := []func(*hetzner.Provider) error{
		func(client *hetzner.Provider) error {
			return client.SyncFirewallRules(t.Context(), "test-cluster", nextSources)
		},
		func(client *hetzner.Provider) error {
			return client.RevokeNestedAPIPort(t.Context(), "test-cluster", "nested-a")
		},
		func(client *hetzner.Provider) error {
			_, grantErr := client.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-b", 30001)
			if grantErr != nil {
				return fmt.Errorf("grant nested API: %w", grantErr)
			}

			return nil
		},
	}

	var writers sync.WaitGroup

	errs := make([]error, len(operations))
	for index, operation := range operations {
		client := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

		writers.Go(func() {
			errs[index] = operation(client)
		})
	}

	writers.Wait()

	for _, writeErr := range errs {
		require.NoError(t, writeErr)
	}

	assert.Zero(t, srv.locks.Active())
	assert.NotContains(t, srv.grantedNestedClusters(), nestedGrantPrefix+"nested-a")

	srv.mu.Lock()
	defer srv.mu.Unlock()

	nestedRule := nestedGrantPrefix + "nested-b"
	found := false

	for _, rule := range srv.rules {
		if rule.Description != nil && *rule.Description == nestedRule {
			assert.Equal(t, nextSources, rule.SourceIPs)

			found = true
		}
	}

	assert.True(t, found, "the current nested cluster's rule must be retained")
}

// setRules replaces the served rules with the ones the request sends.
func (s *statefulFirewallServer) setRules(
	t *testing.T,
	writer http.ResponseWriter,
	request *http.Request,
) {
	t.Helper()

	assert.Equal(t, 1, s.locks.Active(), "provider reservation must cover each rule write")

	if s.actionStatus == "locked" {
		writeHcloudError(writer, http.StatusLocked, "locked")

		return
	}

	var body schema.FirewallActionSetRulesRequest

	err := json.NewDecoder(request.Body).Decode(&body)
	if err != nil {
		t.Errorf("decode set_rules request: %v", err)
	}

	rules := make([]schema.FirewallRule, 0, len(body.Rules))
	for _, rule := range body.Rules {
		rules = append(rules, schema.FirewallRule{
			Direction:   rule.Direction,
			Protocol:    rule.Protocol,
			Port:        rule.Port,
			SourceIPs:   rule.SourceIPs,
			Description: rule.Description,
		})
	}

	s.mu.Lock()
	s.rules = rules
	s.mu.Unlock()

	action := setRulesTestAction{ID: 77, Status: s.actionStatus, Progress: 100}
	writeJSONResponse(t, writer, map[string]any{"actions": []setRulesTestAction{action}})
}
