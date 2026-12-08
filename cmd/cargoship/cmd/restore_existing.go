package cmd

import (
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// existingFileFlags holds a restore command's --overwrite / --skip-existing,
// --newest-name-wins (#1433) and --keep-copy (#1972): what to do when files
// can't each get their own path at the destination.
type existingFileFlags struct {
	overwrite bool
	skip      bool

	newestNameWins bool
	keepCopies     []string
}

// add registers the flags on cmd, --overwrite and --skip-existing as mutually
// exclusive.
func (f *existingFileFlags) add(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.overwrite, "overwrite", false, "Replace files that already exist at the destination (by default the restore is refused)")
	cmd.Flags().BoolVar(&f.skip, "skip-existing", false, "Keep files that already exist at the destination and restore the rest")
	cmd.MarkFlagsMutuallyExclusive("overwrite", "skip-existing")
	cmd.Flags().BoolVar(&f.newestNameWins, "newest-name-wins", false,
		"When names from different versions differ only in case or Unicode normalization and the destination can't tell them apart, "+
			"restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)")
	cmd.Flags().StringArrayVar(&f.keepCopies, "keep-copy", nil,
		"Of a file one version records under two spellings of its Windows source root with different bytes, as a v0.51.1 "+
			"dataset prune could write it, restore the copy recorded as this path and leave the other out (repeatable, "+
			"once for each such file; by default the restore is refused, naming each copy)")
}

// policy is the restore's existing-file policy (#915): refuse unless told.
func (f *existingFileFlags) policy() manifest.ExistingFilePolicy {
	switch {
	case f.overwrite:
		return manifest.ExistingOverwrite
	case f.skip:
		return manifest.ExistingSkip
	default:
		return manifest.ExistingRefuse
	}
}
