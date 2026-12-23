// Package repl provides an interactive shell environment for CargoShip
package repl

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/context"
)

// Shell represents an interactive REPL environment
type Shell struct {
	rootCmd        *cobra.Command
	contextManager *context.Manager
	logger         *slog.Logger
	running        bool
	history        []string
	maxHistory     int
}

// NewShell creates a new interactive shell
func NewShell(rootCmd *cobra.Command, logger *slog.Logger) *Shell {
	return &Shell{
		rootCmd:        rootCmd,
		contextManager: context.NewManager(logger),
		logger:         logger.With("component", "repl-shell"),
		maxHistory:     100,
		history:        make([]string, 0),
	}
}

// enterREPLContext runs the session in the REPL context. It used to switch
// and save it, so the stored context stayed repl after the shell exited
// (#1315); the override lasts for this session only. The shell's own
// `context switch` still saves a choice.
func (s *Shell) enterREPLContext() {
	if err := s.contextManager.Override(context.ContextREPL); err != nil {
		s.logger.Warn("Failed to enter the REPL context", "error", err)
	}
}

// Start begins the interactive shell session
func (s *Shell) Start() error {
	s.running = true

	s.enterREPLContext()

	// Setup signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go s.handleSignals(sigChan)

	// Display welcome message
	s.showWelcome()

	if err := s.readLoop(os.Stdin); err != nil {
		return err
	}

	s.showGoodbye()
	return nil
}

// readLoop runs the commands read from in, a line each, until EOF or exit.
func (s *Shell) readLoop(in io.Reader) error {
	scanner := bufio.NewScanner(in)

	for s.running {
		// Show prompt
		termsafe.Print(s.getPrompt())

		// Read input
		if !scanner.Scan() {
			break // EOF or error
		}

		// #2411 review: SplitLine drops the white space around a line, and
		// trimming it first took an escaped space from its end.
		input := scanner.Text()

		// Skip empty lines
		if strings.TrimSpace(input) == "" {
			continue
		}

		// Handle special commands
		if s.handleSpecialCommands(input) {
			continue
		}

		// Add to history
		s.addToHistory(input)

		// Execute command
		s.executeCommand(input)
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scanner error: %w", err)
	}
	return nil
}

// Stop gracefully stops the shell
func (s *Shell) Stop() {
	s.running = false
}

// getPrompt returns the current prompt based on context
func (s *Shell) getPrompt() string {
	currentCtx := s.contextManager.Current()

	switch currentCtx {
	case context.ContextLocal:
		return "cargoship> "
	case context.ContextREPL:
		return "repl> "
	default:
		return "cargoship> "
	}
}

// showWelcome displays the welcome message
func (s *Shell) showWelcome() {
	termsafe.Print(`
🚢 CargoShip Interactive Shell
━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

Welcome to the CargoShip interactive environment!

Available commands:
  help           - Show available commands
  context        - View/switch execution context  
  history        - Show command history
  clear          - Clear the screen
  exit, quit     - Exit the shell
  
Context-specific commands will be shown based on your current context.
Type 'help' for a complete list of available commands.

Press Ctrl+C or type 'exit' to quit.
`)

	// Show current context
	currentCtx := s.contextManager.Current()
	termsafe.Printf("Current context: %s\n", currentCtx)
	termsafe.Printf("Description: %s\n\n", context.FormatContext(currentCtx))
}

// showGoodbye displays the goodbye message
func (s *Shell) showGoodbye() {
	termsafe.Println("\n🚢 Thanks for using CargoShip! Safe travels!")
}

// handleSpecialCommands processes special REPL commands
func (s *Shell) handleSpecialCommands(input string) bool {
	// A line SplitLine refuses is executeCommand's to report.
	parts, err := SplitLine(input)
	if err != nil || len(parts) == 0 {
		return false
	}

	command := strings.ToLower(parts[0])

	switch command {
	case "exit", "quit", "q":
		s.Stop()
		return true

	case "clear", "cls":
		s.clearScreen()
		return true

	case "history", "hist":
		s.showHistory()
		return true

	case "help", "?":
		if len(parts) > 1 {
			// Show help for specific command
			s.showCommandHelp(parts[1])
		} else {
			// Show general help
			s.showHelp()
		}
		return true

	case "context", "ctx":
		if len(parts) > 1 {
			s.handleContextCommand(parts[1:])
		} else {
			s.showCurrentContext()
		}
		return true

	default:
		return false
	}
}

// executeCommand runs a CargoShip command
func (s *Shell) executeCommand(input string) {
	// Parse command and arguments. #2411 review: as the archive shell
	// splits them (#2366), so an argument can hold a space.
	args, err := SplitLine(input)
	if err != nil {
		termsafe.Printf("Error: %v\n", err)
		return
	}
	if len(args) == 0 {
		return
	}

	// Create a new command instance for execution
	cmd := s.createCommandInstance()
	cmd.SetArgs(args)

	// #2815 review: the command writes to the root's own writers, which
	// main makes terminal-safe. They were set to os.Stdout and os.Stderr
	// here, so from the shell's first command on, nothing a command printed
	// or logged was made safe, and its error was printed to stdout as it is.
	if err := cmd.Execute(); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
	}
}

// createCommandInstance creates a fresh command instance for execution
func (s *Shell) createCommandInstance() *cobra.Command {
	// Create a copy of the root command structure
	// This ensures each execution is clean
	return s.rootCmd
}

// addToHistory adds a command to the history
func (s *Shell) addToHistory(command string) {
	s.history = append(s.history, command)

	// Limit history size
	if len(s.history) > s.maxHistory {
		s.history = s.history[1:]
	}
}

// showHistory displays command history
func (s *Shell) showHistory() {
	if len(s.history) == 0 {
		termsafe.Println("No command history available.")
		return
	}

	termsafe.Println("Command History:")
	for i, cmd := range s.history {
		termsafe.Printf("%3d: %s\n", i+1, cmd)
	}
}

// clearScreen clears the terminal screen, with the shell's own escape
// sequence, written as it is (termsafe.Raw, #2815).
func (s *Shell) clearScreen() {
	_, _ = fmt.Fprint(termsafe.Raw(termsafe.Stdout()), "\033[H\033[2J")
}

// showHelp displays available commands based on current context
func (s *Shell) showHelp() {
	currentCtx := s.contextManager.Current()

	termsafe.Printf("Available commands in [%s] context:\n\n", currentCtx)

	// List every command not marked Hidden, sorted, in every context (#1298):
	// a context never hides commands.
	var commands []string
	for _, cmd := range s.rootCmd.Commands() {
		if !cmd.Hidden {
			commands = append(commands, cmd.Name())
		}
	}
	sort.Strings(commands)

	// Display commands with descriptions
	for _, cmdName := range commands {
		if cmd := s.findCommand(cmdName); cmd != nil {
			termsafe.Printf("  %-12s - %s\n", cmdName, cmd.Short)
		}
	}

	termsafe.Println("\nSpecial REPL commands:")
	termsafe.Println("  help         - Show this help message")
	termsafe.Println("  context      - View/switch execution context")
	termsafe.Println("  history      - Show command history")
	termsafe.Println("  clear        - Clear the screen")
	termsafe.Println("  exit         - Exit the shell")

	termsafe.Printf("\nType 'help <command>' for detailed help on a specific command.\n")
	termsafe.Printf("Current context: %s\n", currentCtx)
}

// showCommandHelp shows help for a specific command
func (s *Shell) showCommandHelp(cmdName string) {
	cmd := s.findCommand(cmdName)
	if cmd == nil {
		termsafe.Printf("Command '%s' not found. Type 'help' for available commands.\n", cmdName)
		return
	}

	// Show command help
	cmd.SetArgs([]string{cmdName, "--help"})
	_ = cmd.Execute()
}

// findCommand finds a command by name
func (s *Shell) findCommand(name string) *cobra.Command {
	for _, cmd := range s.rootCmd.Commands() {
		if cmd.Name() == name {
			return cmd
		}
	}
	return nil
}

// handleContextCommand handles context-related commands in REPL
func (s *Shell) handleContextCommand(args []string) {
	if len(args) == 0 {
		s.showCurrentContext()
		return
	}

	subcommand := args[0]

	switch subcommand {
	case "switch", "sw":
		if len(args) < 2 {
			termsafe.Println("Usage: context switch <context>")
			termsafe.Println("Available contexts: local, repl")
			return
		}

		targetContext := context.ExecutionContext(args[1])
		if err := s.contextManager.SwitchTo(targetContext); err != nil {
			termsafe.Printf("Error switching context: %v\n", err)
			return
		}

		termsafe.Printf("Switched to %s context\n", targetContext)
		termsafe.Printf("Description: %s\n", context.FormatContext(targetContext))

	case "list", "ls":
		s.showAvailableContexts()

	default:
		s.showCurrentContext()
	}
}

// showCurrentContext displays the current context
func (s *Shell) showCurrentContext() {
	currentCtx := s.contextManager.Current()
	termsafe.Printf("Current context: %s\n", currentCtx)
	termsafe.Printf("Description: %s\n", context.FormatContext(currentCtx))

	if endpoint := s.contextManager.GetEndpoint(); endpoint != "" {
		termsafe.Printf("Endpoint: %s\n", endpoint)
	}
}

// showAvailableContexts lists all available contexts
func (s *Shell) showAvailableContexts() {
	currentCtx := s.contextManager.Current()
	contexts := context.GetAvailableContexts()

	termsafe.Println("Available contexts:")
	for _, ctx := range contexts {
		prefix := "  "
		if ctx == currentCtx {
			prefix = "* "
		}
		termsafe.Printf("%s%s - %s\n", prefix, ctx, context.FormatContext(ctx))
	}
}

// handleSignals handles OS signals gracefully
func (s *Shell) handleSignals(sigChan <-chan os.Signal) {
	sig := <-sigChan
	s.logger.Info("Received signal, shutting down", "signal", sig)
	termsafe.Println("\n\nReceived interrupt signal. Exiting...")
	s.Stop()
}
