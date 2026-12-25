package k9s

import (
	"os"

	k9scmd "github.com/derailed/k9s/cmd"
	"github.com/devantler-tech/ksail/v7/pkg/client/klogutil"
	"github.com/spf13/cobra"
)

// silenceKlog redirects klog output away from stderr so client-go log lines
// (e.g. reflector "Failed to watch" errors) do not corrupt the k9s TUI.
//
// The upstream k9s binary performs the same setup from its own main.go
// init(). Because ksail embeds only the k9s cmd/ subpackage, that init is
// never executed and klog writes directly to stderr while the alternate
// screen is active, producing the garbled output reported in
// `ksail cluster connect`. It delegates to the shared klogutil helper that is
// also invoked once at CLI startup.
func silenceKlog() {
	klogutil.Silence()
}

// Client wraps k9s command functionality.
type Client struct {
	// execute runs k9s, which reads its arguments from os.Args.
	execute func()
}

// NewClient creates a new k9s client instance with the default executor.
func NewClient() *Client {
	return NewClientWithExecutor(k9scmd.Execute)
}

// NewClientWithExecutor creates a client that calls execute in place of k9s. Tests use it to read
// the arguments k9s would receive.
func NewClientWithExecutor(execute func()) *Client {
	return &Client{execute: execute}
}

// CreateConnectCommand creates a k9s command with all its flags and behavior.
func (c *Client) CreateConnectCommand(kubeConfigPath, context string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "connect",
		Short: "Connect to cluster with k9s",
		Long:  "Launch k9s terminal UI to interactively manage your Kubernetes cluster.",
		RunE: func(_ *cobra.Command, args []string) error {
			return c.runK9s(kubeConfigPath, context, args)
		},
		SilenceUsage: true,
		// The arguments belong to k9s, so this command must not parse them.
		DisableFlagParsing: true,
	}

	return cmd
}

func (c *Client) runK9s(kubeConfigPath, context string, args []string) error {
	// Set up os.Args to pass flags to k9s
	originalArgs := os.Args

	defer func() {
		os.Args = originalArgs
	}()

	// Build arguments for k9s
	k9sArgs := []string{"k9s"}

	// Add kubeconfig flag if provided
	if kubeConfigPath != "" {
		k9sArgs = append(k9sArgs, "--kubeconfig", kubeConfigPath)
	}

	// Add context flag if provided
	if context != "" {
		k9sArgs = append(k9sArgs, "--context", context)
	}

	// A second "--" was once needed to get flags this far. Drop it, or k9s would ignore every
	// flag after it, such as --readonly.
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}

	// Append all additional arguments passed by user
	k9sArgs = append(k9sArgs, args...)

	// Set os.Args for k9s to parse
	os.Args = k9sArgs

	// Prevent client-go klog messages from leaking onto the TUI.
	silenceKlog()

	// Execute k9s.
	c.execute()

	return nil
}
