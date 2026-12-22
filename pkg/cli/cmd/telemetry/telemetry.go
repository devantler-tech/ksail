// Package telemetry implements `ksail telemetry`, which shows and changes whether KSail counts how it
// is used.
package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/buildmeta"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/spf13/cobra"
)

const exampleDuration = 42 * time.Second

// NewTelemetryCmd creates the telemetry command group. It is hidden while telemetry is experimental,
// and never offered to AI assistants, because the choice is the user's.
func NewTelemetryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telemetry",
		Short: "Show or change whether KSail counts how it is used",
		Long: `KSail can count which commands are used and whether they work. It is off until you ` +
			`turn it on. It never sends names, paths, configuration, error text or anything that ` +
			`identifies you or your machine. DO_NOT_TRACK=1 also keeps it off.`,
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		Annotations: map[string]string{
			annotations.AnnotationExclude: annotations.AnnotationValueTrue,
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	// Only turning it on needs --experimental. Turning it off must always work.
	cmd.AddCommand(experimental.Guard(newSetCmd("on", "Turn telemetry on", true)))
	cmd.AddCommand(newSetCmd("off", "Turn telemetry off", false))
	cmd.AddCommand(newStatusCmd())

	return cmd
}

func newClient() *telemetry.Client {
	return telemetry.NewClient(buildmeta.Version, buildmeta.TelemetryEndpoint)
}

func newSetCmd(use, short string, enabled bool) *cobra.Command {
	return &cobra.Command{
		Use:          use,
		Short:        short,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := newClient()

			err := client.Set(enabled)
			if err != nil {
				return fmt.Errorf("turn telemetry %s: %w", use, err)
			}

			notify.Successf(cmd.OutOrStdout(), "%s", describe(client))

			return nil
		},
	}
}

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "status",
		Short:        "Show whether telemetry is on, why, and what it sends",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			example, err := exampleEvent()
			if err != nil {
				return err
			}

			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s\n\nAn example of everything KSail sends when telemetry is on, once per command:\n\n%s\n",
				describe(newClient()),
				example,
			)
			if err != nil {
				return fmt.Errorf("print the telemetry status: %w", err)
			}

			return nil
		},
	}
}

func describe(client *telemetry.Client) string {
	status := client.Status()

	switch {
	case !status.Enabled:
		return "Telemetry is off: " + status.Reason + "."
	case !client.CanSend():
		return "Telemetry is on: " + status.Reason + ". This build sends nothing, " +
			"because it is not a release or has no server to send to."
	default:
		return "Telemetry is on: " + status.Reason + "."
	}
}

func exampleEvent() (string, error) {
	event, _ := telemetry.NewEvent(telemetry.Facts{
		Version:      "7.0.0",
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		Interface:    telemetry.InterfaceCLI,
		Operation:    "cluster.create",
		Operations:   []string{"cluster.create"},
		Distribution: "talos",
		Provider:     "docker",
		GitOps:       "flux",
		Outcome:      "ok",
		ErrorClass:   "none",
		Duration:     exampleDuration,
	})

	body, err := event.JSON()
	if err != nil {
		return "", fmt.Errorf("build the example: %w", err)
	}

	var indented bytes.Buffer

	err = json.Indent(&indented, body, "", "  ")
	if err != nil {
		return "", fmt.Errorf("format the example: %w", err)
	}

	return indented.String(), nil
}
