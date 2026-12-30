package cmd

import (
	"testing"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

func TestExistingFileFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want manifest.ExistingFilePolicy
	}{
		{nil, manifest.ExistingRefuse},
		{[]string{"--overwrite"}, manifest.ExistingOverwrite},
		{[]string{"--skip-existing"}, manifest.ExistingSkip},
	} {
		var f existingFileFlags
		c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
		f.add(c)
		c.SetArgs(tc.args)
		if err := c.Execute(); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := f.policy(); got != tc.want {
			t.Errorf("%v: policy = %v, want %v", tc.args, got, tc.want)
		}
	}

	// markExclusive's pair is refused where the root marks its commands
	// (markCobraUsageErrors), so this command is marked as they are. Set to
	// false, either asks for nothing (#3026).
	for _, tc := range []struct {
		args    []string
		refused bool
		want    manifest.ExistingFilePolicy
	}{
		{[]string{"--overwrite", "--skip-existing"}, true, 0},
		{[]string{"--overwrite=false", "--skip-existing"}, false, manifest.ExistingSkip},
		{[]string{"--overwrite", "--skip-existing=false"}, false, manifest.ExistingOverwrite},
	} {
		var f existingFileFlags
		c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
		f.add(c)
		markCobraUsageErrors(c)
		c.SetArgs(tc.args)
		c.SilenceErrors, c.SilenceUsage = true, true
		err := c.Execute()
		switch {
		case tc.refused && err == nil:
			t.Errorf("%v: --overwrite and --skip-existing must be mutually exclusive", tc.args)
		case !tc.refused && err != nil:
			t.Errorf("%v: %v", tc.args, err)
		case !tc.refused && f.policy() != tc.want:
			t.Errorf("%v: policy = %v, want %v", tc.args, f.policy(), tc.want)
		}
	}
}
