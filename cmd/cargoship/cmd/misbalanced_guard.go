package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// misbalancedGuard is what a check of the versions a prune or a delete would
// remove or compact found of the files a balance of a release from v0.31.0 to
// v0.51.1 moved (#1940 design, PR 5). Such a balance of a compacted version
// could store another version's bytes as a file (#1930), and balance --repair
// points such a file back at its original chunk, which still holds its own
// bytes. A prune that merges the file into a compaction, or removes its
// version, and a delete of its version, delete that chunk, and with it the
// repair. So they refuse a version that verify --deep fails, until balance
// --repair repairs it or --accept-unresolved marks it checked. A version
// marked checked isn't checked again.
//
// #2432: they refuse too, until the command is given --accept-unresolved, a
// version with a file whose order can't be told, which only warned. A prune
// merged such a file, deleted the archived original that could have settled
// it, and the merge then read as clean. Accepted, the files are recorded in
// the compaction's mark, where verify --deep reports them. And a version the
// command keeps is checked, of the files a balance of a version it removes
// moved, whose original chunks it deletes. A copy of an upload, which
// balance --repair refuses, is checked. Delete warns only of a copy's files,
// as it deletes none of a copy's originals but the version's own. Prune
// refuses them, until --accept-unresolved, failing ones too (#2432
// re-review): it merges such a file into a compaction and deletes its
// original in the copy's bucket, its own bytes if the dataset was moved.
//
// #2450: balance --execute, and its dry run, check the version they
// rebalance too (checkBalanceMisbalanced): it deletes the chunks it vacates.
type misbalancedGuard struct {
	bucket, prefix string
	accept         bool // --accept-unresolved
	// failed are the checks that found a MISBALANCED or an UNRESOLVED file.
	failed []*guardCheck
	// unknown are those that found only files whose order can't be told and
	// that nothing vouches for (§5.1).
	unknown []*guardCheck
	// copies are the checks of copies, which only warn (delete), and held
	// those of copies that refuse until --accept-unresolved (prune).
	copies, held []*guardCheck
	// members are the removed versions' checks, as a compaction takes them
	// (CompactionRebalanceCheck), by upload ID: what the prune's
	// compactions record.
	members map[string]*manifest.MemberRebalanceCheck
}

// guardCheck is one version's check.
type guardCheck struct {
	*manifest.RebalanceCheckResult
	// by are the removed versions whose balance moved the files of a kept
	// version that are checked; nil for a removed version.
	by []string
	// into is the kept version a prune's compaction merges a removed version
	// into, "" when none does.
	into string
	// copied says how a copy isn't the upload it records (copiedUpload).
	copied string
}

// kept reports whether c is of a version the command keeps.
func (c *guardCheck) kept() bool { return c.by != nil }

// guardVersion is a version checkMisbalanced checks: one the command removes
// or merges, or, with by set, one it keeps, of what a balance of the versions
// by names moved. copied says how it is a copy (copiedUpload); into is the
// version a prune's compaction merges it into.
type guardVersion struct {
	m      *manifest.Manifest
	by     []string
	into   string
	copied string
}

// checkMisbalanced runs manifest.CheckRebalancedFiles on each of versions,
// as stored, read from bucket and prefix, and CheckRebalancedFilesUnder on
// a kept one. It reads only for a version with files such a balance moved
// that the order of the balance and the compaction, or the chunk's mark,
// doesn't clear, as verify --deep does. A check that can't run is an error:
// whether the version holds such a file can't be told then. With
// warnCopies, as delete has it, a copy only warns, its check that can't run
// too.
func checkMisbalanced(ctx context.Context, warn io.Writer, c manifest.RebalanceCheckClient, bucket, prefix string,
	versions []guardVersion, accept, warnCopies bool) (*misbalancedGuard, error) {
	g := &misbalancedGuard{bucket: bucket, prefix: prefix, accept: accept,
		members: map[string]*manifest.MemberRebalanceCheck{}}
	for _, v := range versions {
		var r *manifest.RebalanceCheckResult
		var err error
		if v.by != nil {
			r, err = manifest.CheckRebalancedFilesUnder(ctx, c, v.m, bucket, prefix, v.by)
		} else {
			r, err = manifest.CheckRebalancedFiles(ctx, c, v.m, bucket, prefix)
		}
		switch {
		case err != nil && v.copied != "" && warnCopies:
			_, _ = fmt.Fprintf(warn, "⚠️  Couldn't check the files a balance of a release before v0.52.0 moved in "+
				"version %s, a copy (%s), which nothing refuses for them (#1940): %v\n", v.m.UploadID, v.copied, err)
			continue
		case err != nil:
			return nil, fmt.Errorf("unable to check the files a balance of a release before v0.52.0 moved in version %s "+
				"(#1940), so nothing was changed; fix the read and retry: %w", v.m.UploadID, err)
		}
		if v.by == nil {
			g.members[v.m.UploadID] = r.MemberCheck(accept, v.copied != "" && !warnCopies)
		}
		gc := &guardCheck{RebalanceCheckResult: r, by: v.by, into: v.into, copied: v.copied}
		switch {
		case !r.Failed() && len(r.OrderUnknown) == 0:
		case v.copied != "" && warnCopies:
			g.copies = append(g.copies, gc)
		case v.copied != "":
			g.held = append(g.held, gc)
		case r.Failed():
			g.failed = append(g.failed, gc)
		default:
			g.unknown = append(g.unknown, gc)
		}
	}
	return g, nil
}

// report prints, on w, each file of the versions g refuses or warns of, as
// verify --deep prints it, and, on errOut, the warnings of the files
// accepted and of the copies.
func (g *misbalancedGuard) report(w, errOut io.Writer, verb string) {
	if g == nil {
		return
	}
	for _, c := range slices.Concat(g.failed, g.unknown, g.held) {
		switch {
		case c.kept():
			_, _ = fmt.Fprintf(w, "\n🔎 Version %s, which the %s keeps, holds files a balance of version %s, which it "+
				"removes, moved, before v0.52.0; verify --deep can't clear them, and the %s deletes the chunks of %s "+
				"(#2432):\n", c.UploadID, verb, strings.Join(c.by, ", "), verb, strings.Join(c.by, ", "))
		default:
			_, _ = fmt.Fprintf(w, "\n🔎 Version %s holds files a balance of a release before v0.52.0 moved that verify "+
				"--deep can't clear (#1940):\n", c.UploadID)
		}
		if c.copied != "" {
			_, _ = fmt.Fprintf(w, "   It is a copy (%s), which balance --repair refuses to repair (#2432).\n", c.copied)
		}
		printGuardFiles(w, c.RebalanceCheckResult)
	}
	if g.accept {
		for _, c := range g.unknown {
			_, _ = fmt.Fprintf(errOut, "⚠️  --accept-unresolved accepts the %d file(s) of version %s whose order can't "+
				"be told: %s. %s (#2432).\n", len(c.OrderUnknown), c.UploadID, strings.Join(movedPaths(c.OrderUnknown), ", "),
				acceptedFate(verb, c))
		}
		for _, c := range g.held {
			files := slices.Concat(c.Misbalanced, c.Unresolved, c.OrderUnknown)
			_, _ = fmt.Fprintf(errOut, "⚠️  --accept-unresolved accepts the %d file(s) of version %s, a copy (%s) that "+
				"balance --repair refuses to repair: %s. %s (#2432).\n", len(files), c.UploadID, c.copied,
				strings.Join(movedPaths(files), ", "), acceptedFate(verb, c))
		}
	}
	for _, c := range g.copies {
		_, _ = fmt.Fprintf(errOut, "⚠️  Version %s is a copy (%s), and balance --repair refuses a copy, so the %s doesn't "+
			"refuse it for these files, which a balance of a release before v0.52.0 moved and verify --deep can't "+
			"clear. If it was moved here, it may be the only copy: restore them, or repair the original, first (#2432):\n",
			c.UploadID, c.copied, verb)
		printGuardFiles(errOut, c.RebalanceCheckResult)
	}
}

// acceptedFate says what becomes of a version's accepted files that verb
// removes, merges or, "balance", rebalances.
func acceptedFate(verb string, c *guardCheck) string {
	switch {
	case c.kept() && verb == "delete":
		// #2432 re-review, item 3: the delete removes the backup the check
		// reads, and with --allow-dependents the chunks of the version it
		// deletes, which the kept version names.
		return "The version is kept, but the delete removes " + strings.Join(c.by, ", ") + "'s compaction backup, " +
			"which their check reads, and with --allow-dependents its chunks, which the version names: verify --deep " +
			"then reports those chunks missing"
	case c.kept():
		return "The version is kept, and they stay as they are; verify --deep still reports them"
	case verb == "balance":
		// #2450: a balance moves such a file with no origin recorded, so
		// verify --deep still checks it, and deletes the chunks it vacates.
		return "The balance may move them, recording no origin, and delete chunks a check of them reads; " +
			"verify --deep still reports them"
	case c.into != "":
		// #2432 re-review, item 4: compactVersion refuses a merge it
		// can't mark, which would read them as clean.
		return "The " + verb + " records them as unresolved in the compaction of version " + c.into +
			" (rebalance_check), where verify --deep reports them, or refuses that compaction when it can't mark it"
	}
	return "The " + verb + " deletes them with their version"
}

// printGuardFiles prints, on w, the files r found, as verify --deep does,
// each with the archived objects that it needs restored.
func printGuardFiles(w io.Writer, r *manifest.RebalanceCheckResult) {
	line := func(f manifest.MovedFile, what, origin string) {
		_, _ = fmt.Fprintf(w, "   ✗ %s %s: %s (%s%s)\n", f.Path, what, f.Why, f.Key, origin)
	}
	for _, f := range r.Misbalanced {
		line(f, "MISBALANCED", originOf(f))
	}
	for _, f := range r.Unresolved {
		line(f, "UNRESOLVED", "")
	}
	for _, f := range r.OrderUnknown {
		line(f, "ORDER UNKNOWN", "")
	}
	for _, a := range r.ArchivedBackups {
		_, _ = fmt.Fprintf(w, "   ⚠ %s\n", a)
	}
}

// movedPaths are the paths of fs.
func movedPaths(fs []manifest.MovedFile) []string {
	ps := make([]string, len(fs))
	for i, f := range fs {
		ps[i] = f.Path
	}
	return ps
}

// archivedOf are the archived objects the files c found need restored, each
// once, and whether c names archived backups.
func archivedOf(cs []*guardCheck) (objects []string, backups bool) {
	for _, c := range cs {
		for _, fs := range [][]manifest.MovedFile{c.Misbalanced, c.Unresolved, c.OrderUnknown} {
			for _, f := range fs {
				for _, a := range f.Archived {
					if !slices.Contains(objects, a) {
						objects = append(objects, a)
					}
				}
			}
		}
		backups = backups || len(c.ArchivedBackups) > 0
	}
	return objects, backups
}

// refusal is the error that stops verb, "prune", "delete" or "balance"
// (#2450), when a version g checked holds a MISBALANCED or an UNRESOLVED
// file, or, without --accept-unresolved, a file whose order can't be told,
// or a copy prune holds any of them; nil otherwise. why is a sentence saying
// what verb would do to the chunks a repair or a check of those files reads.
func (g *misbalancedGuard) refusal(verb, why string) error {
	if g == nil {
		return nil
	}
	var unknown, held []*guardCheck
	if !g.accept {
		// #2432 re-review, item 6: a failing version's files whose order
		// can't be told need --accept-unresolved too, once it is repaired.
		for _, c := range slices.Concat(g.unknown, g.failed) {
			if len(c.OrderUnknown) > 0 {
				unknown = append(unknown, c)
			}
		}
		held = g.held
	}
	if len(g.failed) == 0 && len(unknown) == 0 && len(held) == 0 {
		return nil
	}
	holds := func(cs []*guardCheck, n int) string {
		ids := make([]string, len(cs))
		for i, c := range cs {
			ids[i] = c.UploadID
		}
		if len(ids) == 1 {
			return fmt.Sprintf("version %s holds %d file(s)", ids[0], n)
		}
		return fmt.Sprintf("versions %s hold %d file(s)", strings.Join(ids, ", "), n)
	}
	var found, remedies []string
	if objects, backups := archivedOf(slices.Concat(g.failed, unknown, held)); len(objects) > 0 || backups {
		restore := "Restore the archived objects the check needs first"
		if len(objects) > 0 {
			restore += ": " + strings.Join(objects, ", ")
		}
		if backups {
			restore += ", and the archived compaction backups named above"
		}
		remedies = append(remedies, restore+"; the check then reads them, and may clear the files or repair them")
	}
	if len(g.failed) > 0 {
		n := 0
		var repairs []string
		for _, c := range g.failed {
			n += len(c.Misbalanced) + len(c.Unresolved)
			url := shellArg(uploadURL(g.bucket, g.prefix, c.UploadID)) // #2046
			repairs = append(repairs, fmt.Sprintf("`cargoship balance %s --repair`, then the same with --execute; "+
				"for files it can't repair, `cargoship balance %s --repair --execute --accept-unresolved`", url, url))
		}
		found = append(found, holds(g.failed, n)+" that a balance of a release from v0.31.0 to v0.51.1 moved and "+
			"verify --deep fails, as MISBALANCED (another version's bytes, #1930) or UNRESOLVED (nothing vouches for "+
			"them)")
		lets := "lets prune and delete remove what is left"
		if verb == "balance" {
			lets = "lets balance move them" // #2450
		}
		remedies = append(remedies, "Run "+strings.Join(repairs, "; and ")+", which accepts them as they are and "+lets)
	}
	if len(unknown) > 0 {
		n := 0
		for _, c := range unknown {
			n += len(c.OrderUnknown)
		}
		found = append(found, holds(unknown, n)+" that such a balance moved, whose balance can't be ordered against "+
			"its version's compaction and that nothing vouches for (ORDER UNKNOWN)")
		accept := "To accept those as they are, run the " + verb + " again with --accept-unresolved"
		switch verb {
		case "prune":
			accept += "; a compaction that merges them records them as unresolved, and verify --deep keeps reporting them"
		case "balance": // #2450
			accept += "; the balance moves them with no origin recorded, and verify --deep keeps reporting them"
		}
		remedies = append(remedies, accept)
	}
	// #2432 re-review, item 1: a prune of a copy merges such a file into a
	// compaction and deletes its original in the copy's bucket, which is
	// its own bytes if the dataset was moved there.
	for _, c := range held {
		n := len(c.Misbalanced) + len(c.Unresolved) + len(c.OrderUnknown)
		found = append(found, fmt.Sprintf("version %s, a copy (%s), holds %d file(s) that a balance of a release "+
			"from v0.31.0 to v0.51.1 moved and verify --deep can't clear", c.UploadID, c.copied, n))
	}
	if len(held) > 0 {
		remedies = append(remedies, "balance --repair refuses a copy: repair the original and copy it again, or "+
			"restore the files from it; to accept them as they are, run the "+verb+" again with --accept-unresolved, "+
			"and a compaction that merges them records them as unresolved, where verify --deep keeps reporting them")
	}
	return fmt.Errorf("refusing to %s: %s. %s. Nothing was changed. %s. Then run %s again", verb,
		strings.Join(found, "; and "), why, strings.Join(remedies, ". "), verb)
}

// balanceMisbalancedWhy says what balance --execute would do to the chunks a
// repair or a check of a file misbalancedGuard refuses reads (#2450).
const balanceMisbalancedWhy = "Balancing deletes the chunks it vacates, which can be the chunk that holds such a " +
	"file's own bytes, the one a repair or a check of it reads, and moves the file with no origin recorded (#2450)"

// checkBalanceMisbalanced checks upload m, read from src at bucket and
// prefix, before balance --execute or --dry-run rebalances it (#2450), as
// prune and delete check a version they remove (misbalancedGuard), and
// prints, on out, the files it refuses, and the warnings on errOut. Only
// --repair checked it, so a plain balance moved a file that verify --deep
// fails, and deleted the chunks it vacated, which can hold the file's own
// bytes, the ones its repair reads. An upload threshold calls balanced isn't
// checked: nothing is moved, and nothing deleted. A copy only warns, as
// --execute refuses it (refuseRelocatedRebalance). The check reads the
// manifest the balance read, whose write is conditional on it, so a
// manifest another command changed meanwhile isn't stored. Nor is one that
// names an object whose upload can't be told: the balance refuses it before
// it reads anything (pipeline.ShardBalance.UnattributedEntries).
//
// #2658: nor is one no move of a whole file would make less imbalanced
// (pipeline.ShardBalance.NoGain), which a balance leaves as it is since
// #2629. The check refused it, exit 1, though the balance would write and
// delete nothing.
func checkBalanceMisbalanced(ctx context.Context, out, errOut io.Writer, c manifest.RebalanceCheckClient,
	m *manifest.Manifest, src manifest.ManifestSource, bucket, prefix string, threshold float64,
	accept bool) (*misbalancedGuard, error) {
	if b, err := pipeline.AnalyzeShardBalance(m, threshold); err == nil &&
		(b.IsBalanced || b.NoGain || b.UnattributedEntries > 0) {
		return nil, nil
	}
	g, err := checkMisbalanced(ctx, errOut, c, bucket, prefix,
		[]guardVersion{{m: m, copied: copiedUpload(m, src.RelocatedFrom, bucket, prefix)}}, accept, true)
	if err != nil {
		return nil, err
	}
	g.report(out, errOut, "balance")
	return g, nil
}

// refuseMisbalancedPrune checks the versions plan removes and those it
// compacts, and each version it keeps of the files a balance of a version
// it removes moved, byID holding every manifest read. It refuses the prune
// when one holds a MISBALANCED or an UNRESOLVED file, or, unless accept, one
// whose order can't be told (misbalancedGuard), printing those files on out,
// and the warnings on errOut. It returns the guard, whose members the
// prune's compactions record.
func refuseMisbalancedPrune(ctx context.Context, out, errOut io.Writer, c manifest.RebalanceCheckClient,
	bucket, prefix string, plan *manifest.PrunePlan, byID map[string]*manifest.Manifest, accept bool) (*misbalancedGuard, error) {
	// The kept version each removed one is merged into: the compaction whose
	// chain runs through it.
	into := map[string]string{}
	for _, id := range plan.CompactIDs {
		for m := byID[id]; m != nil && m.PreviousManifestID != ""; m = byID[m.PreviousManifestID] {
			if _, ok := into[m.PreviousManifestID]; !ok {
				into[m.PreviousManifestID] = id
			}
		}
	}
	var versions []guardVersion
	removed := make([]string, 0, len(plan.Prune))
	seen := map[string]bool{}
	add := func(m *manifest.Manifest, by []string) {
		versions = append(versions, guardVersion{m: m, by: by, into: into[m.UploadID],
			copied: copiedUpload(m, "", bucket, prefix)})
	}
	for _, m := range plan.Prune {
		removed = append(removed, m.UploadID)
		seen[m.UploadID] = true
		add(m, nil)
	}
	for _, id := range plan.CompactIDs {
		if m := byID[id]; m != nil && !seen[id] {
			seen[id] = true
			add(m, nil)
		}
	}
	// #2432 review finding 3: a version kept as it is may name a file a
	// balance of a removed version moved, whose original chunk the prune
	// deletes, as a compaction an earlier prune left standing does.
	if len(removed) > 0 {
		for _, m := range plan.Keep {
			if !seen[m.UploadID] {
				add(m, removed)
			}
		}
	}
	g, err := checkMisbalanced(ctx, errOut, c, bucket, prefix, versions, accept, false)
	if err != nil {
		return nil, err
	}
	g.report(out, errOut, "prune")
	return g, g.refusal("prune", "Pruning deletes the chunks a repair or a check of such a file reads: it can merge "+
		"the file into the compaction of a version it keeps, where its version's evidence is gone, or remove its "+
		"version (#1940)")
}
