package telemetry

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

const (
	// metricName is a counter that goes up by one for each finished operation.
	metricName    = "ksail.operations"
	schemaVersion = "1"

	valueNone  = "none"
	valueOther = "other"

	// InterfaceCLI is a person or a script that runs a command.
	InterfaceCLI = "cli"
	// InterfaceTUI is the chat in the terminal.
	InterfaceTUI = "tui"
	// InterfaceMCP is an AI assistant that uses KSail as a tool.
	InterfaceMCP = "mcp"
	// InterfaceWeb is the chat in the web interface.
	InterfaceWeb = "web"

	outcomeOK        = "ok"
	outcomeError     = "error"
	outcomeCancelled = "cancelled"

	classUsage    = "usage"
	classConfig   = "config"
	classDocker   = "docker"
	classProvider = "provider"
	classNetwork  = "network"
	classTimeout  = "timeout"
	classCluster  = "cluster"
	classInternal = "internal"
)

// releaseVersion matches a published release. Anything else, such as "dev" or a snapshot, is a
// development build.
var releaseVersion = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$`)

// Facts describes one finished operation. Its strings are not trusted: [NewEvent] replaces every value
// that is not on the matching list.
type Facts struct {
	Version   string
	OS        string
	Arch      string
	Interface string
	// Operation must be one of Operations, the commands that KSail registers.
	Operation    string
	Operations   []string
	Distribution string
	Provider     string
	GitOps       string
	Experimental bool
	Outcome      string
	ErrorClass   string
	Duration     time.Duration
}

// Event is a finished operation in the only form that can be sent.
type Event struct {
	attributes []attribute.KeyValue
}

// NewEvent builds the event for facts. It returns false for a development build, which sends nothing.
func NewEvent(facts Facts) (Event, bool) {
	version := strings.TrimPrefix(facts.Version, "v")
	if !releaseVersion.MatchString(version) {
		return Event{}, false
	}

	return Event{attributes: []attribute.KeyValue{
		attribute.String("schema", schemaVersion),
		attribute.String("version", version),
		attribute.String("os", listed(facts.OS, []string{"darwin", "linux", "windows"})),
		attribute.String("arch", listed(facts.Arch, []string{"amd64", "arm64"})),
		attribute.String("interface", listed(facts.Interface, []string{
			InterfaceCLI, InterfaceTUI, "vscode", InterfaceMCP, "desktop", InterfaceWeb,
		})),
		attribute.String("operation", listed(facts.Operation, facts.Operations)),
		attribute.String(
			"distribution",
			listedOrNone(facts.Distribution, v1alpha1.ValidDistributions()),
		),
		attribute.String("provider", listedOrNone(facts.Provider, v1alpha1.ValidProviders())),
		attribute.String("gitops", listedOrNone(facts.GitOps, v1alpha1.ValidGitOpsEngines())),
		attribute.Bool("experimental", facts.Experimental),
		attribute.String(
			"outcome",
			listed(facts.Outcome, []string{outcomeOK, outcomeError, outcomeCancelled}),
		),
		attribute.String("error_class", listed(facts.ErrorClass, []string{
			valueNone, classUsage, classConfig, classDocker, classProvider,
			classNetwork, classTimeout, classCluster, classInternal,
		})),
		attribute.String("duration", durationBucket(facts.Duration)),
	}}, true
}

// String lists everything the event holds, one attribute on each line.
func (e Event) String() string {
	var text strings.Builder

	for _, item := range e.attributes {
		text.WriteString(string(item.Key) + ": " + item.Value.String() + "\n")
	}

	return text.String()
}

// metrics returns the event as one OpenTelemetry counter that went up by one. It is built here instead of
// by a meter provider, because a provider adds the user's OTEL_RESOURCE_ATTRIBUTES to everything.
func (e Event) metrics(now time.Time) *metricdata.ResourceMetrics {
	return &metricdata.ResourceMetrics{
		Resource: resource.Empty(),
		ScopeMetrics: []metricdata.ScopeMetrics{{
			Metrics: []metricdata.Metrics{{
				Name: metricName,
				Unit: "{operation}",
				Data: metricdata.Sum[int64]{
					Temporality: metricdata.DeltaTemporality,
					IsMonotonic: true,
					DataPoints: []metricdata.DataPoint[int64]{{
						Attributes: attribute.NewSet(e.attributes...),
						StartTime:  now,
						Time:       now,
						Value:      1,
					}},
				},
			}},
		}},
	}
}

func listed(value string, list []string) string {
	if slices.Contains(list, value) {
		return value
	}

	return valueOther
}

// listedOrNone reports a supported value in lower case, and an absent one as none.
func listedOrNone[T ~string](value string, supported []T) string {
	if value == "" {
		return valueNone
	}

	list := []string{valueNone}
	for _, item := range supported {
		list = append(list, strings.ToLower(string(item)))
	}

	return listed(strings.ToLower(value), list)
}

func durationBucket(duration time.Duration) string {
	switch {
	case duration < time.Second:
		return "<1s"
	case duration < 10*time.Second:
		return "1-10s"
	case duration < time.Minute:
		return "10-60s"
	case duration <= 5*time.Minute:
		return "1-5m"
	default:
		return ">5m"
	}
}
