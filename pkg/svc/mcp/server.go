package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/devantler-tech/ksail/v7/pkg/toolgen"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

// Server configuration constants.
const (
	serverKeepAlive = 30 * time.Second
	serverPageSize  = 100
)

// ServerConfig contains configuration for the MCP server.
type ServerConfig struct {
	// Name is the server name.
	Name string
	// Version is the server version.
	Version string
	// RootCmd is the root Cobra command for tool generation.
	RootCmd *cobra.Command
	// Logger is the logger for the server (optional).
	Logger *slog.Logger
	// WorkingDirectory is the directory to run commands in (defaults to current directory).
	WorkingDirectory string
	// ExecutablePath is the executable used to run tool commands.
	// DefaultConfig resolves it to the running binary so tool calls work even
	// when the MCP client launches the server with a minimal PATH. When empty,
	// tool execution falls back to resolving the root command name via PATH.
	ExecutablePath string
}

// DefaultConfig returns a default server configuration.
func DefaultConfig(rootCmd *cobra.Command, version string) ServerConfig {
	return ServerConfig{
		Name:             "ksail-mcp",
		Version:          version,
		RootCmd:          rootCmd,
		Logger:           slog.New(slog.NewTextHandler(os.Stderr, nil)),
		WorkingDirectory: "",
		ExecutablePath:   toolgen.DefaultExecutablePath(),
	}
}

// NewServer creates and configures a new MCP server with KSail tools.
func NewServer(cfg ServerConfig) (*mcpsdk.Server, error) {
	opts := toolgen.DefaultOptions()
	if cfg.WorkingDirectory != "" {
		opts.WorkingDirectory = cfg.WorkingDirectory
	}

	opts.ExecutablePath = cfg.ExecutablePath
	opts.Environment = []string{telemetry.StartedBy(telemetry.InterfaceMCP)}
	opts.Logger = cfg.Logger

	toolDefs := toolgen.GenerateTools(cfg.RootCmd, opts)
	names := make([]string, len(toolDefs))

	for i, tool := range toolDefs {
		names[i] = tool.Name
	}

	toolList := strings.Join(names, ", ")
	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    cfg.Name,
		Version: cfg.Version,
	}, &mcpsdk.ServerOptions{
		Instructions: "KSail: one CLI to create Kubernetes clusters on your laptop or in the cloud " +
			"and deploy to them with GitOps. Local clusters only need Docker.\n\n" +
			"Workflow: init → create → [update|info|diagnose] → delete.\n" +
			"Tools: " + toolList + "\n" +
			"Cluster lifecycle tools use --name and optionally --kubeconfig to target a cluster. " +
			"Workload tools accept --context to target a kubeconfig context and --namespace for namespace scoping.",
		Logger:    cfg.Logger,
		KeepAlive: serverKeepAlive,
		PageSize:  serverPageSize,
	})

	toolgen.ToMCPTools(server, toolDefs, opts)

	return server, nil
}

// RunServer creates and runs an MCP server over stdio.
// This is the main entry point for the MCP server.
func RunServer(ctx context.Context, cfg ServerConfig) error {
	return runServer(ctx, cfg, &mcpsdk.StdioTransport{})
}

// runServer creates the server and runs it over the given transport. It blocks
// until the client disconnects or the context is cancelled.
func runServer(ctx context.Context, cfg ServerConfig, transport mcpsdk.Transport) error {
	server, err := NewServer(cfg)
	if err != nil {
		return fmt.Errorf("creating server: %w", err)
	}

	err = server.Run(ctx, transport)
	if err != nil {
		return fmt.Errorf("running server: %w", err)
	}

	return nil
}
