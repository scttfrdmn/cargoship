package cmd

import (
	"bytes"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestRunnableCommands_SetArgs walks the command tree and fails for a
// runnable command with no Args (#1646). Cobra lets such a command take any
// number of arguments, so `verify URL_A URL_B` checked A alone and
// `resume list extra` exited 0.
func TestRunnableCommands_SetArgs(t *testing.T) {
	var missing []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, s := range c.Commands() {
			walk(s)
		}
		if !c.Runnable() || c.Args != nil {
			return
		}
		missing = append(missing, c.CommandPath())
	}
	walk(NewRootCmd(&bytes.Buffer{}))
	sort.Strings(missing)
	for _, p := range missing {
		t.Errorf("%s sets no Args, so it takes any arguments and ignores them", p)
	}
}

// TestCommands_RefuseArgumentsTheyIgnore pins #1646 for each command that
// took arguments it never read: each now refuses them, with exit 2. Only the
// arguments are checked; no command runs.
func TestCommands_RefuseArgumentsTheyIgnore(t *testing.T) {
	for _, tt := range []struct {
		path string
		args []string
	}{
		{"alerts config", []string{"extra"}},
		{"alerts test", []string{"slack"}},
		{"benchmark", []string{"./data"}},
		{"budget list", []string{"extra"}},
		{"context list", []string{"extra"}},
		{"context reset", []string{"local"}},
		{"context show", []string{"local"}},
		{"cost benchmark-compare", []string{"extra"}},
		{"cost budget list", []string{"extra"}},
		{"cost estimate", []string{"100GB"}},
		{"cost pricing", []string{"GLACIER"}},
		{"cost projects", []string{"extra"}},
		{"cost report", []string{"extra"}},
		{"cost summary", []string{"extra"}},
		{"create keys", []string{"./keys"}},
		{"metrics", []string{"extra"}},
		{"profile collect", []string{"extra"}},
		{"profile list", []string{"extra"}},
		{"profile stats", []string{"extra"}},
		{"restore jobs check", []string{"job1", "job2"}},
		{"restore jobs clean", []string{"job1"}},
		{"restore jobs list", []string{"extra"}},
		{"resume clean", []string{"20261206-a1b2c3d4", "20261206-e5f6a7b8"}}, // #1795 review round 2: one ID
		{"resume list", []string{"extra"}},
		{"setup", []string{"extra"}},
	} {
		t.Run(tt.path, func(t *testing.T) {
			c, _, err := NewRootCmd(&bytes.Buffer{}).Find(strings.Fields(tt.path))
			if err != nil || c.CommandPath() != "cargoship "+tt.path {
				t.Fatalf("no command %q: %v", tt.path, err)
			}
			err = c.ValidateArgs(tt.args)
			if err == nil {
				t.Fatalf("%s %s: the arguments were accepted, and %s reads none of them", tt.path, strings.Join(tt.args, " "), tt.path)
			}
			if got := ExitCode(err); got != ExitUsage {
				t.Errorf("exit %d, want %d: %v", got, ExitUsage, err)
			}
		})
	}
}

// TestCommands_TakeTheArgumentsTheyRead: the commands #1646 changed still
// take what they read.
func TestCommands_TakeTheArgumentsTheyRead(t *testing.T) {
	for _, tt := range []struct {
		path string
		args []string
	}{
		{"restore jobs check", nil},
		{"restore jobs check", []string{"job1"}},
		{"verify", nil},
		{"verify", []string{"s3://b/p/uploads/u1", "s3://b/p/uploads/u2", "s3://b/p/uploads/u3"}},
		{"access-check", nil},
		{"access-check", []string{"s3://b1", "s3://b2/p"}},
	} {
		t.Run(tt.path+" "+strings.Join(tt.args, " "), func(t *testing.T) {
			c, _, err := NewRootCmd(&bytes.Buffer{}).Find(strings.Fields(tt.path))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.ValidateArgs(tt.args); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}
