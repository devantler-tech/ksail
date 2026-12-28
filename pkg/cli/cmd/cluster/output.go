package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
)

// ErrUnsupportedOutputFormat is returned when the --output flag is set to an unsupported value.
var ErrUnsupportedOutputFormat = errors.New("unsupported --output format")

// outputFormatText is the default human-readable output format.
const outputFormatText = "text"

// outputFormatJSON is the machine-readable JSON output format.
const outputFormatJSON = "json"

// ChangeJSON is the JSON representation of a single configuration change.
// It is used by DiffJSONOutput for --output json mode.
type ChangeJSON struct {
	Field           string    `json:"field"`
	OldValue        string    `json:"oldValue"`
	NewValue        string    `json:"newValue"`
	Category        string    `json:"category"`
	Reason          string    `json:"reason"`
	ChangedSettings *[]string `json:"changedSettings,omitempty"`
	// Steps is how many version upgrades one after another reach the new version.
	Steps int `json:"steps,omitempty"`
}

// DiffJSONOutput is the JSON representation of the diff result, emitted when
// --output json is set. It is suitable for CI/MCP consumption.
type DiffJSONOutput struct {
	TotalChanges         int          `json:"totalChanges"`
	InPlaceChanges       []ChangeJSON `json:"inPlaceChanges"`
	RebootRequired       []ChangeJSON `json:"rebootRequired"`
	RecreateRequired     []ChangeJSON `json:"recreateRequired"`
	RollingRecreate      []ChangeJSON `json:"rollingRecreate"`
	WipeRequired         []ChangeJSON `json:"wipeRequired"`
	UnknownBaseline      []ChangeJSON `json:"unknownBaseline"`
	Notices              []string     `json:"notices,omitempty"`
	RequiresConfirmation bool         `json:"requiresConfirmation"`
}

// getOutputFormat returns the --output flag value from the command, defaulting to "text".
// The value is normalised to lower-case so that "--output JSON" is accepted.
// Safe to call even when the flag is not registered on cmd.
func getOutputFormat(cmd *cobra.Command) string {
	if cmd == nil {
		return outputFormatText
	}

	flag := cmd.Flags().Lookup("output")
	if flag == nil {
		return outputFormatText
	}

	return strings.ToLower(flag.Value.String())
}

// progressWriter returns the stream for human-readable progress and outcome
// text. With --output json, stdout carries exactly one machine-readable
// document, so that text goes to stderr instead, where the user still sees it;
// in text mode it stays on stdout.
func progressWriter(cmd *cobra.Command) io.Writer {
	if getOutputFormat(cmd) == outputFormatJSON {
		return cmd.ErrOrStderr()
	}

	return cmd.OutOrStdout()
}

// jsonDocument is the one machine-readable document a --output json run writes
// to its real stdout. While it is installed the command's stdout points at
// stderr, so progress text from every path — the in-place apply, a recreation's
// delete and create workflow, and anything else that writes to the command's
// stdout — cannot reach the stream the document is parsed from.
type jsonDocument struct {
	out     io.Writer
	emitted bool
}

// jsonDocumentKey is the context key under which the run's jsonDocument is stored.
type jsonDocumentKey struct{}

// reserveStdoutForJSONDocument gives a --output json run's real stdout to its
// JSON document alone and points the command's stdout at stderr for everything
// else, where the user still sees it. It returns the document (nil in text mode)
// and a function that restores the command's stdout and context; text mode is
// left untouched.
func reserveStdoutForJSONDocument(cmd *cobra.Command) (*jsonDocument, func()) {
	if getOutputFormat(cmd) != outputFormatJSON {
		return nil, func() {}
	}

	stdout := cmd.OutOrStdout()
	parent := cmd.Context()

	if parent == nil {
		parent = context.Background()
	}

	doc := &jsonDocument{out: stdout}

	cmd.SetContext(context.WithValue(parent, jsonDocumentKey{}, doc))
	cmd.SetOut(cmd.ErrOrStderr())

	return doc, func() {
		cmd.SetOut(stdout)
		cmd.SetContext(parent)
	}
}

// jsonDocumentWriter returns the stream a JSON document is written to: the
// reserved real stdout when reserveStdoutForJSONDocument installed one (marking
// the document emitted), otherwise the command's stdout.
func jsonDocumentWriter(cmd *cobra.Command) io.Writer {
	if ctx := cmd.Context(); ctx != nil {
		doc, ok := ctx.Value(jsonDocumentKey{}).(*jsonDocument)
		if ok {
			doc.emitted = true

			return doc.out
		}
	}

	return cmd.OutOrStdout()
}

// routeConfigLoadingProgress points config-loading progress at this run's
// progress stream. Config loading reports before the command's handler runs,
// through the writer captured when the command was built, so it is set on every
// run: for stdout to carry only the JSON document under --output json, and so a
// JSON run does not leave a later run's progress on stderr.
func routeConfigLoadingProgress(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
) {
	cfgManager.Writer = progressWriter(cmd)
}

// validateOutputFormat returns an error when the --output flag value is
// neither "text" nor "json".
func validateOutputFormat(cmd *cobra.Command) error {
	format := getOutputFormat(cmd)
	if format != outputFormatText && format != outputFormatJSON {
		return fmt.Errorf(
			"%w: %q (expected %q or %q)",
			ErrUnsupportedOutputFormat,
			format,
			outputFormatText,
			outputFormatJSON,
		)
	}

	return nil
}

// diffToJSON converts an UpdateResult to a DiffJSONOutput struct.
func diffToJSON(diff *clusterupdate.UpdateResult) DiffJSONOutput {
	convertChanges := func(changes []clusterupdate.Change) []ChangeJSON {
		result := make([]ChangeJSON, len(changes))

		for i, change := range changes {
			result[i] = ChangeJSON{
				Field:           change.Field,
				OldValue:        change.OldValue,
				NewValue:        change.NewValue,
				Category:        change.Category.String(),
				Reason:          change.Reason,
				ChangedSettings: change.ChangedSettings,
				Steps:           change.Steps,
			}
		}

		return result
	}

	return DiffJSONOutput{
		TotalChanges:         diff.TotalChanges(),
		InPlaceChanges:       convertChanges(diff.InPlaceChanges),
		RebootRequired:       convertChanges(diff.RebootRequired),
		RecreateRequired:     convertChanges(diff.RecreateRequired),
		RollingRecreate:      convertChanges(diff.RollingRecreate),
		WipeRequired:         convertChanges(diff.WipeRequired),
		UnknownBaseline:      convertChanges(diff.UnknownBaseline),
		Notices:              diff.Notices,
		RequiresConfirmation: diff.NeedsUserConfirmation(),
	}
}

// emitDiffJSON serialises diff as indented JSON and writes it to the stream
// jsonDocumentWriter selects: the real stdout a --output json run reserved.
func emitDiffJSON(cmd *cobra.Command, diff *clusterupdate.UpdateResult) {
	out := diffToJSON(diff)

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	// Keep '<', '>', '&' literal instead of \u-escaping them; this is CLI
	// output, not HTML.
	enc.SetEscapeHTML(false)

	err := enc.Encode(out)
	if err != nil {
		// Encoding a plain struct with only basic types never fails.
		notify.Errorf(cmd.ErrOrStderr(), "failed to marshal diff to JSON: %v", err)

		return
	}

	// enc.Encode already appends a trailing newline.
	_, _ = fmt.Fprint(jsonDocumentWriter(cmd), buf.String())
}
