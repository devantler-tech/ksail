package telemetry

import (
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/spf13/cobra"
)

type runKey struct{}

// Run follows one command from start to finish.
type Run struct {
	client       *Client
	started      time.Time
	cluster      *v1alpha1.Cluster
	configFailed bool
	helpShown    bool
}

// StartRun begins a run of root, which has not been executed yet.
func (c *Client) StartRun(root *cobra.Command) *Run {
	run := &Run{client: c, started: time.Now()}

	parent := root.Context()
	if parent == nil {
		parent = context.Background()
	}

	root.SetContext(context.WithValue(parent, runKey{}, run))

	help := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		run.helpShown = true

		help(cmd, args)
	})

	return run
}

// NoteConfig tells the run in ctx, if there is one, which cluster configuration the command loaded or
// that loading it failed.
func NoteConfig(ctx context.Context, cluster *v1alpha1.Cluster, err error) {
	if ctx == nil {
		return
	}

	run, ok := ctx.Value(runKey{}).(*Run)
	if !ok {
		return
	}

	run.configFailed = err != nil
	if err == nil {
		run.cluster = cluster
	}
}

// Finish sends the event for the executed command if the user turned telemetry on. Call it once the
// command's output and exit status are decided.
func (r *Run) Finish(executed *cobra.Command, err error) {
	// Telemetry must never change how a command ends.
	defer func() { _ = recover() }()

	if !r.client.CanSend() || !r.client.Status().Enabled {
		return
	}

	event, ok := r.event(executed, err)
	if ok {
		r.client.send(event)
	}
}

func (r *Run) event(executed *cobra.Command, err error) (Event, bool) {
	operation := operationName(executed)
	operations := Operations(executed.Root())

	// Showing help is not an operation, and a command group does nothing else.
	if r.helpShown || !slices.Contains(operations, operation) {
		return Event{}, false
	}

	outcome, class := classify(executed, err, r.configFailed)
	facts := Facts{
		Version:      r.client.Version,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		Interface:    cmp.Or(r.client.Getenv(startedByEnvVar), InterfaceCLI),
		Operation:    operation,
		Operations:   operations,
		Experimental: isExperimental(executed),
		Outcome:      outcome,
		ErrorClass:   class,
		Duration:     time.Since(r.started),
	}

	if r.cluster != nil {
		facts.Distribution = string(r.cluster.Spec.Cluster.Distribution)
		facts.Provider = string(r.cluster.Spec.Cluster.Provider)
		facts.GitOps = string(r.cluster.Spec.Cluster.GitOpsEngine)
	}

	return NewEvent(facts)
}

// Operations lists every command below root that can run, such as "cluster.create". Shell completion
// and the telemetry commands themselves are left out.
func Operations(root *cobra.Command) []string {
	var operations []string

	for _, command := range root.Commands() {
		name := command.Name()
		if name == "help" || name == "completion" || name == "telemetry" ||
			strings.HasPrefix(name, "__") {
			continue
		}

		if command.Runnable() {
			operations = append(operations, operationName(command))
		}

		operations = append(operations, Operations(command)...)
	}

	return operations
}

func operationName(command *cobra.Command) string {
	_, path, _ := strings.Cut(command.CommandPath(), " ")

	return strings.ReplaceAll(path, " ", ".")
}

func isExperimental(command *cobra.Command) bool {
	for ; command != nil; command = command.Parent() {
		if command.Annotations[annotations.AnnotationExperimental] == annotations.AnnotationValueTrue {
			return true
		}
	}

	return false
}
