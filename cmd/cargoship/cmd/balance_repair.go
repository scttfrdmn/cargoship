package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// balanceRepairOptions are how balance --repair runs (#1940).
type balanceRepairOptions struct {
	execute bool // store the repair; a dry run otherwise
	accept  bool // --accept-unresolved
	json    bool // --format json
	// store is how each write of the manifest is stored: as it was read, by
	// a run a trust flag let it through (balanceStoredAs); none otherwise.
	store []manifest.WriteOption
	// storeAs, when not nil, works out how the repair is stored instead of
	// store, once there is one to store (repairStoredUnder, #2654): nil
	// options leave store as it is. Its error is the run's, with nothing
	// stored. A dry run asks it too, of a repair to store, and its refusal
	// is the one --execute would make (the #2840 review, round 2, 3).
	storeAs func(context.Context) ([]manifest.WriteOption, error)
	// refused is why --repair --execute would be refused, which a dry run
	// says, and exits 1 (the review of #2665, round 5); nil for none. Round
	// 6, finding 3: only a repair that changes the manifest is refused, as
	// nothing else is stored. #3150: so is one whose manifest was read with
	// no ETag, as balance --execute is (balanceUnguarded).
	refused error
}

// storeOf returns how each write of the repair is stored: as storeAs works
// it out, when it is set and gives any options, and as store says
// otherwise. Its error is storeAs's.
func (o balanceRepairOptions) storeOf(ctx context.Context) ([]manifest.WriteOption, error) {
	if o.storeAs == nil {
		return o.store, nil
	}
	as, err := o.storeAs(ctx)
	switch {
	case err != nil:
		return nil, err
	case as == nil:
		return o.store, nil
	}
	return as, nil
}

// balanceRepairReport is balance --repair's JSON report.
type balanceRepairReport struct {
	*manifest.RebalanceRepairResult
	// DryRun is whether nothing was to be stored (no --execute).
	DryRun bool `json:"dry_run"`
	// Stored is whether the repaired manifest is stored.
	Stored bool `json:"stored"`
	// Refused is why --repair --execute refuses this repair, or would, ""
	// when it doesn't (the review of #2665, round 6, finding 3).
	Refused string `json:"refused,omitempty"`
}

// refuseBalanceRepairFlags refuses flags balance --repair doesn't use (#1940):
// it writes no chunk and deletes none, and it doesn't rebalance, so they
// would be accepted and ignored. Without --repair, it refuses --yes and
// --tag-chunks without --execute (#2213), for the same reason, and
// --accept-unresolved, --trust-plaintext-manifest and --trust-manifest-key
// without --execute or --dry-run, which check the upload (#2450, #2614): the
// analysis checks nothing.
func refuseBalanceRepairFlags(cmd *cobra.Command) error {
	repair, _ := cmd.Flags().GetBool("repair")
	if !repair {
		execute, _ := cmd.Flags().GetBool("execute")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		// #2708: an explicit =false asks for nothing (askingFlags), here
		// and below.
		if len(askingFlags(cmd, "accept-unresolved")) > 0 && !execute && !dryRun {
			return fmt.Errorf("%w: --accept-unresolved goes with --repair, --execute or --dry-run", ErrUsage)
		}
		for _, flag := range []string{"trust-plaintext-manifest", "trust-manifest-key"} {
			if cmd.Flags().Changed(flag) && !execute && !dryRun {
				return fmt.Errorf("%w: --%s goes with --repair, --execute or --dry-run, which judge the upload's "+
					"manifests; the analysis judges none", ErrUsage, flag)
			}
		}
		// #2213: they are --execute's. The analysis and a dry run write no
		// chunk and delete none, so `balance URL --yes --tag-chunks` did
		// nothing with them and exited 0.
		if !execute {
			return flagsApplyOnly(cmd, "with --execute", askingFlags(cmd, "yes", "tag-chunks")...)
		}
		return nil
	}
	if set := askingFlags(cmd, "threshold", "tag-chunks", "yes"); len(set) > 0 {
		return fmt.Errorf("%w: --repair writes no chunk and deletes none, and doesn't rebalance, so --%s doesn't "+
			"apply to it; drop --%s", ErrUsage, set[0], set[0])
	}
	return nil
}

// runBalanceRepair runs balance --repair on m, the manifest of upload
// uploadID read from bucket and prefix at src (#1940). It checks the files a
// balance of a release from v0.31.0 to v0.51.1 moved, as verify --deep does,
// and repairs what it can (manifest.RepairRebalancedFiles). With
// opt.execute it stores the repaired manifest when the repair changed it
// (storeRepairedManifest). It reports on cmd's output, and fails silently
// (exit 1) when a dry run finds a MISBALANCED or an UNRESOLVED file, and
// when one is left after --execute that the version's mark doesn't record.
func runBalanceRepair(ctx context.Context, cmd *cobra.Command, m *manifest.Manifest, src manifest.ManifestSource,
	s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string, opt balanceRepairOptions) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	text := out
	if opt.json {
		text = errOut // #894: stdout is the JSON report alone
	}
	before := slices.Clone(m.Files)
	r, err := manifest.RepairRebalancedFiles(ctx, s3Client, m, bucket, prefix, manifest.RebalanceRepairOptions{
		AcceptUnresolved: opt.accept, Version: versionpkg.Version, Now: time.Now()})
	if err != nil {
		return fmt.Errorf("balance --repair of %s: %w", m.UploadID, err)
	}
	// reported prints what the repair found, and with --format json its
	// report, before the run returns err: on every return (the #3184
	// review, round 2, 3).
	reported := func(state repairState, stored bool, refused, err error) error {
		printRepairFindings(text, r, state)
		if opt.json {
			if jerr := writeRepairReport(out, r, opt, stored, refused); jerr != nil {
				return errors.Join(err, jerr)
			}
		}
		return err
	}
	if r.CheckedBy != "" && src.Key == manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ) {
		if err := rerunLegacyCopies(ctx, text, s3Client, m, src, bucket, prefix, opt.execute); err != nil {
			return reported(repairDry, false, nil, err)
		}
	}
	// The review of #2665, round 6, finding 3: a repair that changes nothing
	// stores nothing, so nothing refuses it. A dry run exited 1 on it.
	var refused error
	if r.Changed() {
		refused = opt.refused
	} else if opt.refused != nil {
		_, _ = fmt.Fprintf(text, "⚠ %v. This repair changes nothing, so that doesn't stop it\n\n", opt.refused)
	}
	// The #2840 review, round 2, 3: a dry run of a repair to store says so of
	// how it would be stored (storeAs) too, as of the refusal above (#2665):
	// --execute's refusal is the dry run's, exit 1, and a read S3 failed is
	// the run's error in both.
	if !opt.execute && r.Changed() && refused == nil && opt.storeAs != nil {
		var unread *balanceChainUnread
		switch _, err := opt.storeAs(ctx); {
		case errors.As(err, &unread):
			return reported(repairDry, false, nil, err)
		case err != nil:
			refused = err
		}
	}
	if opt.execute && refused != nil {
		return reported(repairDry, false, refused, fmt.Errorf("refusing to balance %s, so nothing was changed: %w",
			m.UploadID, refused))
	}
	// The #3184 review, round 4, 2: and of the pre-#1012 copy --execute keeps
	// once it has stored the repair, which it then exits 1 on.
	var keeps bool
	if !opt.execute && r.Changed() && refused == nil {
		if keeps, err = sayKeptOnExecute(ctx, text, s3Client, bucket, m, "balance --repair --execute",
			"the repaired manifest", ", which names the chunks the repair moves its files out of"); err != nil {
			return reported(repairDry, false, nil, err)
		}
	}
	state, stored := repairDry, false
	if opt.execute && r.Changed() {
		store, err := opt.storeOf(ctx)
		if err != nil {
			return reported(repairNotStored, false, nil, err)
		}
		var serr error
		if stored, serr = storeRepairedManifest(ctx, text, errOut, s3Client, kmsClient, m, src, bucket, prefix, before,
			store); serr != nil {
			state = repairNotStored
			if stored {
				state = repairStored // what failed came after the store
			}
			// #2063 review round 1, N4: the report says what was found, and
			// whether the repair is stored.
			return reported(state, stored, nil, serr)
		}
		state = repairStored
	}
	printRepairFindings(text, r, state)
	printRepairOutcome(text, m, r, opt, stored)
	if opt.json {
		if err := writeRepairReport(out, r, opt, stored, refused); err != nil {
			return err
		}
	}
	if refused != nil {
		_, _ = fmt.Fprintf(text, "\n⛔ This balance --repair --execute would be REFUSED: %v\n", refused)
		return ErrSilent
	}
	switch {
	case !opt.execute && (r.Failed() || keeps):
		return ErrSilent
	case opt.execute && !r.Marked && (len(r.Unrepaired) > 0 || len(r.Unresolved) > 0):
		return ErrSilent
	}
	return nil
}

// rerunLegacyCopies is what a rerun of balance --repair does of m, a
// version a repair marked, read at src, which has nothing to repair: with
// execute, it removes the pre-#1012 copies of its manifest that the repair
// which stored it couldn't remove (#2063 review round 1, L4). #2841, (3):
// this run stores nothing of m, so a restore stores it as it was stored, not
// as a repair this run stored would be.
//
// The #3184 review, round 1: the restore is on condition of src, so where
// the read got no ETag (balanceUnguarded) nothing is removed that it would
// put back. Round 2, 3: and that kept each copy and failed the run, exit 1,
// before its findings, though it stores nothing (Rule A). Each copy is kept
// with a warning now, in a dry run too, and the run goes on. Round 3: so is
// a key the store gave no ETag to tell from the manifest
// (pipeline.UntoldLegacyCopiesError), which may be the manifest itself.
// Round 4, 2: in a dry run too, which checked nothing, with HEADs alone
// (pipeline.UntoldLegacyCopies).
func rerunLegacyCopies(ctx context.Context, w io.Writer, s3Client *s3.Client, m *manifest.Manifest,
	src manifest.ManifestSource, bucket, prefix string, execute bool) error {
	unguarded := balanceUnguarded(m, src, bucket, prefix)
	current := manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)
	if unguarded == nil {
		var err error
		if execute {
			err = removeLegacyRepairCopies(ctx, w, s3Client, m, src, bucket, "", nil, false, nil)
		} else {
			err = pipeline.UntoldLegacyCopies(ctx, s3Client, bucket, m.Prefix, m.UploadID, current)
		}
		if untold := (*pipeline.UntoldLegacyCopiesError)(nil); errors.As(err, &untold) {
			for _, key := range untold.Keys {
				_, _ = fmt.Fprintf(w, "⚠️  Kept the pre-#1012 manifest s3://%s/%s: the store gave no ETag on a HEAD of it, "+
					"or of the manifest s3://%s/%s, so whether it is a copy, which names the chunks an earlier balance "+
					"--repair moved this version's files out of, or the manifest itself under another key, as on a store "+
					"that keeps both keys as one object, can't be told. Run balance --repair --execute again once the "+
					"store gives the ETags, to remove it\n", bucket, termsafe.Line(key), bucket, termsafe.Line(untold.Current))
			}
			return nil
		}
		return err
	}
	var kept []pipeline.KeptLegacyManifest
	copies, err := pipeline.LegacyManifestCopies(ctx, s3Client, bucket, m.Prefix, m.UploadID, current,
		pipeline.KeepLegacyCopiesStoredAfter(&kept))
	if err != nil {
		return fmt.Errorf("check the pre-#1012 copies of the manifest of %s: %w", m.UploadID, err)
	}
	printKeptLegacyCopies(w, bucket, kept)
	for _, key := range copies {
		_, _ = fmt.Fprintf(w, "⚠️  Kept the pre-#1012 manifest s3://%s/%s, which names the chunks an earlier balance "+
			"--repair moved this version's files out of: it isn't removed, as the manifest s3://%s/%s couldn't be "+
			"stored again should removing the copy take it too, as on a store that keeps both keys as one object "+
			"(%s). Run balance --repair --execute again once the store gives the ETag, to remove it\n", bucket,
			termsafe.Line(key), bucket, termsafe.Line(current), termsafe.Line(unguarded.Error()))
	}
	return nil
}

// printKeptLegacyCopies says to w why each of kept, a pre-#1012 copy of a
// manifest S3 stored after the manifest, or gave no LastModified for, is
// kept (#2063 review round 2, R4).
func printKeptLegacyCopies(w io.Writer, bucket string, kept []pipeline.KeptLegacyManifest) {
	for _, k := range kept {
		when := "S3 gave no LastModified to tell when it stored it"
		if !k.Stored.IsZero() && !k.CurrentStored.IsZero() {
			when = fmt.Sprintf("S3 stored it at %s, after the manifest at %s", k.Stored.UTC().Format(time.RFC3339),
				k.CurrentStored.UTC().Format(time.RFC3339))
		}
		_, _ = fmt.Fprintf(w, "⚠️  Kept the pre-#1012 manifest s3://%s/%s: %s, and a release before v0.44.0, which "+
			"reads and writes only that key, may have stored it since, as the only manifest that names its chunks\n",
			bucket, termsafe.Line(k.Key), when)
	}
}

// writeRepairReport writes r, balance --repair's report, to w as JSON
// (--format json): stored is whether the repaired manifest is stored, and
// refused why --repair --execute refuses it, or would, nil for none.
func writeRepairReport(w io.Writer, r *manifest.RebalanceRepairResult, opt balanceRepairOptions, stored bool, refused error) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	report := balanceRepairReport{RebalanceRepairResult: r, DryRun: !opt.execute, Stored: stored}
	if refused != nil {
		report.Refused = refused.Error()
	}
	if err := enc.Encode(report); err != nil {
		return fmt.Errorf("write the JSON report: %w", err)
	}
	return nil
}

// repairState is how far balance --repair got: a dry run, a repair stored,
// or one whose write failed.
type repairState int

const (
	repairDry repairState = iota
	repairStored
	repairNotStored
)

// printRepairFindings prints what balance --repair found of the files an
// old balance moved, and what it repairs, as far as state.
func printRepairFindings(w io.Writer, r *manifest.RebalanceRepairResult, state repairState) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	if r.CheckedBy != "" || r.Unrecorded == 0 {
		return
	}
	p("\n🔎 Files a balance before v0.52.0 moved in %s (#1940): %d\n", r.UploadID, r.Unrecorded)
	p("   %d cleared by when they were balanced, %d by their chunk's mark, %d by their content\n",
		r.ByOrder, r.ByMark, r.ByContent)
	for _, f := range r.Repaired {
		switch state {
		case repairStored:
			p("   ✓ %s REPAIRED: points back at %s, its original chunk (was %s)\n", f.Path, f.Original, f.Key)
		case repairNotStored:
			p("   ✗ %s MISBALANCED: it holds another version's bytes (%s); the repair, which isn't stored, points it "+
				"back at %s, its original chunk\n", f.Path, f.Key, f.Original)
		default:
			p("   ✗ %s MISBALANCED: it holds another version's bytes (%s); --execute points it back at %s, its "+
				"original chunk\n", f.Path, f.Key, f.Original)
		}
	}
	if len(r.Repaired) > 0 && r.ShardStatsKept != "" {
		// The review of #2665, round 3: a recount would count those in no shard.
		p("   ⚠ The shard statistics are kept as the manifest records them, not recounted: %s, which a recount "+
			"counts in no shard\n", r.ShardStatsKept)
		// Round 4: and each repaired file is moved in them, as a recount moves it.
		for _, mv := range r.ShardStatsMoved {
			name := mv.Path
			if mv.PartIndex > 0 {
				name = fmt.Sprintf("%s part %d", mv.Path, mv.PartIndex)
			}
			switch {
			case mv.From >= 0 && mv.To >= 0:
				p("   ⚠ In them %s (%d bytes) is now counted in shard %d, no longer in shard %d\n", name, mv.Size, mv.To,
					mv.From)
			case mv.From >= 0:
				p("   ⚠ In them %s (%d bytes) is no longer counted in shard %d: its original chunk is in no shard of "+
					"this upload\n", name, mv.Size, mv.From)
			default:
				p("   ⚠ In them %s (%d bytes) is now counted in shard %d\n", name, mv.Size, mv.To)
			}
		}
	}
	for _, f := range r.Unrepaired {
		p("   ✗ %s MISBALANCED, and can't be repaired: %s (%s)\n", f.Path, f.Why, f.Key)
	}
	for _, f := range r.Unresolved {
		p("   ✗ %s UNRESOLVED: %s (%s)\n", f.Path, f.Why, f.Key)
	}
	for _, f := range r.OrderUnknown {
		p("   ⚠ %s ORDER UNKNOWN: %s (%s)\n", f.Path, f.Why, f.Key)
	}
	if r.Origins > 0 {
		verb := "record"
		if state != repairStored {
			verb = "--execute records"
		}
		p("   %d vouched for by their original chunk: %s it as their origin, so they aren't checked again\n", r.Origins, verb)
	}
}

// printRepairOutcome prints how balance --repair left m.
func printRepairOutcome(w io.Writer, m *manifest.Manifest, r *manifest.RebalanceRepairResult, opt balanceRepairOptions, stored bool) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	switch {
	case r.CheckedBy != "":
		p("✅ %s was checked for the files a balance before v0.52.0 moved by v%s, on %s: nothing to repair (#1940)\n",
			r.UploadID, r.CheckedBy, m.RebalanceCheck.CheckedAt.Format(time.RFC3339))
		if u := m.RebalanceCheck.Unresolved; len(u) > 0 {
			p("   It accepted %d unresolved: %s\n", len(u), strings.Join(u, ", "))
		}
		return
	case r.Unrecorded == 0:
		p("✅ No file of %s was moved by a balance before v0.52.0: nothing to repair (#1940)\n", r.UploadID)
		return
	}
	left := len(r.Unrepaired) + len(r.Unresolved) + len(r.OrderUnknown)
	marked := fmt.Sprintf("marks %s checked, so it isn't checked again", r.UploadID)
	if len(r.Accepted) > 0 {
		marked += fmt.Sprintf(", with %d file(s) recorded as unresolved: %s", len(r.Accepted), strings.Join(r.Accepted, ", "))
	}
	unmarked := fmt.Sprintf("%s isn't marked checked: %d moved file(s) can be neither vouched for nor repaired. "+
		"--accept-unresolved marks it checked with them recorded as unresolved", r.UploadID, left)
	switch {
	case !opt.execute && r.Marked:
		p("🔍 Dry run: nothing is stored. With --execute, balance --repair repairs %d file(s), and %s\n", len(r.Repaired), marked)
	case !opt.execute:
		p("🔍 Dry run: nothing is stored. With --execute, balance --repair repairs %d file(s), and %s\n",
			len(r.Repaired), strings.Replace(unmarked, " isn't marked", " still isn't marked", 1))
	case stored && r.Marked:
		p("✅ Repaired %d file(s) of %s, and %s\n", len(r.Repaired), r.UploadID, strings.Replace(marked, "marks", "marked", 1))
	case stored:
		p("⚠️  Repaired %d file(s) of %s, but %s\n", len(r.Repaired), r.UploadID, unmarked)
	default:
		p("⚠️  Nothing to repair in %s, and %s\n", r.UploadID, unmarked)
	}
	if left > 0 {
		p("   If the source still holds the files left, `cargoship sync --force` stores a full version with their own " +
			"bytes. If the bucket has S3 Versioning, the manifest's noncurrent version from before the balance names " +
			"the original chunks.\n")
	}
}

// storeRepairedManifest stores m, the manifest balance --repair repaired,
// on condition that the manifest is still the one read at src (#1940), as
// balance --execute stores its manifest. Another command that changed it
// since, such as a balance or a prune, keeps its own, and nothing of the
// repair is stored: no data object was written. A pre-#1012 copy at the
// legacy key, which names the moved files' rebalance chunks, is removed, as
// balance --execute removes it (#1171), with its conditional restore (#1858
// review round 7). The manifest is then read back, and each entry the
// repair changed, and its mark, must be stored as written. before is m's
// files before the repair. stored is whether the repaired manifest is
// stored, an error or not. Each write of it is stored as store says
// (balanceRepairOptions.store).
func storeRepairedManifest(ctx context.Context, w, errOut io.Writer, s3Client *s3.Client, kmsClient *kms.Client,
	m *manifest.Manifest, src manifest.ManifestSource, bucket, prefix string, before []manifest.FileEntry,
	store []manifest.WriteOption) (stored bool, err error) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("📤 Storing the repaired manifest...\n")
	var sent manifest.SentObject
	var ours manifest.ManifestSource
	if werr := m.UploadToS3(ctx, s3Client, true, append([]manifest.WriteOption{manifest.IfUnchanged(src),
		manifest.RecordSent(&sent)}, store...)...); werr != nil {
		switch {
		case errors.Is(werr, manifest.ErrManifestChanged) && manifest.IsNotFound(werr):
			// #2063 review round 1, L5: a prune deletes the manifest of a
			// version it merges into a later one, which holds its files then.
			return false, fmt.Errorf("the manifest of %s was deleted while balance --repair ran, so the repair isn't "+
				"stored: another command removed the upload (delete), or merged it into a later version (dataset "+
				"prune), which then holds the files the old balance moved; run verify --deep on the dataset's later "+
				"versions, and balance --repair on one that fails: %w", m.UploadID, werr)
		case errors.Is(werr, manifest.ErrManifestChanged):
			return false, fmt.Errorf("another command, such as a balance or a prune, changed the manifest of %s since "+
				"balance --repair read it, so the repair isn't stored; run balance --repair again: %w", m.UploadID, werr)
		}
		sctx, cancel := pipeline.SettleContext(ctx)
		defer cancel()
		got, isOurs, serr := sent.Source(sctx, s3Client)
		if serr != nil || !isOurs {
			return false, fmt.Errorf("failed to store the repaired manifest of %s: %w. S3 may still store it, only if "+
				"the manifest is still the one balance --repair read, and no data object was written either way, so run "+
				"balance --repair again to see where it stands", m.UploadID, werr)
		}
		ours = got
		p("✅ The repaired manifest is stored (the response to its write was lost)\n")
	} else {
		ours = manifest.ManifestSource{Bucket: sent.Bucket, Key: sent.Key, ETag: sent.ETag}
	}
	// The repair is stored, so the rest runs to its end (balance's #1852
	// review, nit 2).
	ctx, cancelGrace := pipeline.GraceContext(ctx)
	defer cancelGrace()

	if err := removeLegacyRepairCopies(ctx, w, s3Client, m, ours, bucket, "repaired, but ", store, true,
		unrestorableWrite(ours, "the repaired manifest of "+m.UploadID)); err != nil {
		return true, err
	}
	return true, checkRepairedManifest(ctx, s3Client, kmsClient, m, bucket, prefix, before)
}

// removeLegacyRepairCopies removes a pre-#1012 copy of m's manifest, which
// names the chunks a repair moves files out of, once m is stored at its
// normalized key as ours, as balance --execute removes one (#1171), with its
// conditional restore (#1858 review round 7). A rerun of a repaired version
// calls it too, so a removal that failed after the store is done then (#2063
// review round 1, L4). A copy S3 stored after m is kept, and it says why: a
// release before v0.44.0 may have stored it since, as the only manifest that
// names its chunks (#2063 review round 2, R4). lead begins each error.
// stored is whether this run stored m, as store says, which m is stored
// again as then (balanceRepairOptions.store). A rerun stores nothing of it,
// and m is stored again as S3 reported it stored before the removal
// (#2841, (3)), SSE-S3 asked for as such: stored as store says, as a
// repair this run stored would be, one a read trusts with no flag was stored
// as its content records, which whoever wrote it chose, and one under its
// data's key recording none outside KMS, which every read after refused.
// unrestorable, when not nil, is why m can't be stored again on condition
// of ours, which then removes nothing (pipeline.UnlessRestorable, the #3184
// review, round 1).
func removeLegacyRepairCopies(ctx context.Context, w io.Writer, s3Client *s3.Client, m *manifest.Manifest,
	ours manifest.ManifestSource, bucket, lead string, store []manifest.WriteOption, stored bool,
	unrestorable error) error {
	current := manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)
	// #2096 review, L2: restoring is whether m is being stored again, so a
	// failure of that write isn't said to be one to remove the copy.
	var restoring bool
	var was *s3.HeadObjectOutput // how current was stored before the removal
	restore := func(ctx context.Context) error {
		restoring = true
		again := store
		if !stored {
			if was == nil {
				return fmt.Errorf("how s3://%s/%s was stored before the removal isn't known", bucket, current)
			}
			again = []manifest.WriteOption{manifest.StoredUnder(reportedSSE(was))}
		}
		return m.UploadToS3(ctx, s3Client, true, append([]manifest.WriteOption{manifest.IfUnchanged(ours)}, again...)...)
	}
	var kept []pipeline.KeptLegacyManifest
	legacy, lerr := pipeline.RemoveLegacyManifests(ctx, s3Client, bucket, m.Prefix, m.UploadID, current, restore,
		pipeline.KeepLegacyCopiesStoredAfter(&kept), pipeline.RecordCurrentHead(&was), pipeline.UnlessRestorable(unrestorable))
	for _, key := range legacy {
		_, _ = fmt.Fprintf(w, "🧹 Removed the pre-#1012 manifest s3://%s/%s\n", bucket, termsafe.Line(key))
	}
	printKeptLegacyCopies(w, bucket, kept)
	switch {
	case lerr == nil:
		return nil
	case unrestorable != nil && errors.Is(lerr, unrestorable), errors.As(lerr, new(*pipeline.UntoldLegacyCopiesError)):
		return fmt.Errorf("%sa pre-#1012 manifest of %s, which names the chunks the repair moved its files out of, is "+
			"kept: %w", lead, m.UploadID, lerr)
	case errors.Is(lerr, manifest.ErrManifestChanged) && manifest.IsNotFound(lerr):
		return fmt.Errorf("%sthe manifest of %s, s3://%s/%s, was deleted while balance --repair removed its pre-#1012 "+
			"copy: another command, such as delete, removed the upload meanwhile: %w", lead, m.UploadID, bucket, current, lerr)
	case errors.Is(lerr, manifest.ErrManifestChanged):
		return fmt.Errorf("%sanother command, such as a balance, stored a manifest of %s while balance --repair removed "+
			"its pre-#1012 copy, so that command's manifest is kept; run balance --repair again: %w", lead, m.UploadID, lerr)
	case restoring:
		return fmt.Errorf("%sstoring the repaired manifest of %s again, once balance --repair removed its pre-#1012 "+
			"copy, failed, so what is at s3://%s/%s now can't be told: %w. Check it with `cargoship verify %s --deep`, "+
			"and run balance --repair --execute again if it is there", lead, m.UploadID, bucket, current, lerr,
			shellArg(uploadURL(bucket, m.Prefix, m.UploadID)))
	default:
		return fmt.Errorf("%sa pre-#1012 manifest of %s, which names the chunks the repair moved its files out of, could "+
			"not be removed: %w. The repair is stored; run balance --repair --execute again to remove it",
			lead, m.UploadID, lerr)
	}
}

// checkRepairedManifest reads the manifest of m's upload back, and checks
// that each entry of m that differs from before, the files as read, and m's
// mark, are stored as m holds them, byte for byte as JSON (#1940).
func checkRepairedManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, m *manifest.Manifest,
	bucket, prefix string, before []manifest.FileEntry) error {
	got, _, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, m.UploadID,
		manifest.DownloadOptions{})
	if err != nil {
		// #2063 review round 1, L4: a rerun doesn't check the files it
		// repaired again, as they name no rebalance chunk now.
		return fmt.Errorf("the repaired manifest of %s is stored, but reading it back to check it failed: %w. A rerun "+
			"of balance --repair doesn't check the files it repaired again; check what the manifest names with "+
			"`cargoship verify %s --deep`", m.UploadID, err, shellArg(uploadURL(bucket, prefix, m.UploadID)))
	}
	type ident struct {
		path string
		part int
	}
	stored := make(map[ident]*manifest.FileEntry, len(got.Files))
	for i := range got.Files {
		stored[ident{got.Files[i].Path, got.Files[i].PartIndex}] = &got.Files[i]
	}
	same := func(want, have any) (bool, error) {
		a, err := json.Marshal(want)
		if err != nil {
			return false, err
		}
		b, err := json.Marshal(have)
		return err == nil && bytes.Equal(a, b), err
	}
	var differ []string
	for i := range m.Files {
		f := &m.Files[i]
		if reflect.DeepEqual(before[i], *f) {
			continue
		}
		s := stored[ident{f.Path, f.PartIndex}]
		ok := s != nil
		if ok {
			if ok, err = same(f, s); err != nil {
				return fmt.Errorf("check the repaired manifest of %s: %w", m.UploadID, err)
			}
		}
		if !ok {
			differ = append(differ, f.Path)
		}
	}
	ok, err := same(m.RebalanceCheck, got.RebalanceCheck)
	if err != nil {
		return fmt.Errorf("check the repaired manifest of %s: %w", m.UploadID, err)
	}
	if !ok {
		differ = append(differ, "its mark (rebalance_check)")
	}
	if len(differ) > 0 {
		return fmt.Errorf("the manifest of %s as read back doesn't hold the repair as it was stored: %s. Another "+
			"command, such as a balance or a prune, may have stored its own since; run balance --repair again",
			m.UploadID, strings.Join(differ, ", "))
	}
	return nil
}
