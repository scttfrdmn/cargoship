package cmd

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/context"
)

// NewContextCmd creates the context management command
func NewContextCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "context",
		Short: "Manage CargoShip execution context",
		Long: `Manage CargoShip execution context, the operational mode the CLI runs in.

Context determines the operational mode:
- local: Local filesystem operations and archive creation
- repl:  Interactive shell mode with command discovery

A context never hides commands: help and shell completion list every command
in every context.

The current context is cached in ~/.cargoship-context and persists between
sessions. context switch and context reset change it. The global --context
flag sets the context for one command without saving it, and the interactive
shell runs in the repl context for its session without saving it.`,
		Example: `  # Show current context
  cargoship context

  # Switch to repl context
  cargoship context switch repl

  # List available contexts
  cargoship context list

  # Reset to default (local) context
  cargoship context reset

  # Show context with details
  cargoship context show`,
		RunE: showCurrentContext,
	}

	// Subcommands
	cmd.AddCommand(
		newContextSwitchCmd(),
		newContextListCmd(),
		newContextShowCmd(),
		newContextResetCmd(),
	)

	return cmd
}

// newContextManager returns the context manager for this invocation, with the
// global --context flag applied in memory: it sets the context for this one
// command and is never saved to ~/.cargoship-context (#1315). Only `context
// switch` and `context reset` change the stored context. An unknown context is
// a usage error.
func newContextManager(cmd *cobra.Command) (*context.Manager, error) {
	manager := context.NewManager(slog.Default())
	flag, _ := cmd.Flags().GetString("context") // absent when the command runs outside the root
	if flag == "" {
		return manager, nil
	}
	if err := manager.Override(context.ExecutionContext(flag)); err != nil {
		return nil, fmt.Errorf("%w: --context %q is not a context; valid contexts: %s",
			ErrUsage, flag, formatContextList(context.GetAvailableContexts()))
	}
	return manager, nil
}

// printOverride says that --context set the context, when it did.
func printOverride(manager *context.Manager) {
	if manager.Overridden() {
		termsafe.Printf("   (set by --context for this command only; the stored context is %s)\n", manager.Stored())
	}
}

// showCurrentContext displays the current context (default action)
func showCurrentContext(cmd *cobra.Command, args []string) error {
	manager, err := newContextManager(cmd)
	if err != nil {
		return err
	}

	currentCtx := manager.Current()
	termsafe.Printf("Current context: %s\n", currentCtx)
	printOverride(manager)

	return nil
}

// newContextSwitchCmd creates the context switch subcommand
func newContextSwitchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "switch <context>",
		Short: "Switch to a different execution context",
		Long: `Switch to a different execution context.

Available contexts:
- local: Local filesystem operations and archive creation
- repl:  Interactive shell mode with command discovery`,
		Example: `  cargoship context switch local
  cargoship context switch repl`,
		Args: cobra.ExactArgs(1),
		RunE: switchContext,
	}
}

// newContextListCmd creates the context list subcommand
func newContextListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Args:    cobra.NoArgs,
		Aliases: []string{"ls"},
		Short:   "List all available execution contexts",
		Long:    `List all available execution contexts with descriptions.`,
		RunE:    listContexts,
	}
}

// newContextShowCmd creates the context show subcommand
func newContextShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Args:  cobra.NoArgs,
		Short: "Show detailed context information",
		Long: `Show detailed information about the current context including
cached endpoints, working directory, and context file location.`,
		RunE: showContextDetails,
	}
}

// newContextResetCmd creates the context reset subcommand
func newContextResetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reset",
		Args:  cobra.NoArgs,
		Short: "Reset context to default (local)",
		Long: `Reset the execution context to default (local) and remove
the context cache file. This is useful for troubleshooting or
starting fresh.`,
		RunE: resetContext,
	}
}

// switchContext handles context switching
func switchContext(cmd *cobra.Command, args []string) error {
	targetContext := context.ExecutionContext(args[0])

	// Validate context
	validContexts := context.GetAvailableContexts()
	isValid := false
	for _, ctx := range validContexts {
		if ctx == targetContext {
			isValid = true
			break
		}
	}

	if !isValid {
		return fmt.Errorf("%w: invalid context '%s'. Valid contexts: %s", // #1463
			ErrUsage, targetContext, formatContextList(validContexts))
	}

	logger := slog.Default()
	manager := context.NewManager(logger)

	// Get current context
	currentCtx := manager.Current()

	if currentCtx == targetContext {
		termsafe.Printf("Already in %s context\n", targetContext)
		return nil
	}

	// Switch context
	if err := manager.SwitchTo(targetContext); err != nil {
		return fmt.Errorf("failed to switch context: %w", err)
	}

	termsafe.Printf("Switched from %s to %s context\n", currentCtx, targetContext)
	termsafe.Printf("Description: %s\n", context.FormatContext(targetContext))

	// Show helpful tips for the new context
	showContextTips(targetContext)

	return nil
}

// listContexts displays all available contexts
func listContexts(cmd *cobra.Command, args []string) error {
	manager, err := newContextManager(cmd)
	if err != nil {
		return err
	}

	currentCtx := manager.Current()
	contexts := context.GetAvailableContexts()

	termsafe.Println("Available execution contexts:")

	for _, ctx := range contexts {
		prefix := "  "
		if ctx == currentCtx {
			prefix = "* " // Mark current context
		}

		termsafe.Printf("%s%s - %s\n", prefix, ctx, context.FormatContext(ctx))
	}

	termsafe.Printf("\nCurrent context: %s\n", currentCtx)
	printOverride(manager)
	return nil
}

// showContextDetails displays detailed context information
func showContextDetails(cmd *cobra.Command, args []string) error {
	manager, err := newContextManager(cmd)
	if err != nil {
		return err
	}

	// Load full context info
	info, err := manager.Load()
	if err != nil {
		return fmt.Errorf("failed to load context details: %w", err)
	}

	currentCtx := manager.Current()
	termsafe.Printf("Context Details:\n")
	termsafe.Printf("  Current:     %s\n", currentCtx)
	if manager.Overridden() {
		termsafe.Printf("  Stored:      %s (--context sets the current one for this command only)\n", info.Current)
	}
	termsafe.Printf("  Description: %s\n", context.FormatContext(currentCtx))
	termsafe.Printf("  Last Used:   %s\n", info.LastUsed.Format("2006-01-02 15:04:05"))
	termsafe.Printf("  Version:     %s\n", info.Version)

	if info.WorkingDir != "" {
		termsafe.Printf("  Working Dir: %s\n", info.WorkingDir)
	}

	endpoint := manager.GetEndpoint()
	if endpoint != "" {
		termsafe.Printf("  Endpoint:    %s\n", endpoint)
	}

	termsafe.Printf("  Config File: %s\n", manager.GetContextFile())

	if manager.IsFirstRun() {
		termsafe.Printf("  Status:      First run (context will be created)\n")
	} else {
		termsafe.Printf("  Status:      Context file exists\n")
	}

	return nil
}

// resetContext resets context to default
func resetContext(cmd *cobra.Command, args []string) error {
	logger := slog.Default()
	manager := context.NewManager(logger)

	currentCtx := manager.Current()

	if err := manager.Reset(); err != nil {
		return fmt.Errorf("failed to reset context: %w", err)
	}

	termsafe.Printf("Reset context from %s to local (default)\n", currentCtx)
	termsafe.Printf("Context cache file removed: %s\n", manager.GetContextFile())

	return nil
}

// formatContextList formats a list of contexts for display
func formatContextList(contexts []context.ExecutionContext) string {
	var parts []string
	for _, ctx := range contexts {
		parts = append(parts, string(ctx))
	}
	return strings.Join(parts, ", ")
}

// showContextTips provides helpful tips for the newly switched context
func showContextTips(ctx context.ExecutionContext) {
	termsafe.Println()

	switch ctx {
	case context.ContextLocal:
		termsafe.Println("💡 Local context tips:")
		termsafe.Println("   cargoship create upload /path/to/data")
		termsafe.Println("   cargoship analyze /path/to/data")

	case context.ContextREPL:
		termsafe.Println("💡 REPL context tips:")
		termsafe.Println("   cargoship shell  # Start interactive session")
		termsafe.Println("   Use tab completion and help commands")
		termsafe.Println("   Type 'exit' to leave interactive mode")
	}
}
