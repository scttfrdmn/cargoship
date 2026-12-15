package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
type misbalancedGuard struct {
	bucket, prefix string
	// failed are the checks that found a MISBALANCED or an UNRESOLVED file.
	failed []*manifest.RebalanceCheckResult
	// unknown are those that found only files whose order can't be told and
	// that nothing vouches for: a warning, as in verify --deep (§5.1).
	unknown []*manifest.RebalanceCheckResult
}

// checkMisbalanced runs manifest.CheckRebalancedFiles on each of versions,
// as stored, read from bucket and prefix. It reads only for a version with
// files such a balance moved that the order of the balance and the
// compaction, or the chunk's mark, doesn't clear, as verify --deep does. A
// check that can't run is an error: whether the version holds such a file
// can't be told then.
func checkMisbalanced(ctx context.Context, c manifest.RebalanceCheckClient, bucket, prefix string,
	versions []*manifest.Manifest) (*misbalancedGuard, error) {
	g := &misbalancedGuard{bucket: bucket, prefix: prefix}
	for _, v := range versions {
		r, err := manifest.CheckRebalancedFiles(ctx, c, v, bucket, prefix)
		if err != nil {
			return nil, fmt.Errorf("unable to check the files a balance of a release before v0.52.0 moved in version %s "+
				"(#1940), so nothing was changed; fix the read and retry: %w", v.UploadID, err)
		}
		switch {
		case r.Failed():
			g.failed = append(g.failed, r)
		case len(r.OrderUnknown) > 0:
			g.unknown = append(g.unknown, r)
		}
	}
	return g, nil
}

// report prints, on w, each file of the versions g refuses, as verify
// --deep prints it, and, on errOut, the warning of the files whose order
// can't be told, saying that verb, the command, goes ahead.
func (g *misbalancedGuard) report(w, errOut io.Writer, verb string) {
	if g == nil {
		return
	}
	for _, r := range g.failed {
		_, _ = fmt.Fprintf(w, "\n🔎 Version %s holds files a balance of a release before v0.52.0 moved that verify --deep "+
			"fails (#1940):\n", r.UploadID)
		for _, f := range r.Misbalanced {
			_, _ = fmt.Fprintf(w, "   ✗ %s MISBALANCED: %s (%s%s)\n", f.Path, f.Why, f.Key, originOf(f))
		}
		for _, f := range r.Unresolved {
			_, _ = fmt.Fprintf(w, "   ✗ %s UNRESOLVED: %s (%s)\n", f.Path, f.Why, f.Key)
		}
	}
	for _, r := range g.unknown {
		paths := make([]string, len(r.OrderUnknown))
		for i, f := range r.OrderUnknown {
			paths[i] = f.Path
		}
		url := uploadURL(g.bucket, g.prefix, r.UploadID)
		_, _ = fmt.Fprintf(errOut, "⚠️  order unknown: version %s holds %d file(s) a balance of a release before v0.52.0 "+
			"moved, whose balance can't be ordered against the version's compaction and that nothing vouches for: %s. "+
			"The %s goes ahead (#1940). `cargoship verify %s --deep` says why; once you accept them, `cargoship "+
			"balance %s --repair --execute --accept-unresolved` marks the version checked, so they aren't checked "+
			"again.\n", r.UploadID, len(paths), strings.Join(paths, ", "), verb, url, url)
	}
}

// refusal is the error that stops verb, "prune" or "delete", when a version
// g checked holds a MISBALANCED or an UNRESOLVED file; nil otherwise. why is
// a sentence saying what verb would do to the chunks those files' own bytes
// are in.
func (g *misbalancedGuard) refusal(verb, why string) error {
	if g == nil || len(g.failed) == 0 {
		return nil
	}
	ids := make([]string, len(g.failed))
	n := 0
	var remedies []string
	for i, r := range g.failed {
		ids[i] = r.UploadID
		n += len(r.Misbalanced) + len(r.Unresolved)
		url := uploadURL(g.bucket, g.prefix, r.UploadID)
		remedies = append(remedies, fmt.Sprintf("`cargoship balance %s --repair`, then the same with --execute; for "+
			"files it can't repair, `cargoship balance %s --repair --execute --accept-unresolved`", url, url))
	}
	holds := "version " + ids[0] + " holds"
	if len(ids) > 1 {
		holds = "versions " + strings.Join(ids, ", ") + " hold"
	}
	return fmt.Errorf("refusing to %s: %s %d file(s) that a balance of a release from v0.31.0 to v0.51.1 moved and "+
		"verify --deep fails, as MISBALANCED (another version's bytes, #1930) or UNRESOLVED (nothing vouches for "+
		"them). %s. Nothing was changed. Run %s. Then run %s again", verb, holds, n, why,
		strings.Join(remedies, "; and "), verb)
}

// refuseMisbalancedPrune checks the versions plan removes and those it
// compacts, byID holding every manifest read, and refuses the prune when
// one holds a MISBALANCED or an UNRESOLVED file (misbalancedGuard),
// printing those files on out, and the files whose order can't be told on
// errOut.
func refuseMisbalancedPrune(ctx context.Context, out, errOut io.Writer, c manifest.RebalanceCheckClient,
	bucket, prefix string, plan *manifest.PrunePlan, byID map[string]*manifest.Manifest) error {
	versions := slices.Clone(plan.Prune)
	for _, id := range plan.CompactIDs {
		if m := byID[id]; m != nil {
			versions = append(versions, m)
		}
	}
	g, err := checkMisbalanced(ctx, c, bucket, prefix, versions)
	if err != nil {
		return err
	}
	g.report(out, errOut, "prune")
	return g.refusal("prune", "Pruning can merge such a file into the compaction of a version it keeps, or remove "+
		"its version, and delete the chunk that holds its own bytes, the one balance --repair points it back at (#1940)")
}
