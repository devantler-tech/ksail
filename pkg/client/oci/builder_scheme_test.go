package oci_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushUsesPlainHTTPForLocalRegistriesOnly(t *testing.T) {
	t.Parallel()

	for endpoint, want := range map[string]string{
		"localhost":                 "http",
		"LOCALHOST:5050":            "http",
		"127.0.0.2:5050":            "http",
		"[fd00::1]:5000":            "http",
		"registry.local:5000":       "http",
		"registry.default.svc:5000": "http",
		"registry.test:5000":        "http",
		"host.k3d.internal:5000":    "http",
		"localhost:5050":            "http",
		"127.0.0.1:5050":            "http",
		"0.0.0.0:5050":              "http",
		"[::1]:5050":                "http",
		"192.168.1.10:5000":         "http",
		"registry.localhost:5000":   "http",
		"kind-local-registry:5000":  "http",
		"host.docker.internal:5000": "http",
		"ghcr.io":                   "https",
		"docker.io":                 "https",
		"myorg":                     "https", // a repository on Docker Hub
		"registry.example.com:5000": "https",
		"203.0.113.10:5000":         "https",
		"[2001:db8::1]:5000":        "https",
		"registry.lan:5000":         "https",
		"local.example.com":         "https",
	} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()

			scheme, err := oci.ExportPushScheme(endpoint)

			require.NoError(t, err)
			assert.Equal(t, want, scheme)
		})
	}
}
