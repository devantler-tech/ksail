package k3dprovisioner_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func TestK3kFailedCreatePreservesPossiblyAcceptedExposure(t *testing.T) {
	t.Parallel()

	const (
		created = `{"apiVersion":"k3k.io/v1beta1","kind":"Cluster",
			"metadata":{"name":"demo","namespace":"k3k-demo",
				"labels":{"ksail.io/managed-by":"ksail","ksail.io/cluster":"demo"}}}`
		unrelated = `{"apiVersion":"k3k.io/v1beta1","kind":"Cluster",
			"metadata":{"name":"demo","namespace":"k3k-demo"}}`
		rejected = `{"apiVersion":"v1","kind":"Status","status":"Failure",
			"reason":"Forbidden","message":"fixture refused creation","code":403}`
		alreadyExists = `{"apiVersion":"v1","kind":"Status","status":"Failure",
			"reason":"AlreadyExists","message":"cluster already exists","code":409}`
		unavailable = `{"apiVersion":"v1","kind":"Status","status":"Failure",
			"reason":"ServiceUnavailable","message":"fixture status read unavailable","code":503}`
	)

	for _, testCase := range []struct {
		name         string
		postStatus   int
		postBody     string
		readBody     string
		readStatus   int
		keepExposure bool
	}{
		{"accepted before status error", http.StatusCreated, created, unavailable, http.StatusServiceUnavailable, true},
		{"creation rejected", http.StatusForbidden, rejected, "", http.StatusBadRequest, false},
		{"create outcome unknown", http.StatusServiceUnavailable, unavailable, "", http.StatusBadRequest, true},
		{"existing cluster is unrelated", http.StatusConflict, alreadyExists, unrelated, http.StatusOK, false},
		{"ownership unknown", http.StatusConflict, alreadyExists, unavailable, http.StatusServiceUnavailable, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := newK3kCreateFixture(t,
				k3kFixtureResponse(testCase.postStatus, testCase.postBody),
				k3kFixtureResponse(testCase.readStatus, testCase.readBody),
			)

			provisioner, err := k3dprovisioner.NewK3kProvisioner(
				k3dprovisioner.K3kProvisionerConfig{
					HostClientset: k8sfake.NewClientset(),
					RestConfig:    &rest.Config{Host: server.URL},
				},
			)
			require.NoError(t, err)

			keepExposure, err := provisioner.CreateAndWaitForClusterForTest(
				t.Context(),
				"demo",
				"k3k-demo",
				"192.0.2.1",
			)
			require.Error(t, err)
			assert.Equal(t, testCase.keepExposure, keepExposure)
		})
	}
}

func newK3kCreateFixture(t *testing.T, create, read http.HandlerFunc) *httptest.Server {
	t.Helper()

	const clusterPath = "/apis/k3k.io/v1beta1/namespaces/k3k-demo/clusters"

	mux := http.NewServeMux()
	mux.HandleFunc("POST "+clusterPath, create)
	mux.HandleFunc("GET "+clusterPath+"/demo", read)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server
}

func k3kFixtureResponse(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}
}
