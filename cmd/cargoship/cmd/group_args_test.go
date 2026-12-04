package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestGroupCommands_TakeTheirPositionalArgs pins that #1461's refusal of an
// unknown subcommand doesn't refuse a group command's own arguments: with no
// Args of its own, `resume <upload-id>` was refused as an unknown command.
// Every group whose Use names arguments must accept that many.
func TestGroupCommands_TakeTheirPositionalArgs(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, s := range c.Commands() {
			walk(s)
		}
		fields := strings.Fields(c.Use)
		if !c.HasParent() || !c.HasSubCommands() || len(fields) < 2 {
			return
		}
		args := make([]string, len(fields)-1)
		for i := range args {
			args[i] = "arg" + string(rune('1'+i))
		}
		if err := c.ValidateArgs(args); err != nil {
			t.Errorf("%s refuses the %d argument(s) its Use %q names: %v", c.CommandPath(), len(args), c.Use, err)
		}
	}
	var out bytes.Buffer
	walk(NewRootCmd(&out))
}

// TestResume_UploadIDIsNotAnUnknownCommand: resume <upload-id> reaches the
// resume, so an unknown ID is reported as one.
func TestResume_UploadIDIsNotAnUnknownCommand(t *testing.T) {
	_, err := runRoot(t, "resume", "20261204-nosuch")
	if err == nil {
		t.Fatal("resume of an upload with no saved state succeeded")
	}
	if strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("resume <upload-id> was refused as an unknown command: %v", err)
	}
}
