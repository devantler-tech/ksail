package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
)

const (
	doNotTrackEnvVar = "DO_NOT_TRACK"
	// startedByEnvVar names the interface that started this KSail. The VS Code extension sets it too.
	startedByEnvVar = "KSAIL_STARTED_BY"

	settingOn       = "on"
	settingOff      = "off"
	settingAsked    = "asked"
	settingDirMode  = 0o700
	settingFileMode = 0o600

	// sendTimeout is the longest that telemetry may hold up a command.
	sendTimeout = 250 * time.Millisecond
)

// Client reads and stores the user's choice, and sends events when it allows that.
type Client struct {
	// Version is the build's version. Only a release sends events.
	Version string
	// Endpoint is the HTTPS address that receives events. A build without one sends nothing.
	Endpoint string
	// SettingPath is the file that holds the user's choice.
	SettingPath string
	// HTTPClient sends the event.
	HTTPClient *http.Client
	// Getenv reads the environment.
	Getenv func(key string) string
}

// NewClient returns the client for this user and build.
func NewClient(version, endpoint string) *Client {
	settingPath := ""

	home, err := os.UserHomeDir()
	if err == nil {
		settingPath = filepath.Join(home, ".ksail", "telemetry")
	}

	return &Client{
		Version:     version,
		Endpoint:    endpoint,
		SettingPath: settingPath,
		HTTPClient:  &http.Client{},
		Getenv:      os.Getenv,
	}
}

// StartedBy returns the environment entry for a KSail command that the given interface starts.
func StartedBy(name string) string {
	return startedByEnvVar + "=" + name
}

// Status is whether telemetry is on, and why.
type Status struct {
	Enabled bool
	Reason  string
}

// Status reads the user's choice. Everything except a readable "on" means off.
func (c *Client) Status() Status {
	if c.doNotTrack() {
		return Status{Reason: doNotTrackEnvVar + " is set"}
	}

	content, err := os.ReadFile(c.SettingPath)
	if errors.Is(err, os.ErrNotExist) {
		return Status{Reason: "you have not turned it on"}
	}

	switch setting := strings.TrimSpace(string(content)); {
	case err == nil && setting == settingOn:
		return Status{Enabled: true, Reason: "you turned it on"}
	case err == nil && setting == settingOff:
		return Status{Reason: "you turned it off"}
	case err == nil && setting == settingAsked:
		return Status{Reason: "you have not turned it on"}
	default:
		return Status{Reason: "the setting in " + c.SettingPath + " cannot be read"}
	}
}

// Set stores the user's choice.
func (c *Client) Set(enabled bool) error {
	setting := settingOff
	if enabled {
		setting = settingOn
	}

	return c.store(setting)
}

// CanSend reports whether this build has a server to send to.
func (c *Client) CanSend() bool {
	return releaseVersion.MatchString(strings.TrimPrefix(c.Version, "v")) &&
		strings.HasPrefix(c.Endpoint, "https://")
}

func (c *Client) doNotTrack() bool {
	switch c.Getenv(doNotTrackEnvVar) {
	case "", "0", "false":
		return false
	default:
		return true
	}
}

func (c *Client) store(setting string) error {
	err := os.MkdirAll(filepath.Dir(c.SettingPath), settingDirMode)
	if err != nil {
		return fmt.Errorf("create the settings directory: %w", err)
	}

	err = os.WriteFile(c.SettingPath, []byte(setting+"\n"), settingFileMode)
	if err != nil {
		return fmt.Errorf("store the telemetry setting: %w", err)
	}

	return nil
}

// send delivers the event once. A failure is dropped: telemetry never affects the user.
func (c *Client) send(event Event) {
	// The command's own context may already be cancelled, so this one stands alone.
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()

	// A redirect could take the event to another server.
	httpClient := *c.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// The exporter still reads those settings and prints a complaint about each invalid one.
	otel.SetLogger(logr.Discard())

	// Every option is set here because the exporter otherwise reads the user's own OTEL_* settings,
	// which are for another server and can hold credentials.
	exporter, err := otlpmetrichttp.New(
		ctx,
		otlpmetrichttp.WithEndpointURL(c.Endpoint),
		otlpmetrichttp.WithHeaders(map[string]string{"User-Agent": "ksail"}),
		otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression),
		otlpmetrichttp.WithTimeout(sendTimeout),
		otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig{Enabled: false}),
		otlpmetrichttp.WithHTTPClient(&httpClient),
	)
	if err != nil {
		return
	}

	_ = exporter.Export(ctx, event.metrics(time.Now()))
	_ = exporter.Shutdown(ctx)
}
