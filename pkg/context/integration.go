// Package context provides CLI integration utilities
package context

import (
	"log/slog"
	"os"
)

// GetContextPrompt returns a prompt string for the current context (for REPL use)
func GetContextPrompt(logger *slog.Logger) string {
	manager := NewManager(logger)
	currentCtx := manager.Current()

	switch currentCtx {
	case ContextLocal:
		return "cargoship> "
	case ContextREPL:
		return "repl> "
	default:
		return "cargoship> "
	}
}

// DetectContextFromEnvironment attempts to detect context from environment variables
func DetectContextFromEnvironment() ExecutionContext {
	// Check for common environment variables that indicate context
	if os.Getenv("CARGOSHIP_REPL_MODE") != "" {
		return ContextREPL
	}

	// Default to local
	return ContextLocal
}
