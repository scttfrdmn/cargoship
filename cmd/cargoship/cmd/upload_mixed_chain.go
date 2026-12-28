package cmd

import (
	"fmt"
	"io"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// mixedRootsRule is how an upload that builds on a version treats a chain
// whose files don't share one source root (#1713, #1827). Its zero value
// refuses it.
type mixedRootsRule struct {
	// allowed builds on it, with a warning. Otherwise it is refused, as a
	// usage error that names --allow-mixed-roots.
	allowed bool
	// unrecorded is why a resume that builds on it has no --allow-mixed-roots
	// to apply, for the warning (resumedMixedRootsRule); "" for
	// --allow-mixed-roots itself.
	unrecorded string
}

// mixedRootsRuleOf is the rule of an upload run with --allow-mixed-roots
// (allow) or without it.
func mixedRootsRuleOf(allow bool) mixedRootsRule {
	return mixedRootsRule{allowed: allow}
}

// resumedMixedRootsRule is the rule a resume of state's upload applies
// (#1827): this run's --allow-mixed-roots, allow, or the one the upload was
// run with, which its state records. A state that records none builds on the
// chain with a warning that says why it records none (#1863 review round 2):
// a cycle of `cargoship sync` or a ghostship agent, which takes no
// --allow-mixed-roots, whichever version saved it, or an upload whose state
// was saved before v0.52.0, which couldn't have been run with a flag that
// didn't exist yet. `upload --incremental` records it since.
func resumedMixedRootsRule(state *resume.UploadState, allow bool) mixedRootsRule {
	s := state.Settings
	switch {
	case allow:
		return mixedRootsRule{allowed: true}
	case s != nil && s.AllowMixedRoots != nil:
		return mixedRootsRule{allowed: *s.AllowMixedRoots}
	}
	// #1848 item 1: a state saved before v0.52.0 that may be an upload's
	// gets the wording below.
	if c := cycleOf(state); c != "" && c != cycleUnrecorded {
		return mixedRootsRule{allowed: true,
			unrecorded: fmt.Sprintf("this upload was run by %s, which takes no --allow-mixed-roots", cycleName(c))}
	}
	return mixedRootsRule{allowed: true, unrecorded: "this upload's resume state, saved before v0.52.0, doesn't record " +
		"whether it was run with --allow-mixed-roots"}
}

// chainMixedRoots is how the files of the dataset prev's version chain holds
// don't share one source root (#1827): the roots its versions record, when
// they differ, or, when they agree, its files outside the root it records,
// as a compacted chain of two roots holds them. chain is prev's chain, newest
// first (chain[0] is prev): the part of it that was read, when not all of it
// could be (#1863 review round 2). When it is nil or empty, prev alone is
// looked at. Its zero value when they do share one.
func chainMixedRoots(prev *manifest.Manifest, chain []*manifest.Manifest) mixedRoots {
	if len(chain) == 0 {
		chain = []*manifest.Manifest{prev}
	}
	return mixedRootsOf(chain, manifest.MergeChain(chain))
}

// refuseMixedChain refuses an upload built on prev, whose version chain
// (chainMixedRoots) already doesn't share one source root, unless rule
// allows it, and otherwise warns on w (#1827). Readers warn about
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
	if !rule.allowed {
		return fmt.Errorf("%w: %s, so a version built on it keeps a file a newer version replaced under another root, "+
			"and a restore refuses its chain without --allow-mixed-roots (#1827). %s", ErrUsage, mr.buildsOn(prev.UploadID),
			way.mixedRootsWay())
	}
	_, _ = fmt.Fprint(w, mr.warning(w, prev.UploadID))
	why := "--allow-mixed-roots"
	if rule.unrecorded != "" {
		why = rule.unrecorded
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
