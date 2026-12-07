package cmd

import (
	"fmt"
	"io"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// mixedRootsRule is how an upload that builds on a version treats a chain
// whose files don't share one source root (#1713, #1827).
type mixedRootsRule int

const (
	// mixedRootsRefused refuses it, as a usage error that names
	// --allow-mixed-roots.
	mixedRootsRefused mixedRootsRule = iota
	// mixedRootsAllowed builds on it, with a warning: --allow-mixed-roots.
	mixedRootsAllowed
	// mixedRootsUnrecorded builds on it, with a warning: a resume of a state
	// saved before v0.52.0, which records no --allow-mixed-roots. Its upload
	// couldn't have been run with a flag that didn't exist yet.
	mixedRootsUnrecorded
)

// mixedRootsRuleOf is the rule of an upload run with --allow-mixed-roots
// (allow) or without it.
func mixedRootsRuleOf(allow bool) mixedRootsRule {
	if allow {
		return mixedRootsAllowed
	}
	return mixedRootsRefused
}

// resumedMixedRootsRule is the rule a resume of an upload with settings s
// applies (#1827): the --allow-mixed-roots the upload was run with, which its
// state records, or this run's, allow. A state that records none was saved
// before v0.52.0.
func resumedMixedRootsRule(s *resume.UploadSettings, allow bool) mixedRootsRule {
	switch {
	case allow:
		return mixedRootsAllowed
	case s == nil || s.AllowMixedRoots == nil:
		return mixedRootsUnrecorded
	case *s.AllowMixedRoots:
		return mixedRootsAllowed
	}
	return mixedRootsRefused
}

// chainMixedRoots is how the files of the dataset prev's version chain holds
// don't share one source root (#1827): the roots its versions record, when
// they differ, or, when they agree, its files outside the root it records,
// as a compacted chain of two roots holds them. chain is prev's chain, newest
// first (chain[0] is prev); nil or empty when it couldn't all be read, and
// then prev alone is looked at. Its zero value when they do share one.
func chainMixedRoots(prev *manifest.Manifest, chain []*manifest.Manifest) mixedRoots {
	if len(chain) == 0 {
		chain = []*manifest.Manifest{prev}
	}
	return mixedRootsOf(chain, manifest.MergeChain(chain))
}

// refuseMixedChain refuses an upload built on prev, whose version chain
// (chainMixedRoots) already doesn't share one source root, under rule
// mixedRootsRefused, and otherwise warns on w (#1827). Readers warn about
// such a chain and restore refuses it, and a version built on it keeps a file
// a newer version replaced under another root, yet `upload --incremental`
// built on one without a word: refuseMixedRoot compares only prev's root with
// the upload's. The two such chains are a compacted one, made by a prune with
// --allow-mixed-roots or before v0.52.0, and one whose versions already
// record two roots, made by an upload with --allow-mixed-roots or before
// v0.52.0. Both are refused alike. way says how past a refusal.
func refuseMixedChain(w io.Writer, prev *manifest.Manifest, chain []*manifest.Manifest, rule mixedRootsRule, way incrementalWay) error {
	mr := chainMixedRoots(prev, chain)
	if !mr.any() {
		return nil
	}
	if rule == mixedRootsRefused {
		return fmt.Errorf("%w: %s, so a version built on it keeps a file a newer version replaced under another root, "+
			"and a restore refuses its chain without --allow-mixed-roots (#1827). %s", ErrUsage, mr.buildsOn(prev.UploadID),
			way.mixedRootsWay())
	}
	_, _ = fmt.Fprint(w, mr.warning(prev.UploadID))
	why := "--allow-mixed-roots"
	if rule == mixedRootsUnrecorded {
		why = "its resume state, saved before v0.52.0, doesn't record whether it was run with --allow-mixed-roots"
	}
	_, _ = fmt.Fprintf(w, "   This upload is recorded as a version built on it anyway (%s); restore refuses the chain without "+
		"--allow-mixed-roots\n", why)
	return nil
}

// buildsOn says of upload uploadID, the version an upload builds on, how its
// files don't share one root, for refuseMixedChain.
func (mr mixedRoots) buildsOn(uploadID string) string {
	if len(mr.roots) == 0 {
		return fmt.Sprintf("the version this upload builds on, upload %s, holds files that aren't under the source root it "+
			"records (%s): %s outside it, such as %s, from versions uploaded from different directories and merged into one "+
			"manifest", uploadID, mr.outside.SourcePath, filesCount(mr.outside.Files), mr.outside.First)
	}
	return fmt.Sprintf("the version this upload builds on, upload %s, has a version chain that records %d source roots (%s)",
		uploadID, len(mr.roots), mr.named())
}

// mixedRootsWay is the way past refuseMixedChain's refusal, and a resume's
// of refuseMixedRoot (#1827): this directory's own chain, or
// --allow-mixed-roots, which only upload takes, with --incremental. A resume
// keeps the version its upload builds on.
func (w incrementalWay) mixedRootsWay() string {
	if w.resumed == "" {
		return "Upload without --incremental to start this directory's own chain, or pass --allow-mixed-roots to build " +
			"on it anyway"
	}
	if w.by == "" {
		return "Resume with --allow-mixed-roots to build on it anyway, or use --force-restart without --incremental to " +
			"start this directory's own chain"
	}
	own := "start this directory's own chain with `cargoship upload --force-restart`, without --incremental"
	if w.by == resumeByCreate {
		own = "run the same command without --resume to start a new upload of this directory's own chain"
	}
	return fmt.Sprintf("Resume upload %s with `cargoship upload SOURCE s3://BUCKET/PREFIX --resume --incremental "+
		"--allow-mixed-roots`, its source and destination, and the manifest of the version it builds on as "+
		"--prev-manifest, to build on it anyway, or %s", w.resumed, own)
}
