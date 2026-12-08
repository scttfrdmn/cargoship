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

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// balanceRepairOptions are how balance --repair runs (#1940).
type balanceRepairOptions struct {
	execute bool // store the repair; a dry run otherwise
	accept  bool // --accept-unresolved
	json    bool // --format json
}

// balanceRepairReport is balance --repair's JSON report.
type balanceRepairReport struct {
	*manifest.RebalanceRepairResult
	// DryRun is whether nothing was to be stored (no --execute).
	DryRun bool `json:"dry_run"`
	// Stored is whether the repaired manifest is stored.
	Stored bool `json:"stored"`
}

// refuseBalanceRepairFlags refuses flags balance --repair doesn't use, and
// --accept-unresolved without it (#1940): it writes no chunk and deletes
// none, and it doesn't rebalance, so they would be accepted and ignored.
func refuseBalanceRepairFlags(cmd *cobra.Command) error {
	repair, _ := cmd.Flags().GetBool("repair")
	if !repair {
		if cmd.Flags().Changed("accept-unresolved") {
			return fmt.Errorf("%w: --accept-unresolved goes with --repair", ErrUsage)
		}
		return nil
	}
	for _, flag := range []string{"threshold", "tag-chunks", "yes"} {
		if cmd.Flags().Changed(flag) {
			return fmt.Errorf("%w: --repair writes no chunk and deletes none, and doesn't rebalance, so --%s doesn't "+
				"apply to it; drop --%s", ErrUsage, flag, flag)
		}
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
	state, stored := repairDry, false
	if opt.execute && r.Changed() {
		serr := storeRepairedManifest(ctx, text, errOut, s3Client, kmsClient, m, src, bucket, prefix, before)
		if serr != nil {
			printRepairFindings(text, r, repairNotStored)
			return serr
		}
		state, stored = repairStored, true
	}
	printRepairFindings(text, r, state)
	printRepairOutcome(text, m, r, opt, stored)
	if opt.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(balanceRepairReport{RebalanceRepairResult: r, DryRun: !opt.execute, Stored: stored}); err != nil {
			return fmt.Errorf("write the JSON report: %w", err)
		}
	}
	switch {
	case !opt.execute && r.Failed():
		return ErrSilent
	case opt.execute && !r.Marked && (len(r.Unrepaired) > 0 || len(r.Unresolved) > 0):
		return ErrSilent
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
// files before the repair.
func storeRepairedManifest(ctx context.Context, w, errOut io.Writer, s3Client *s3.Client, kmsClient *kms.Client,
	m *manifest.Manifest, src manifest.ManifestSource, bucket, prefix string, before []manifest.FileEntry) error {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	if !src.GuardsWriteOf(m, false) {
		_, _ = fmt.Fprintf(errOut, "Warning: S3 gave no ETag for the manifest s3://%s/%s, so this repair can't check "+
			"that no other command, such as a balance or a prune, changed it before the repaired one is stored\n",
			bucket, src.Key)
	}
	p("📤 Storing the repaired manifest...\n")
	var sent manifest.SentObject
	var ours manifest.ManifestSource
	if werr := m.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(src), manifest.RecordSent(&sent)); werr != nil {
		switch {
		case errors.Is(werr, manifest.ErrManifestChanged) && manifest.IsNotFound(werr):
			return fmt.Errorf("the manifest of %s was deleted while balance --repair ran: another command, such as "+
				"prune or delete, removed the upload, so the repair isn't stored and there is nothing to repair: %w",
				m.UploadID, werr)
		case errors.Is(werr, manifest.ErrManifestChanged):
			return fmt.Errorf("another command, such as a balance or a prune, changed the manifest of %s since "+
				"balance --repair read it, so the repair isn't stored; run balance --repair again: %w", m.UploadID, werr)
		}
		sctx, cancel := pipeline.SettleContext(ctx)
		defer cancel()
		got, isOurs, serr := sent.Source(sctx, s3Client)
		if serr != nil || !isOurs {
			return fmt.Errorf("failed to store the repaired manifest of %s: %w. S3 may still store it, only if the "+
				"manifest is still the one balance --repair read, and no data object was written either way, so run "+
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

	current := manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)
	restore := func(ctx context.Context) error { return m.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(ours)) }
	legacy, lerr := pipeline.RemoveLegacyManifests(ctx, s3Client, bucket, m.Prefix, m.UploadID, current, restore)
	for _, key := range legacy {
		p("🧹 Removed the pre-#1012 manifest s3://%s/%s\n", bucket, key)
	}
	switch {
	case lerr == nil:
	case errors.Is(lerr, manifest.ErrManifestChanged) && manifest.IsNotFound(lerr):
		return fmt.Errorf("repaired, but the manifest of %s, s3://%s/%s, was deleted while balance --repair removed "+
			"its pre-#1012 copy: another command, such as delete, removed the upload meanwhile: %w",
			m.UploadID, bucket, current, lerr)
	case errors.Is(lerr, manifest.ErrManifestChanged):
		return fmt.Errorf("repaired, but another command, such as a balance, stored a manifest of %s while balance "+
			"--repair removed its pre-#1012 copy, so that command's manifest is kept; run balance --repair again: %w",
			m.UploadID, lerr)
	default:
		return fmt.Errorf("repaired, but a pre-#1012 manifest of %s, which names the chunks the repair moved its "+
			"files out of, could not be removed: %w", m.UploadID, lerr)
	}
	return checkRepairedManifest(ctx, s3Client, kmsClient, m, bucket, prefix, before)
}

// checkRepairedManifest reads the manifest of m's upload back, and checks
// that each entry of m that differs from before, the files as read, and m's
// mark, are stored as m holds them, byte for byte as JSON (#1940).
func checkRepairedManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, m *manifest.Manifest,
	bucket, prefix string, before []manifest.FileEntry) error {
	got, _, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, m.UploadID,
		manifest.DownloadOptions{})
	if err != nil {
		return fmt.Errorf("the repaired manifest of %s is stored, but reading it back to check it failed; run "+
			"balance --repair again to check it: %w", m.UploadID, err)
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
