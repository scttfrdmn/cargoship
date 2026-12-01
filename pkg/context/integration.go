// Package context provides CLI integration utilities
package context

import (
	"log/slog"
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
