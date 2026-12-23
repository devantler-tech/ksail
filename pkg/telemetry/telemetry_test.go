package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/go-logr/logr/funcr"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	collector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var errPrivate = errors.New("cannot read /home/jane/acme/kubeconfig with token hunter2")

type exitCodeError struct{}

func (exitCodeError) Error() string      { return "differences found" }
func (exitCodeError) KSailExitCode() int { return 2 }

// server records the requests it gets.
type server struct {
	*httptest.Server

	requests atomic.Int32
	body     atomic.Value
	header   atomic.Value
}

func newServer(t *testing.T, handle http.HandlerFunc) *server {
	t.Helper()

	recorder := &server{}
	recorder.Server = httptest.NewTLSServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			body, _ := io.ReadAll(request.Body)

			recorder.requests.Add(1)
			recorder.body.Store(body)
			recorder.header.Store(request.Header.Clone())

			if handle != nil {
				handle(writer, request)
			}
		},
	))
	t.Cleanup(recorder.Close)

	return recorder
}

func newClient(
	t *testing.T,
	target *server,
	setting string,
	env map[string]string,
) *telemetry.Client {
	t.Helper()

	path := filepath.Join(t.TempDir(), ".ksail", "telemetry")
	if setting != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(setting), 0o600))
	}

	return &telemetry.Client{
		Version:     "7.219.14",
		Endpoint:    target.URL,
		SettingPath: path,
		HTTPClient:  target.Client(),
		Getenv:      func(key string) string { return env[key] },
	}
}

// run executes args against a small command tree and finishes the run, as main does.
func run(client *telemetry.Client, result error, args ...string) {
	runAndAsk(client, result, telemetry.Terminal{}, args...)
}

// runAndAsk is run with a terminal where the user can be asked.
func runAndAsk(
	client *telemetry.Client,
	result error,
	terminal telemetry.Terminal,
	args ...string,
) {
	root := &cobra.Command{Use: "ksail", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().Bool(flags.ExperimentalFlagName, false, "")

	cluster := &cobra.Command{
		Use: "cluster", RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	create := &cobra.Command{
		Use: "create", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if errors.Is(result, os.ErrInvalid) {
				telemetry.NoteConfig(cmd.Context(), nil, result)

				return result
			}

			config := v1alpha1.NewCluster()
			config.Name = "acme-production"
			config.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
			config.Spec.Cluster.Provider = v1alpha1.ProviderHetzner
			config.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineFlux
			telemetry.NoteConfig(cmd.Context(), config, nil)

			return result
		},
	}
	create.Flags().String("name", "", "")

	info := &cobra.Command{
		Use:  "info",
		RunE: func(*cobra.Command, []string) error { return result },
	}
	trial := experimental.Guard(
		&cobra.Command{Use: "trial", RunE: func(*cobra.Command, []string) error { return result }},
	)
	setting := &cobra.Command{Use: "telemetry"}
	setting.AddCommand(
		&cobra.Command{Use: "off", RunE: func(*cobra.Command, []string) error { return nil }},
	)

	cluster.AddCommand(create, info, trial)
	root.AddCommand(cluster, setting)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(args)

	telemetryRun := client.StartRun(root)

	executed, err := root.ExecuteC()
	telemetryRun.Finish(executed, err)
	telemetryRun.Ask(executed, err, terminal)
}

// attributes decodes the request and fails if it holds anything outside the contract.
func attributes(t *testing.T, body []byte) map[string]string {
	t.Helper()

	var request collector.ExportMetricsServiceRequest

	require.NoError(t, proto.Unmarshal(body, &request))
	require.Len(t, request.GetResourceMetrics(), 1)

	resource := request.GetResourceMetrics()[0]
	assert.Empty(t, resource.GetResource().GetAttributes(), "the resource must stay empty")
	require.Len(t, resource.GetScopeMetrics(), 1)
	assert.Empty(t, resource.GetScopeMetrics()[0].GetScope().GetName())
	require.Len(t, resource.GetScopeMetrics()[0].GetMetrics(), 1)

	metric := resource.GetScopeMetrics()[0].GetMetrics()[0]
	assert.Equal(t, "ksail.operations", metric.GetName())
	require.Len(t, metric.GetSum().GetDataPoints(), 1)

	point := metric.GetSum().GetDataPoints()[0]
	assert.EqualValues(t, 1, point.GetAsInt())
	assert.Empty(t, point.GetExemplars())

	result := map[string]string{}

	for _, item := range point.GetAttributes() {
		if item.GetKey() == "experimental" {
			result[item.GetKey()] = strconv.FormatBool(item.GetValue().GetBoolValue())
		} else {
			result[item.GetKey()] = item.GetValue().GetStringValue()
		}
	}

	return result
}

// shown reads the attributes from the text that `ksail telemetry status` prints.
func shown(event telemetry.Event) map[string]string {
	result := map[string]string{}

	for line := range strings.Lines(event.String()) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
		result[key] = value
	}

	return result
}

func sent(t *testing.T, target *server) map[string]string {
	t.Helper()
	require.EqualValues(t, 1, target.requests.Load(), "want exactly one request")

	body, ok := target.body.Load().([]byte)
	require.True(t, ok)

	return attributes(t, body)
}

func TestNothingIsSentUnlessTheUserTurnedItOn(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		setting string
		env     map[string]string
		change  func(client *telemetry.Client)
		args    []string
	}{
		"never asked":           {},
		"turned off":            {setting: "off\n"},
		"unreadable setting":    {setting: "yes please"},
		"DO_NOT_TRACK wins":     {setting: "on\n", env: map[string]string{"DO_NOT_TRACK": "1"}},
		"DO_NOT_TRACK any text": {setting: "on\n", env: map[string]string{"DO_NOT_TRACK": "true"}},
		"development build": {
			setting: "on\n", change: func(client *telemetry.Client) { client.Version = "dev" },
		},
		"snapshot build": {
			setting: "on\n", change: func(client *telemetry.Client) { client.Version = "7.1.0-next" },
		},
		"no server": {
			setting: "on\n", change: func(client *telemetry.Client) { client.Endpoint = "" },
		},
		"no home directory": {
			setting: "on\n", change: func(client *telemetry.Client) { client.SettingPath = "" },
		},
		"help":                {setting: "on\n", args: []string{"cluster", "create", "--help"}},
		"command group":       {setting: "on\n", args: []string{"cluster"}},
		"unknown command":     {setting: "on\n", args: []string{"hunter2"}},
		"shell completion":    {setting: "on\n", args: []string{"__complete", "cluster", ""}},
		"telemetry's own off": {setting: "on\n", args: []string{"telemetry", "off"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			target := newServer(t, nil)

			client := newClient(t, target, test.setting, test.env)
			if test.change != nil {
				test.change(client)
			}

			args := test.args
			if args == nil {
				args = []string{"cluster", "create"}
			}

			run(client, nil, args...)
			assert.Zero(t, target.requests.Load())
		})
	}
}

func TestAnUnencryptedServerIsNeverUsed(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	plain := httptest.NewServer(http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { requests.Add(1) },
	))
	t.Cleanup(plain.Close)

	client := newClient(t, newServer(t, nil), "on\n", nil)
	client.Endpoint = plain.URL

	run(client, nil, "cluster", "info")
	assert.Zero(t, requests.Load())
}

func TestSentEventHoldsOnlyTheContract(t *testing.T) {
	// These are for the user's own OpenTelemetry server. None may change or join the event.
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "user=hunter2")
	t.Setenv("OTEL_SERVICE_NAME", "hunter2")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=hunter2")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "authorization=hunter2")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "gzip")

	target := newServer(t, nil)
	client := newClient(t, target, "on\n", map[string]string{"DO_NOT_TRACK": "0"})

	run(client, errPrivate, "cluster", "create", "acme", "--name", "hunter2")

	got := sent(t, target)
	assert.Contains(t, []string{"darwin", "linux", "windows"}, got["os"])
	assert.Contains(t, []string{"amd64", "arm64"}, got["arch"])
	delete(got, "os")
	delete(got, "arch")
	assert.Equal(t, map[string]string{
		"schema": "1", "version": "7.219.14", "interface": "cli", "operation": "cluster.create",
		"distribution": "talos", "provider": "hetzner", "gitops": "flux", "experimental": "false",
		"outcome": "error", "error_class": "other", "duration": "<1s",
	}, got)

	header, ok := target.header.Load().(http.Header)
	require.True(t, ok)

	for key := range header {
		assert.Contains(
			t, []string{"Accept-Encoding", "Content-Length", "Content-Type", "User-Agent"}, key,
		)
	}

	assert.Equal(t, "ksail", header.Get("User-Agent"))
}

func TestTheUsersInvalidOpenTelemetrySettingsStayQuiet(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "::::")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "not a header")

	var complaints atomic.Int32

	otel.SetLogger(funcr.New(func(_, _ string) { complaints.Add(1) }, funcr.Options{}))

	target := newServer(t, nil)
	run(newClient(t, target, "on", nil), nil, "cluster", "create")

	assert.Equal(t, int32(1), target.requests.Load())
	assert.Zero(t, complaints.Load())
}

func TestPrivateValuesNeverReachAnEvent(t *testing.T) {
	t.Parallel()

	for _, private := range []string{
		"hunter2", "/home/jane/acme", "https://git.acme.example/repo", "jane@acme.example",
		"Talos acme", "cluster.create acme", "\"}]}", "",
	} {
		event, built := telemetry.NewEvent(telemetry.Facts{
			Version: "7.0.0", OS: private, Arch: private, Interface: private, Operation: private,
			Operations: []string{"cluster.create"}, Distribution: private, Provider: private,
			GitOps: private, Outcome: private, ErrorClass: private,
		})
		require.True(t, built)

		got := shown(event)
		assert.Len(t, got, 13)

		for _, key := range []string{"os", "arch", "interface", "operation", "outcome", "error_class"} {
			assert.Equal(t, "other", got[key], key)
		}

		want := "other"
		if private == "" {
			want = "none"
		}

		for _, key := range []string{"distribution", "provider", "gitops"} {
			assert.Equal(t, want, got[key], key)
		}

		_, built = telemetry.NewEvent(telemetry.Facts{Version: "7.0.0 " + private})
		assert.False(t, built, "a version that is not a release must stop the event")
	}
}

func TestOutcomeAndErrorClassComeFromTheErrorType(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		err            error
		args           []string
		outcome, class string
	}{
		"success":            {outcome: "ok", class: "none"},
		"own exit code":      {err: exitCodeError{}, outcome: "ok", class: "none"},
		"cancelled":          {err: fmt.Errorf("stop: %w", context.Canceled), outcome: "cancelled", class: "none"},
		"timeout":            {err: context.DeadlineExceeded, outcome: "error", class: "timeout"},
		"network":            {err: &net.OpError{Op: "dial", Err: errPrivate}, outcome: "error", class: "network"},
		"provider":           {err: hcloud.Error{Message: "hunter2"}, outcome: "error", class: "provider"},
		"configuration":      {err: os.ErrInvalid, outcome: "error", class: "config"},
		"unknown flag":       {args: []string{"--hunter2"}, outcome: "error", class: "usage"},
		"too many arguments": {args: []string{"a", "b"}, outcome: "error", class: "usage"},
		"missing flag value": {args: []string{"--name"}, outcome: "error", class: "usage"},
		"unclassified":       {err: errPrivate, outcome: "error", class: "other"},
		"kubernetes API error": {
			err:     apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "acme"),
			outcome: "error", class: "cluster",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			target := newServer(t, nil)
			run(
				newClient(t, target, "on\n", nil), test.err,
				append([]string{"cluster", "create"}, test.args...)...,
			)

			got := sent(t, target)
			assert.Equal(t, test.outcome, got["outcome"])
			assert.Equal(t, test.class, got["error_class"])
		})
	}
}

func TestExperimentalAndConfigFreeOperations(t *testing.T) {
	t.Parallel()

	target := newServer(t, nil)
	run(newClient(t, target, "on\n", nil), nil, "cluster", "trial", "--experimental")

	got := sent(t, target)
	assert.Equal(t, "cluster.trial", got["operation"])
	assert.Equal(t, "true", got["experimental"])
	assert.Equal(t, "none", got["distribution"])
}

func TestDurationBuckets(t *testing.T) {
	t.Parallel()

	for duration, want := range map[time.Duration]string{
		0: "<1s", time.Second: "1-10s", 10 * time.Second: "10-60s", time.Minute: "1-5m",
		5 * time.Minute: "1-5m", 5*time.Minute + 1: ">5m",
	} {
		event, built := telemetry.NewEvent(telemetry.Facts{Version: "v7.0.0", Duration: duration})
		require.True(t, built)

		assert.Equal(t, want, shown(event)["duration"], duration)
	}
}

func TestABrokenServerCannotHoldUpACommand(t *testing.T) {
	t.Parallel()

	const slack = 750 * time.Millisecond

	elsewhere := newServer(t, nil)

	for name, handle := range map[string]http.HandlerFunc{
		"hangs":  func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"errors": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"redirects": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
		},
	} {
		target := newServer(t, handle)
		client := newClient(t, target, "on\n", nil)

		started := time.Now()

		run(client, nil, "cluster", "info")
		assert.Less(t, time.Since(started), 250*time.Millisecond+slack, name)
		assert.EqualValues(
			t,
			1,
			target.requests.Load(),
			"%s: an event is sent once, never retried",
			name,
		)
	}

	assert.Zero(t, elsewhere.requests.Load(), "a redirect must not be followed")

	refusing := newServer(t, nil)
	client := newClient(t, refusing, "on\n", nil)
	refusing.Close()

	started := time.Now()

	run(client, nil, "cluster", "info")
	assert.Less(t, time.Since(started), 250*time.Millisecond+slack, "refuses")
}

func TestTheChoiceIsStoredAndNothingElse(t *testing.T) {
	t.Parallel()

	target := newServer(t, nil)
	client := newClient(t, target, "", nil)

	assert.False(t, client.Status().Enabled)
	require.NoError(t, client.Set(true))
	assert.True(t, client.Status().Enabled)

	run(client, nil, "cluster", "info")

	files, err := os.ReadDir(filepath.Dir(client.SettingPath))
	require.NoError(t, err)
	assert.Len(t, files, 1, "only the setting may be written")

	require.NoError(t, client.Set(false))
	assert.Equal(t, telemetry.Status{Reason: "you turned it off"}, client.Status())
}

func TestFinishNeverPanics(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "on\n", nil)
	telemetryRun := client.StartRun(&cobra.Command{Use: "ksail"})

	assert.NotPanics(t, func() { telemetryRun.Finish(nil, errPrivate) })
	assert.NotPanics(t, func() { telemetry.NoteConfig(context.Background(), nil, nil) })
}

func TestStartRunKeepsTheTraceOfTheCommand(t *testing.T) {
	t.Parallel()

	type key struct{}

	root := &cobra.Command{Use: "ksail"}
	root.SetContext(context.WithValue(t.Context(), key{}, "trace"))

	telemetry.NewClient("1.2.3", "").StartRun(root)
	assert.Equal(t, "trace", root.Context().Value(key{}))
}

func TestTheInterfaceIsTheOneThatStartedTheCommand(t *testing.T) {
	t.Parallel()

	for startedBy, want := range map[string]string{
		"": "cli", "vscode": "vscode", telemetry.InterfaceMCP: "mcp", "/home/jane": "other",
	} {
		target := newServer(t, nil)
		key, _, _ := strings.Cut(telemetry.StartedBy(""), "=")

		run(newClient(t, target, "on", map[string]string{key: startedBy}), nil, "cluster", "info")

		body, sent := target.body.Load().([]byte)
		require.True(t, sent)
		assert.Equal(t, want, attributes(t, body)["interface"])
	}
}
