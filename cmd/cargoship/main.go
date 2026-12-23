/*
Packaged main defines the top level CLI module
*/
package main

import (
	"context"
	"log/slog"
	"os"

	"golang.org/x/term"

	"github.com/scttfrdmn/cargoship/cmd/cargoship/cmd"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
)

// Version information. version defaults to the canonical value embedded in
// internal/version (so dev and `go run` builds report the real version);
// release builds override all three via goreleaser ldflags (-X main.version
// from the git tag, plus commit/date).
var (
	version = versionpkg.Version
	commit  = "unknown"
	date    = "unknown"
)

// buildVersionInfo constructs version string with build information
func buildVersionInfo() string {
	versionInfo := version
	if commit != "unknown" {
		versionInfo += " (" + commit + ")"
	}
	if date != "unknown" {
		versionInfo += " built on " + date
	}
	return versionInfo
}

// reportAndCode logs err, unless the command already reported it itself, and
// returns the process exit code for it: 1 for a command that ran and failed, 2
// for a malformed invocation. This used to be a flat 3 for both, which is
// outside the documented range and gave scripts no way to tell them apart.
//
// It is split out of main because main calls os.Exit and so cannot be tested.
func reportAndCode(err error) int {
	if err == nil {
		return cmd.ExitOK
	}
	// A silent error means the command already printed its own diagnostics
	// (verify, for one) and wants the exit code only.
	if !cmd.IsSilent(err) {
		slog.Error("error executing command, quitting", "error", err)
	}
	return cmd.ExitCode(err)
}

func main() {
	// stdout carries help, shell completion (shells read completions from
	// stdout) and each command's results. Logs, warnings and the error line
	// reportAndCode prints go to stderr (#894): the logger writes to the
	// root's err writer, which is os.Stderr. #2815: stderr is made
	// terminal-safe, and stdout too when it is a terminal, decided once,
	// here, from its fd.
	stdoutTerminal := term.IsTerminal(int(os.Stdout.Fd()))
	root := cmd.NewTerminalRootCmd(os.Stdout, os.Stderr, stdoutTerminal, buildVersionInfo())
	code := reportAndCode(root.ExecuteContext(context.Background()))
	// The bytes of a character the output ended partway through, which the
	// terminal-safe writers hold for the next write (#2815 review).
	if err := cmd.FlushTerminal(root); err != nil && code == cmd.ExitOK {
		code = cmd.ExitError
	}
	if code != cmd.ExitOK {
		os.Exit(code)
	}
}
