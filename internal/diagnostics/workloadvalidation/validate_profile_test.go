package workloadvalidation_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/metrics"
	"runtime/pprof"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/testutil/homeenv"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func BenchmarkWorkloadValidateConfiguration(b *testing.B) {
	config := os.Getenv("KSAIL_VALIDATE_BENCHMARK_CONFIG")
	if config == "" {
		b.Skip("set KSAIL_VALIDATE_BENCHMARK_CONFIG to a KSail configuration")
	}

	config, err := fsutil.EvalCanonicalPath(config)
	require.NoError(b, err)

	configDir := filepath.Dir(config)
	configRoot, err := os.OpenRoot(configDir)
	require.NoError(b, err)

	info, err := configRoot.Stat(filepath.Base(config))
	closeErr := configRoot.Close()

	require.NoError(b, err)
	require.NoError(b, closeErr)
	require.True(b, info.Mode().IsRegular(), "benchmark configuration must be a regular file")

	// This package runs without the workload unit tests' offline schema fixture
	// and proxy. Use a fresh home and cache so the benchmark measures cold validation.
	b.Cleanup(homeenv.Isolate())
	cacheDir := b.TempDir()
	b.Setenv("XDG_CACHE_HOME", cacheDir)
	b.Setenv("LocalAppData", cacheDir)
	b.Setenv("KUBECONFIG", filepath.Join(cacheDir, "kubeconfig"))

	if profile := os.Getenv("KSAIL_VALIDATE_BENCHMARK_HEAP_PROFILE"); profile != "" {
		profile, err := filepath.Abs(profile)
		require.NoError(b, err)

		done := make(chan error, 1)

		go func() { done <- sampleWorkloadLiveHeap(b.Context(), profile) }()

		b.Cleanup(func() { require.NoError(b, <-done) })
	}

	// Relative workload paths must resolve as they do when an operator runs
	// KSail from the configuration repository.
	b.Chdir(configDir)
	b.ReportAllocs()

	for b.Loop() {
		root := &cobra.Command{Use: "ksail", SilenceUsage: true, SilenceErrors: true}
		root.PersistentFlags().String(flags.ConfigFlagName, "", "Path to the KSail configuration")
		root.AddCommand(workload.NewWorkloadCmd())
		root.SetArgs([]string{"--config", config, "workload", "validate"})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)

		require.NoError(b, root.ExecuteContext(b.Context()))
	}
}

// sampleWorkloadLiveHeap keeps the heap profile from the highest sampled
// live-heap reading without triggering garbage collection during validation.
func sampleWorkloadLiveHeap(ctx context.Context, path string) error {
	const sampleInterval = 5 * time.Second

	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()

	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}

	var highestLiveBytes uint64

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			metrics.Read(samples)

			liveBytes := samples[0].Value.Uint64()
			if liveBytes <= highestLiveBytes {
				continue
			}

			var profile bytes.Buffer

			captureErr := pprof.WriteHeapProfile(&profile)
			if captureErr != nil {
				return fmt.Errorf("capture sampled validation heap: %w", captureErr)
			}

			// A killed validation leaves the last complete sample available.
			saveErr := fsutil.AtomicWriteFile(path, profile.Bytes(), 0o600)
			if saveErr != nil {
				return fmt.Errorf("save sampled validation heap: %w", saveErr)
			}

			highestLiveBytes = liveBytes
		}
	}
}
