package oci_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPagedRegistry serves a tag list that always links to another page, so a caller that follows
// every page never finishes. It fails the second page so the test stays bounded.
func newPagedRegistry(t *testing.T, firstPageStatus int) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	pages := &atomic.Int32{}
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			if !strings.HasSuffix(req.URL.Path, "/tags/list") {
				writer.WriteHeader(http.StatusOK)

				return
			}

			if pages.Add(1) > 1 {
				writer.WriteHeader(http.StatusInternalServerError)

				return
			}

			writer.Header().Set("Link", `</v2/org/app/tags/list?last=a&n=1>; rel="next"`)
			writer.WriteHeader(firstPageStatus)
			_, _ = fmt.Fprint(writer, `{"name":"org/app","tags":["a"]}`)
		}),
	)
	t.Cleanup(server.Close)

	return server, pages
}

func verifyPagedRegistry(t *testing.T, server *httptest.Server) error {
	t.Helper()

	//nolint:wrapcheck // the test asserts on the verifier's own error
	return oci.NewRegistryVerifier().VerifyAccess(t.Context(), oci.VerifyOptions{
		RegistryEndpoint: strings.TrimPrefix(server.URL, "http://"),
		Repository:       "org/app",
		Insecure:         true,
	})
}

func TestVerifyAccess_ReadsOnlyTheFirstTagPage(t *testing.T) {
	t.Parallel()

	server, pages := newPagedRegistry(t, http.StatusOK)

	require.NoError(t, verifyPagedRegistry(t, server))
	assert.Equal(t, int32(1), pages.Load())
}

func TestVerifyAccess_FirstTagPageDecidesAccess(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]error{
		http.StatusUnauthorized: oci.ErrRegistryAuthRequired,
		http.StatusForbidden:    oci.ErrRegistryPermissionDenied,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			server, _ := newPagedRegistry(t, status)

			require.ErrorIs(t, verifyPagedRegistry(t, server), want)
		})
	}
}
