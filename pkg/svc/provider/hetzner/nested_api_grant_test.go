package hetzner_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nestedGrantPrefix = "KSail nested API: "

// hostAPIRule is the host's own Kubernetes API rule, restricted to one CIDR.
func hostAPIRule() map[string]any {
	return map[string]any{
		"direction":  "in",
		"protocol":   "tcp",
		"port":       "6443",
		"source_ips": []string{"203.0.113.0/24"},
	}
}

// nestedGrantRule is an existing grant for nested with a deliberately wide source, so a
// test can see whether the provider re-derives it from the host API rule.
func nestedGrantRule(nested, port string) map[string]any {
	return map[string]any{
		"direction":   "in",
		"protocol":    "tcp",
		"port":        port,
		"source_ips":  []string{"0.0.0.0/0"},
		"description": nestedGrantPrefix + nested,
	}
}

// sentRuleDetails reduces the rules sent to set_rules to port keys mapped to their sorted
// sources. Rules without a port are keyed by protocol; a nested grant's key adds its
// description, so a test sees which nested cluster each grant belongs to.
func (s *firewallRepairServer) sentRuleDetails(t *testing.T) map[string][]string {
	t.Helper()

	sent := s.sentRules.Load()
	require.NotNil(t, sent, "set_rules must have been called with a body")

	details := make(map[string][]string, len(*sent))

	for _, rule := range *sent {
		key := rule.Protocol
		if rule.Port != nil {
			key = *rule.Port
		}

		if rule.Description != nil && strings.HasPrefix(*rule.Description, nestedGrantPrefix) {
			key += " " + *rule.Description
		}

		sources := append([]string(nil), rule.SourceIPs...)
		sort.Strings(sources)
		details[key] = sources
	}

	return details
}

func TestGrantNestedAPIPortAddsSourceRestrictedRule(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("other", "31000"),
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	created, err := prov.GrantNestedAPIPort(
		context.Background(),
		"test-cluster",
		"nested-kind",
		30668,
	)

	require.NoError(t, err)
	assert.True(t, created, "no earlier grant existed")
	assert.Equal(t, map[string][]string{
		"6443":                                 {"203.0.113.0/24"},
		"31000 " + nestedGrantPrefix + "other": {"0.0.0.0/0"},
		"30668 " + nestedGrantPrefix + "nested-kind": {"203.0.113.0/24"},
	}, srv.sentRuleDetails(t),
		"the new grant inherits the host API sources and other rules are kept unchanged")
}

func TestGrantNestedAPIPortReplacesEarlierGrant(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("nested-kind", "30001"),
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	created, err := prov.GrantNestedAPIPort(
		context.Background(),
		"test-cluster",
		"nested-kind",
		30668,
	)

	require.NoError(t, err)
	assert.False(t, created, "replacing an earlier grant is not a new grant")
	assert.Equal(t, map[string][]string{
		"6443": {"203.0.113.0/24"},
		"30668 " + nestedGrantPrefix + "nested-kind": {"203.0.113.0/24"},
	}, srv.sentRuleDetails(t), "a nested cluster holds at most one grant")
}

func TestGrantNestedAPIPortRefusals(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rules   []map[string]any
		labels  map[string]string
		nested  string
		port    int
		wantErr error
	}{
		"unowned firewall": {
			rules: []map[string]any{hostAPIRule()}, labels: nil,
			nested: "nested-kind", port: 30668, wantErr: hetzner.ErrFirewallNotOwned,
		},
		"no Kubernetes API rule": {
			rules: []map[string]any{
				nestedGrantRule("other", "31000"),
			},
			labels:  ownedFirewallLabels(),
			nested:  "nested-kind",
			port:    30668,
			wantErr: hetzner.ErrNoKubernetesAPIRule,
		},
		"empty nested name": {
			rules: []map[string]any{hostAPIRule()}, labels: ownedFirewallLabels(),
			nested: "", port: 30668, wantErr: hetzner.ErrInvalidNestedAPIGrant,
		},
		"port out of range": {
			rules: []map[string]any{hostAPIRule()}, labels: ownedFirewallLabels(),
			nested: "nested-kind", port: 70000, wantErr: hetzner.ErrInvalidNestedAPIGrant,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := newFirewallRepairServer(t, test.rules, test.labels, "success")
			prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

			_, err := prov.GrantNestedAPIPort(
				context.Background(), "test-cluster", test.nested, test.port,
			)

			require.ErrorIs(t, err, test.wantErr)
			assert.False(t, srv.setRulesCalled.Load(), "a refused grant must not change any rule")
		})
	}
}

func TestGrantNestedAPIPortRefusesMissingFirewall(t *testing.T) {
	t.Parallel()

	prov := hetzner.NewProvider(newTestHcloudClient(t, newNoFirewallServer(t)))

	_, err := prov.GrantNestedAPIPort(context.Background(), "test-cluster", "nested-kind", 30668)

	require.ErrorIs(t, err, hetzner.ErrHostFirewallNotFound)
}

func TestRevokeNestedAPIPortRemovesOnlyThatGrant(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("nested-kind", "30668"),
		nestedGrantRule("other", "31000"),
	}, ownedFirewallLabels(), "success")

	var reserved, readAfterReservation atomic.Bool

	prov := newRetryTestProvider(
		t,
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch {
			case request.Method == http.MethodPost && request.URL.Path == "/firewalls":
				reserved.Store(true)
			case request.Method == http.MethodGet && request.URL.Path == "/firewalls" &&
				request.URL.Query().Get("name") == "test-cluster"+hetzner.FirewallSuffix:
				readAfterReservation.Store(reserved.Load())
			case request.Method == http.MethodPost && request.URL.Path == "/firewalls/9/actions/set_rules":
				assert.True(
					t,
					readAfterReservation.Load(),
					"re-read the firewall under the lock before writing",
				)
			}

			srv.Config.Handler.ServeHTTP(writer, request)
		}),
	)

	err := prov.RevokeNestedAPIPort(context.Background(), "test-cluster", "nested-kind")

	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		"6443":                                 {"203.0.113.0/24"},
		"31000 " + nestedGrantPrefix + "other": {"0.0.0.0/0"},
	}, srv.sentRuleDetails(t))
}

func TestRevokeNestedAPIPortIsNoOpWithoutFirewall(t *testing.T) {
	t.Parallel()

	missing := hetzner.NewProvider(newTestHcloudClient(t, newNoFirewallServer(t)))
	require.NoError(
		t,
		missing.RevokeNestedAPIPort(context.Background(), "test-cluster", "nested-kind"),
	)
}

func TestRevokeNestedAPIPortChecksLockForAbsentGrant(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name             string
		lockLookupStatus int
		wantAllocations  int32
		wantReads        int32
	}{
		{name: "no lock at quota", wantReads: 1},
		{name: "existing lock", lockLookupStatus: http.StatusOK, wantAllocations: 1, wantReads: 2},
		{name: "uncertain lock lookup", lockLookupStatus: http.StatusForbidden, wantAllocations: 1, wantReads: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			srv := newFirewallRepairServer(t, []map[string]any{
				hostAPIRule(),
				nestedGrantRule("other", "31000"),
			}, ownedFirewallLabels(), "success")

			var requests revokeFirewallRequests

			handler := requests.handler(
				t,
				srv.Config.Handler,
				test.lockLookupStatus,
				test.wantAllocations == 0,
			)
			prov := newRetryTestProvider(t, handler)
			err := prov.RevokeNestedAPIPort(t.Context(), "test-cluster", "nested-kind")

			assert.Equal(
				t,
				int32(1),
				requests.lockLookups.Load(),
				"read the exact firewall lock by name",
			)
			assert.Equal(t, test.wantAllocations, requests.allocations.Load(), "lock allocations")
			assert.Equal(t, test.wantReads, requests.firewallReads.Load(), "firewall reads")
			assert.False(t, srv.setRulesCalled.Load(), "revoking an absent grant changes nothing")
			require.NoError(t, err)
		})
	}
}

type revokeFirewallRequests struct {
	lockLookups   atomic.Int32
	allocations   atomic.Int32
	firewallReads atomic.Int32
}

func (requests *revokeFirewallRequests) handler(
	t *testing.T,
	next http.Handler,
	lockLookupStatus int,
	atQuota bool,
) http.Handler {
	t.Helper()

	const firewallName = "test-cluster" + hetzner.FirewallSuffix

	lockName := fmt.Sprintf("ksail-firewall-lock-%x", sha256.Sum256([]byte(firewallName)))

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/firewalls" {
			next.ServeHTTP(writer, request)

			return
		}

		switch request.Method {
		case http.MethodGet:
			switch request.URL.Query().Get("name") {
			case firewallName:
				if requests.firewallReads.Add(1) > 1 {
					assert.Positive(
						t,
						requests.allocations.Load(),
						"re-read the firewall under the lock",
					)
				}
			case lockName:
				requests.lockLookups.Add(1)

				if respondToRevokeLockLookup(t, writer, lockName, lockLookupStatus) {
					return
				}
			}
		case http.MethodPost:
			requests.allocations.Add(1)

			if atQuota {
				writeHcloudError(writer, http.StatusForbidden, "resource_limit_exceeded")

				return
			}
		}

		next.ServeHTTP(writer, request)
	})
}

// respondToRevokeLockLookup scripts the cases where the empty lock store cannot
// answer the probe. An existing lock is released before the next reservation.
func respondToRevokeLockLookup(
	t *testing.T,
	writer http.ResponseWriter,
	lockName string,
	status int,
) bool {
	t.Helper()

	switch status {
	case http.StatusOK:
		writeJSONResponse(t, writer, map[string]any{"firewalls": []map[string]any{{
			"id": 1000000, "name": lockName,
			"labels": map[string]string{
				"ksail.firewall-lock.owner": "another-operation",
				hetzner.LabelClusterName:    "test-cluster",
			},
		}}})
	case http.StatusForbidden:
		writeHcloudError(writer, http.StatusForbidden, "forbidden")
	default:
		return false
	}

	return true
}

// TestEnsureFirewallKeepsNestedGrants catches a host create or update removing the API
// grants of nested clusters it hosts, and checks the kept grants follow the host's
// current allowed CIDRs instead of keeping a wider source.
func TestEnsureFirewallKeepsNestedGrants(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("nested-kind", "30668"),
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	firewall, err := prov.EnsureFirewall(
		context.Background(), "test-cluster", []string{"198.51.100.0/24"},
	)

	require.NoError(t, err)
	require.NotNil(t, firewall)
	assert.Equal(t, map[string][]string{
		"50000": {"198.51.100.0/24"},
		"6443":  {"198.51.100.0/24"},
		"icmp":  {"0.0.0.0/0", "::/0"},
		"30668 " + nestedGrantPrefix + "nested-kind": {"198.51.100.0/24"},
	}, srv.sentRuleDetails(t))
	assert.Equal(t, []string{"30668", "50000", "6443"}, returnedPorts(firewall))
}

func TestSyncFirewallRulesKeepsNestedGrants(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("nested-kind", "30668"),
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	err := prov.SyncFirewallRules(context.Background(), "test-cluster", nil)

	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		"50000": {"0.0.0.0/0", "::/0"},
		"6443":  {"0.0.0.0/0", "::/0"},
		"icmp":  {"0.0.0.0/0", "::/0"},
		"30668 " + nestedGrantPrefix + "nested-kind": {"0.0.0.0/0", "::/0"},
	}, srv.sentRuleDetails(t))
}

// newNoFirewallServer serves an hcloud API with no firewalls and returns its URL.
func newNoFirewallServer(t *testing.T) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /firewalls", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, w, map[string]any{"firewalls": []map[string]any{}})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv.URL
}

// Clients that can reach the host API through any of its rules can reach the nested API too.
// Returning only the first rule's sources, or repeating a shared source, must fail this test.
func TestGrantNestedAPIPortInheritsSourcesOfEveryHostAPIRule(t *testing.T) {
	t.Parallel()

	second := hostAPIRule()
	second["source_ips"] = []string{"198.51.100.0/24", "203.0.113.0/24"}

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		second,
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	_, err := prov.GrantNestedAPIPort(context.Background(), "test-cluster", "nested-kind", 30668)
	require.NoError(t, err)

	sent := srv.sentRules.Load()
	require.NotNil(t, sent)

	var grantSources []string

	for _, rule := range *sent {
		if rule.Description != nil && *rule.Description == nestedGrantPrefix+"nested-kind" {
			grantSources = rule.SourceIPs
		}
	}

	assert.Equal(t, []string{"203.0.113.0/24", "198.51.100.0/24"}, grantSources)
}

// The firewall is the only record of a grant, so the check reads it and nothing else.
func TestHasNestedAPIGrantReadsTheFirewall(t *testing.T) {
	t.Parallel()

	srv := newFirewallRepairServer(t, []map[string]any{
		hostAPIRule(),
		nestedGrantRule("nested-kind", "30001"),
	}, ownedFirewallLabels(), "success")
	prov := hetzner.NewProvider(newTestHcloudClient(t, srv.URL))

	granted, err := prov.HasNestedAPIGrant(context.Background(), "test-cluster", "nested-kind")
	require.NoError(t, err)
	assert.True(t, granted)

	granted, err = prov.HasNestedAPIGrant(context.Background(), "test-cluster", "other")
	require.NoError(t, err)
	assert.False(t, granted, "another nested cluster's grant is not this one's")

	_, err = prov.HasNestedAPIGrant(context.Background(), "test-cluster", "")
	require.ErrorIs(t, err, hetzner.ErrInvalidNestedAPIGrant)
}
