package repl

import (
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/context"
)

func TestNewShell(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}

	shell := NewShell(rootCmd, logger)

	assert.NotNil(t, shell)
	assert.Equal(t, rootCmd, shell.rootCmd)
	assert.NotNil(t, shell.contextManager)
	assert.NotNil(t, shell.logger)
	assert.Equal(t, 100, shell.maxHistory)
	assert.Empty(t, shell.history)
	assert.False(t, shell.running)
}

func TestGetPrompt(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	shell := NewShell(rootCmd, logger)

	tests := []struct {
		context  context.ExecutionContext
		expected string
	}{
		{context.ContextLocal, "cargoship> "},
		{context.ContextREPL, "repl> "},
	}

	for _, tt := range tests {
		t.Run(string(tt.context), func(t *testing.T) {
			// Switch to context
			err := shell.contextManager.SwitchTo(tt.context)
			require.NoError(t, err)

			// Check prompt
			prompt := shell.getPrompt()
			assert.Equal(t, tt.expected, prompt)
		})
	}
}

func TestHandleSpecialCommands(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	shell := NewShell(rootCmd, logger)

	tests := []struct {
		input    string
		expected bool
		running  bool
	}{
		{"exit", true, false},
		{"quit", true, false},
		{"q", true, false},
		{"clear", true, true},
		{"history", true, true},
		{"help", true, true},
		{"context", true, true},
		{"regular command", false, true},
		{"", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			shell.running = true

			result := shell.handleSpecialCommands(tt.input)
			assert.Equal(t, tt.expected, result)

			if tt.input == "exit" || tt.input == "quit" || tt.input == "q" {
				assert.Equal(t, tt.running, shell.running)
			}
		})
	}
}

func TestAddToHistory(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	shell := NewShell(rootCmd, logger)

	// Add some commands
	shell.addToHistory("command1")
	shell.addToHistory("command2")
	shell.addToHistory("command3")

	assert.Len(t, shell.history, 3)
	assert.Equal(t, "command1", shell.history[0])
	assert.Equal(t, "command2", shell.history[1])
	assert.Equal(t, "command3", shell.history[2])
}

func TestAddToHistoryLimit(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	shell := NewShell(rootCmd, logger)
	shell.maxHistory = 2 // Set small limit for testing

	// Add commands beyond limit
	shell.addToHistory("command1")
	shell.addToHistory("command2")
	shell.addToHistory("command3")

	assert.Len(t, shell.history, 2)
	assert.Equal(t, "command2", shell.history[0]) // First command should be removed
	assert.Equal(t, "command3", shell.history[1])
}

func TestFindCommand(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))

	// Create root command with subcommands
	rootCmd := &cobra.Command{Use: "test"}
	subCmd := &cobra.Command{Use: "subcmd", Short: "Test subcommand"}
	rootCmd.AddCommand(subCmd)

	shell := NewShell(rootCmd, logger)

	// Test finding existing command
	found := shell.findCommand("subcmd")
	assert.NotNil(t, found)
	assert.Equal(t, "subcmd", found.Name())

	// Test finding non-existent command
	notFound := shell.findCommand("nonexistent")
	assert.Nil(t, notFound)
}

func TestStop(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	shell := NewShell(rootCmd, logger)

	shell.running = true
	shell.Stop()

	assert.False(t, shell.running)
}

// TestDisplayHelpers exercises the print-only display helpers to ensure they
// run without panicking across the remaining contexts.
func TestDisplayHelpers(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	rootCmd := &cobra.Command{Use: "test"}
	sub := &cobra.Command{Use: "create", Short: "Create something"}
	rootCmd.AddCommand(sub)
	shell := NewShell(rootCmd, logger)

	// Populate history so showHistory covers the loop body.
	shell.addToHistory("create /tmp")

	assert.NotPanics(t, func() {
		shell.showWelcome()
		shell.showGoodbye()
		shell.clearScreen()
		shell.showHistory()
		shell.showCurrentContext()
		shell.showAvailableContexts()
	})

	// createCommandInstance returns the wrapped root command.
	assert.Equal(t, rootCmd, shell.createCommandInstance())

	// handleContextCommand routes: no args -> current, "list" -> available,
	// and an unknown subcommand falls through to current.
	assert.NotPanics(t, func() {
		shell.handleContextCommand(nil)
		shell.handleContextCommand([]string{"list"})
		shell.handleContextCommand([]string{"ls"})
		shell.handleContextCommand([]string{"unknown"})
	})
}

// captureStdout runs fn and returns what it printed to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	prev := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = prev }()
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	require.NoError(t, w.Close())
	return <-done
}

// TestShowHelp_ListsEveryVisibleCommand pins #1298 for the REPL: its `help`
// kept a stale allow-list of ten commands, so upload, sync, restore and the
// rest never appeared in either context. Help lists every command that is
// not Hidden on its own.
func TestShowHelp_ListsEveryVisibleCommand(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	rootCmd := &cobra.Command{Use: "cargoship"}
	visible := []string{"create", "upload", "sync", "restore", "info", "verify"}
	for _, name := range visible {
		rootCmd.AddCommand(&cobra.Command{Use: name, Short: name + " short", Run: func(*cobra.Command, []string) {}})
	}
	rootCmd.AddCommand(&cobra.Command{Use: "mddocs", Short: "mddocs short", Hidden: true, Run: func(*cobra.Command, []string) {}})
	shell := NewShell(rootCmd, logger)
	t.Cleanup(func() { _ = shell.contextManager.Reset() })

	for _, ctx := range context.GetAvailableContexts() {
		t.Run(string(ctx), func(t *testing.T) {
			require.NoError(t, shell.contextManager.SwitchTo(ctx))
			out := captureStdout(t, shell.showHelp)
			for _, name := range visible {
				assert.Contains(t, out, "  "+name+" ", "%s missing from REPL help in the %s context", name, ctx)
			}
			assert.NotContains(t, out, "mddocs", "a Hidden command must stay out of REPL help")
		})
	}
}

// TestEnterREPLContext_IsNotSaved pins #1315: starting the shell switched to
// the repl context and saved it, so it stayed repl after the shell exited. The
// session runs in repl; the stored context is unchanged.
func TestEnterREPLContext_IsNotSaved(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	shell := NewShell(&cobra.Command{Use: "cargoship"}, logger)
	t.Cleanup(func() { _ = shell.contextManager.Reset() })
	require.NoError(t, shell.contextManager.SwitchTo(context.ContextLocal))

	shell.enterREPLContext()
	assert.Equal(t, "repl> ", shell.getPrompt())
	assert.Equal(t, context.ContextLocal, context.NewManager(logger).Current(),
		"a command run after the shell must not find the shell's context")
}
