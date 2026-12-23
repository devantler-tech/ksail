package toolgen

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"time"
)

// enumValuer is implemented by flag Value types that provide valid enum values.
// This matches the EnumValuer interface in pkg/apis/cluster/v1alpha1/enum.go.
type enumValuer interface {
	ValidValues() []string
}

// defaulter is implemented by flag Value types that provide a default value.
type defaulter interface {
	Default() any
}

const (
	// defaultCommandTimeout is the default timeout for command execution.
	defaultCommandTimeout = 5 * time.Minute
)

// ToolOptions configures tool generation behavior.
type ToolOptions struct {
	// ExcludeCommands is a list of command paths to exclude (e.g., "ksail open chat").
	ExcludeCommands []string
	// ExcludeFlags is a list of flag names to exclude from tool schemas.
	// These flags still work at runtime — they're just hidden from the AI schema
	// to reduce token usage.
	ExcludeFlags []string
	// IncludeHidden includes hidden commands in tool generation.
	IncludeHidden bool
	// ExecutablePath is the executable used to run tool commands.
	// Production wiring (the MCP server and the chat assistant) sets it to
	// DefaultExecutablePath() so tool calls invoke the running ksail binary
	// regardless of PATH (MCP clients often launch servers with a minimal
	// environment). When empty, the executor falls back to the tool's
	// recorded root command name (PATH lookup).
	ExecutablePath string
	// Environment holds entries ("KEY=value") that are added to the environment of tool commands.
	Environment []string
	// CommandTimeout is the timeout for command execution.
	CommandTimeout time.Duration
	// WorkingDirectory is the directory to run commands in.
	WorkingDirectory string
	// OutputChan receives real-time output chunks from running commands.
	// If nil, output is only available after command completion.
	OutputChan chan<- OutputChunk
	// Logger is used for debug logging during command execution.
	// If nil, no logging is performed.
	Logger *slog.Logger
	// SessionLog is an optional shared reference to a session log function.
	// Set after session creation to enable SDK-native logging from tool handlers.
	// Tool handlers check if the function is set before calling.
	SessionLog *SessionLogRef
}

// SessionLogRef holds a session log function that can be set after session creation.
// It is safe for concurrent read/write access.
type SessionLogRef struct {
	mu sync.RWMutex
	fn func(ctx context.Context, message, level string)
}

// NewSessionLogRef creates a new empty SessionLogRef.
func NewSessionLogRef() *SessionLogRef {
	return &SessionLogRef{}
}

// Set configures the log function. Call after session creation.
func (r *SessionLogRef) Set(fn func(ctx context.Context, message, level string)) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.fn = fn
}

// Log sends a log message to the session. No-op if the function is not set.
// The function pointer is copied under the lock to avoid holding the lock
// during the (potentially blocking) callback invocation.
func (r *SessionLogRef) Log(ctx context.Context, message, level string) {
	r.mu.RLock()
	fn := r.fn
	r.mu.RUnlock()

	if fn != nil {
		fn(ctx, message, level)
	}
}

// OutputChunk represents a chunk of output from a running command.
type OutputChunk struct {
	ToolID string // Identifier for the tool that produced this output (for correlation)
	Source string // "stdout" or "stderr"
	Chunk  string // The actual output content
}

// DefaultOptions returns sensible default options for tool generation.
// With permission-based consolidation, commands are grouped by their permission
// annotations (read vs write) and scope (cluster, workload, tenant) so that
// many individual commands collapse into 5 consolidated tools: cluster_read,
// cluster_write, workload_read, workload_write, and tenant_write. The cipher
// subcommands are nested under workload, so they fold into workload_write.
func DefaultOptions() ToolOptions {
	return ToolOptions{
		ExcludeCommands: []string{
			// Meta commands - not useful as tools
			"ksail open chat",  // Chat interface, not a tool
			"ksail open mcp",   // MCP server itself, not a tool
			"ksail operator",   // Long-running operator server, not a tool
			"ksail completion", // Shell completion generator
			"ksail help",       // Help command, not a tool
			"ksail",            // Root command, not a tool
		},
		ExcludeFlags: []string{
			// kubectl global config flags rarely used by LLMs.
			// These are still accepted at runtime — just hidden from the AI schema.
			"cache-dir",
			"certificate-authority",
			"client-certificate",
			"client-key",
			"disable-compression",
			"insecure-skip-tls-verify",
			"insecure-skip-tls-verify-backend",
			"tls-server-name",
			"request-timeout",
			"as",
			"as-group",
			"as-uid",
			"as-user-extra",
			"token",
			"server",
			"user",
		},
		IncludeHidden:  false,
		CommandTimeout: defaultCommandTimeout,
	}
}

// DefaultExecutablePath resolves the running binary's path for tool execution.
// Returns "" when the path cannot be determined, in which case the executor
// falls back to resolving the tool's root command name via PATH.
// DefaultOptions deliberately leaves ToolOptions.ExecutablePath empty so
// library/test consumers with synthetic command trees stay hermetic;
// production entry points (MCP server, chat assistant) opt in explicitly.
func DefaultExecutablePath() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}

	return executable
}
