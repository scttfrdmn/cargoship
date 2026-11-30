package cmd

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
)

// TestRegionFlag_DefaultsEmptyOnEveryCommand pins #986: no command may bake a
// region into its --region default. A non-empty default is passed to the SDK as
// an explicit region, so AWS_REGION, AWS_DEFAULT_REGION and the profile's region
// were ignored, and the Quick Start uploaded in us-west-2 but restored from
// us-east-1. With "" the shared resolver (region.go) applies the SDK chain, then
// the bucket's own region.
func TestRegionFlag_DefaultsEmptyOnEveryCommand(t *testing.T) {
	root := NewRootCmd(io.Discard)

	var seen int
	check := func(c *cobra.Command, where, def string) {
		seen++
		if def != "" {
			t.Errorf("%s: %s --region defaults to %q, want \"\" (#986: let AWS_REGION / the profile / the bucket decide)",
				c.CommandPath(), where, def)
		}
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if f := c.LocalNonPersistentFlags().Lookup("region"); f != nil {
			check(c, "local", f.DefValue)
		}
		if f := c.PersistentFlags().Lookup("region"); f != nil {
			check(c, "persistent", f.DefValue)
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)

	// Guard the walk itself: if it stops reaching the data commands it would pass
	// vacuously. At v0.45.0 there are 30+ commands with a --region flag.
	if seen < 25 {
		t.Fatalf("found only %d --region flags in the command tree; the walk is not reaching the commands", seen)
	}
}
