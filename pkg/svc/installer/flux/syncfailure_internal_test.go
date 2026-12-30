package fluxinstaller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
)

const noNamespace = "Deployment/web namespace not specified: the server could not find the requested resource"

func TestSyncRefusalEndsTheWaitOnlyWhenItLasts(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

	tests := map[string]struct {
		answers map[time.Duration]string
		at      time.Duration
		end     bool
		reason  string
	}{
		"never refused": {nil, time.Hour, false, ""},
		"refused a moment ago": {
			map[time.Duration]string{0: noNamespace},
			time.Second,
			false,
			noNamespace,
		},
		"refused for the grace": {repeated(noNamespace), 3 * time.Minute, true, noNamespace},
		"another reason meanwhile": {
			map[time.Duration]string{0: "webhook is starting", 2 * time.Minute: noNamespace},
			2*time.Minute + 20*time.Second, false, noNamespace,
		},
		"accepted, now waiting for its pods": {
			map[time.Duration]string{0: "webhook is starting"}, 4 * time.Minute, false, "",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			refusal := &syncRefusal{}
			end := false

			for at := time.Duration(0); at <= test.at; at += time.Second {
				end = refusal.observe(test.answers[at], start.Add(at))
			}

			assert.Equal(t, test.end, end)

			if test.reason == "" {
				require.NoError(t, refusal.err())

				return
			}

			require.ErrorIs(t, refusal.err(), errSyncRefused)
			require.ErrorContains(t, refusal.err(), test.reason)
		})
	}
}

// repeated gives the same answer every 20 seconds, with nothing in between.
func repeated(answer string) map[time.Duration]string {
	answers := map[time.Duration]string{}

	for second := 0; second <= 180; second += 20 {
		answers[time.Duration(second)*time.Second] = answer
	}

	return answers
}

//nolint:paralleltest // Replaces the package's client.
func TestReadSyncRefusal(t *testing.T) {
	tests := map[string]struct {
		status, reason, want string
	}{
		"refused":            {"False", "ReconciliationFailed", noNamespace},
		"can't be built":     {"False", "BuildFailed", noNamespace},
		"no artifact yet":    {"False", "ArtifactFailed", ""},
		"unhealthy workload": {"False", "HealthCheckFailed", ""},
		"trying":             {"Unknown", "Progressing", ""},
		"applied":            {"True", "ReconciliationSucceeded", ""},
	}

	original := newUnstructuredClient

	t.Cleanup(func() { newUnstructuredClient = original })

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			kustomization := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
				"kind":       "Kustomization",
				"metadata":   map[string]any{"name": "flux-system", "namespace": "flux-system"},
				"status": map[string]any{"conditions": []any{
					map[string]any{
						"type":    "Ready",
						"status":  test.status,
						"reason":  test.reason,
						"message": noNamespace + "\n",
					},
				}},
			}}
			newUnstructuredClient = func(*rest.Config) (dynamic.Interface, error) {
				return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), kustomization), nil
			}

			assert.Equal(t, test.want, readSyncRefusal(context.Background(), &rest.Config{}))
		})
	}
}
