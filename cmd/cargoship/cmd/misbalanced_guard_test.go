package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestMisbalancedGuard pins what #1940's guard of prune and delete says
// (PR 5 of its design): nothing for no check or a clean one; a refusal that
// names each version that fails, the files it counts, its repair, and the
// archived objects to restore first; and, #2432, a refusal of files whose
// order can't be told until --accept-unresolved, which then says where the
// files go.
func TestMisbalancedGuard(t *testing.T) {
	const why = "Pruning deletes the chunks a repair or a check of such a file reads"
	moved := func(p string, archived ...string) manifest.MovedFile {
		return manifest.MovedFile{Path: p, Key: "k/" + p, Why: "w " + p, Archived: archived}
	}
	check := func(r manifest.RebalanceCheckResult) *guardCheck { return &guardCheck{RebalanceCheckResult: &r} }

	t.Run("no check", func(t *testing.T) {
		var g *misbalancedGuard
		assert.NoError(t, g.refusal("prune", why))
		var out, errOut strings.Builder
		g.report(&out, &errOut, "prune")
		assert.Empty(t, out.String()+errOut.String())
	})
	t.Run("clean", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p"}
		assert.NoError(t, g.refusal("prune", why))
	})
	t.Run("two versions that fail", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p", failed: []*guardCheck{
			check(manifest.RebalanceCheckResult{UploadID: "u1", Misbalanced: []manifest.MovedFile{moved("a")},
				Unresolved: []manifest.MovedFile{moved("b")}, OrderUnknown: []manifest.MovedFile{moved("d")}}),
			check(manifest.RebalanceCheckResult{UploadID: "u2", Unresolved: []manifest.MovedFile{moved("c")}}),
		}}
		err := g.refusal("delete", why)
		require.Error(t, err)
		msg := err.Error()
		assert.True(t, strings.HasPrefix(msg, "refusing to delete: versions u1, u2 hold 3 file(s) "), msg)
		assert.Contains(t, msg, why+". Nothing was changed.")
		for _, id := range []string{"u1", "u2"} {
			url := uploadURL("b", "p", id)
			assert.Contains(t, msg, "`cargoship balance "+url+" --repair`, then the same with --execute")
			assert.Contains(t, msg, "`cargoship balance "+url+" --repair --execute --accept-unresolved`")
		}
		assert.Contains(t, msg, ", which accepts them as they are and lets prune and delete remove what is left")
		// #2450: balance --execute refuses them until the repair.
		assert.Contains(t, g.refusal("balance", why).Error(), ", which accepts them as they are and lets balance move them")
		assert.NotContains(t, msg, "Restore", "nothing is archived")
		assert.True(t, strings.HasSuffix(msg, "Then run delete again"), msg)
		// #2432 re-review, item 6: and u1's file whose order can't be told,
		// which would refuse the delete again once u1 is repaired.
		assert.Contains(t, msg, "; and version u1 holds 1 file(s) that such a balance moved, whose balance can't be "+
			"ordered against its version's compaction", msg)
		assert.Contains(t, msg, "run the delete again with --accept-unresolved", msg)
		g.accept = true
		accepted := g.refusal("delete", why)
		require.Error(t, accepted, "--accept-unresolved accepts no failing file")
		assert.NotContains(t, accepted.Error(), "ORDER UNKNOWN")
		g.accept = false

		var out, errOut strings.Builder
		g.report(&out, &errOut, "delete")
		assert.Contains(t, out.String(), "🔎 Version u1 holds files")
		assert.Contains(t, out.String(), "   ✗ a MISBALANCED: w a (k/a)\n")
		assert.Contains(t, out.String(), "   ✗ b UNRESOLVED: w b (k/b)\n")
		assert.Contains(t, out.String(), "   ✗ d ORDER UNKNOWN: w d (k/d)\n", "a failing version's other files too")
		assert.Contains(t, out.String(), "🔎 Version u2 holds files")
		assert.Empty(t, errOut.String())
	})
	// #2046: the repair it names is quoted for the shell, as a prefix may
	// hold a space or a quote.
	t.Run("a prefix the shell would split", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "it's mine", failed: []*guardCheck{
			check(manifest.RebalanceCheckResult{UploadID: "u1", Unresolved: []manifest.MovedFile{moved("a")}}),
		}}
		err := g.refusal("prune", why)
		require.Error(t, err)
		url := onPlatform(`'s3://b/it'\''s mine/uploads/u1'`, `'s3://b/it''s mine/uploads/u1'`)
		assert.Contains(t, err.Error(), "`cargoship balance "+url+" --repair`, then the same with --execute")
		assert.Contains(t, err.Error(), "`cargoship balance "+url+" --repair --execute --accept-unresolved`")
	})
	t.Run("an archived chunk", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p", failed: []*guardCheck{
			check(manifest.RebalanceCheckResult{UploadID: "u1", Unresolved: []manifest.MovedFile{moved("a", "p/x.tar")}}),
		}, unknown: []*guardCheck{
			check(manifest.RebalanceCheckResult{UploadID: "u2", OrderUnknown: []manifest.MovedFile{moved("b", "p/y.tar", "p/x.tar")}}),
		}}
		err := g.refusal("prune", why)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Nothing was changed. Restore the archived objects the check needs first: "+
			"p/x.tar, p/y.tar; the check then reads them")
	})
	t.Run("order unknown only", func(t *testing.T) {
		unknown := func(into string, by []string) []*guardCheck {
			return []*guardCheck{{RebalanceCheckResult: &manifest.RebalanceCheckResult{UploadID: "u1",
				OrderUnknown: []manifest.MovedFile{moved("a"), moved("b")}}, into: into, by: by}}
		}
		g := &misbalancedGuard{bucket: "b", prefix: "p", unknown: unknown("", nil)}
		err := g.refusal("prune", why)
		require.Error(t, err)
		msg := err.Error()
		assert.True(t, strings.HasPrefix(msg, "refusing to prune: version u1 holds 2 file(s) that such a balance "+
			"moved, whose balance can't be ordered against its version's compaction and that nothing vouches for "+
			"(ORDER UNKNOWN). "), msg)
		assert.Contains(t, msg, "run the prune again with --accept-unresolved; a compaction that merges them records "+
			"them as unresolved, and verify --deep keeps reporting them")
		assert.NotContains(t, msg, "cargoship balance", "nothing to repair")
		// #2450: balance --execute refuses them too.
		balance := g.refusal("balance", why)
		require.Error(t, balance)
		assert.Contains(t, balance.Error(), "run the balance again with --accept-unresolved; the balance moves them "+
			"with no origin recorded, and verify --deep keeps reporting them")
		assert.True(t, strings.HasSuffix(balance.Error(), "Then run balance again"), balance.Error())
		var out, errOut strings.Builder
		g.report(&out, &errOut, "prune")
		assert.Contains(t, out.String(), "   ✗ a ORDER UNKNOWN: w a (k/a)\n")
		assert.Empty(t, errOut.String(), "not accepted")

		for _, tc := range []struct {
			name, verb, into string
			by               []string
			says             string
		}{
			{"merged", "prune", "u3", nil, "The prune records them as unresolved in the compaction of version u3 " +
				"(rebalance_check), where verify --deep reports them, or refuses that compaction when it can't mark " +
				"it (#2432)."},
			{"removed", "delete", "", nil, "The delete deletes them with their version (#2432)."},
			{"kept", "prune", "", []string{"u0"}, "The version is kept, and they stay as they are; verify --deep " +
				"still reports them (#2432)."},
			// #2432 re-review, item 3: a delete removes u0's backup, and with
			// --allow-dependents its chunks, which u1's files name.
			{"kept", "delete", "", []string{"u0"}, "The version is kept, but the delete removes u0's compaction " +
				"backup, which their check reads, and with --allow-dependents its chunks, which the version names: " +
				"verify --deep then reports those chunks missing (#2432)."},
			// #2450: balance --execute rebalances the version.
			{"rebalanced", "balance", "", nil, "The balance may move them, recording no origin, and delete chunks a " +
				"check of them reads; verify --deep still reports them (#2432)."},
		} {
			t.Run("accepted, "+tc.name+", "+tc.verb, func(t *testing.T) {
				g := &misbalancedGuard{bucket: "b", prefix: "p", accept: true, unknown: unknown(tc.into, tc.by)}
				assert.NoError(t, g.refusal(tc.verb, why))
				var out, errOut strings.Builder
				g.report(&out, &errOut, tc.verb)
				assert.Contains(t, errOut.String(), "⚠️  --accept-unresolved accepts the 2 file(s) of version u1 whose "+
					"order can't be told: a, b. "+tc.says)
				assert.NotContains(t, errOut.String(), "goes ahead", "nor in a dry run, nor when another check refuses")
			})
		}
	})
	t.Run("a copy", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p", copies: []*guardCheck{{RebalanceCheckResult: &manifest.RebalanceCheckResult{
			UploadID: "u1", Misbalanced: []manifest.MovedFile{moved("a")}}, copied: "its manifest records upload ID u0"}}}
		assert.NoError(t, g.refusal("delete", why))
		var out, errOut strings.Builder
		g.report(&out, &errOut, "delete")
		assert.Empty(t, out.String())
		assert.Contains(t, errOut.String(), "⚠️  Version u1 is a copy (its manifest records upload ID u0), and balance "+
			"--repair refuses a copy, so the delete doesn't refuse it")
		assert.Contains(t, errOut.String(), "   ✗ a MISBALANCED: w a (k/a)\n")
	})
	// #2432 re-review, item 1: a prune of a copy merges such a file and
	// deletes its original in the copy's bucket, so it refuses until
	// --accept-unresolved, which accepts the failing files too.
	t.Run("a copy, held by prune", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p", held: []*guardCheck{{RebalanceCheckResult: &manifest.RebalanceCheckResult{
			UploadID: "u1", Misbalanced: []manifest.MovedFile{moved("a")}, OrderUnknown: []manifest.MovedFile{moved("b", "p/x.tar")}},
			copied: "it is in bucket b2", into: "u3"}}}
		err := g.refusal("prune", why)
		require.Error(t, err)
		msg := err.Error()
		assert.True(t, strings.HasPrefix(msg, "refusing to prune: version u1, a copy (it is in bucket b2), holds 2 "+
			"file(s) that a balance of a release from v0.31.0 to v0.51.1 moved and verify --deep can't clear. "), msg)
		assert.Contains(t, msg, "Restore the archived objects the check needs first: p/x.tar")
		assert.Contains(t, msg, "balance --repair refuses a copy: repair the original and copy it again, or restore "+
			"the files from it; to accept them as they are, run the prune again with --accept-unresolved")
		assert.NotContains(t, msg, "cargoship balance", "a copy isn't repaired")
		var out, errOut strings.Builder
		g.report(&out, &errOut, "prune")
		assert.Contains(t, out.String(), "🔎 Version u1 holds files")
		assert.Contains(t, out.String(), "   It is a copy (it is in bucket b2), which balance --repair refuses to repair")
		assert.Contains(t, out.String(), "   ✗ a MISBALANCED: w a (k/a)\n")
		assert.Empty(t, errOut.String(), "not accepted")

		g.accept = true
		assert.NoError(t, g.refusal("prune", why))
		out.Reset()
		g.report(&out, &errOut, "prune")
		assert.Contains(t, errOut.String(), "⚠️  --accept-unresolved accepts the 2 file(s) of version u1, a copy (it is "+
			"in bucket b2) that balance --repair refuses to repair: a, b. The prune records them as unresolved in the "+
			"compaction of version u3")
	})
}

// TestMisbalancedTarget pins which uploads delete's guard of the files a
// balance before v0.52.0 moved checks, and which it checks as a copy, warning
// only (#2432 review finding 2): exactly those balance --repair refuses, by
// the predicate it uses, copiedUpload. Before, a copy in another bucket, or
// under another upload ID, was refused, and so was its repair, and no flag
// got past both.
func TestMisbalancedTarget(t *testing.T) {
	m := &manifest.Manifest{UploadID: "u1", Bucket: "b", Prefix: "p"}
	for _, tc := range []struct {
		name                string
		src                 manifest.ManifestSource
		interrupted, orphan bool
		bucket, prefix      string
		check               bool
		copied              string
	}{
		{name: "where it says", bucket: "b", prefix: "p", check: true},
		{name: "the prefix spelled with slashes", bucket: "b", prefix: "/p/", check: true},
		{name: "another bucket", bucket: "b2", prefix: "p", check: true,
			copied: "its manifest records s3://b/p but was read from s3://b2/p"},
		{name: "another prefix", bucket: "b", prefix: "q", check: true,
			copied: "its manifest records s3://b/p but was read from s3://b/q"},
		{name: "another upload ID", src: manifest.ManifestSource{RelocatedFrom: "u0"}, bucket: "b", prefix: "p",
			check: true, copied: "its manifest records upload ID u0"},
		{name: "interrupted", interrupted: true, bucket: "b", prefix: "p"},
		{name: "no manifest", orphan: true, bucket: "b", prefix: "p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, copied := misbalancedTarget(m, tc.src, tc.interrupted, tc.orphan, tc.bucket, tc.prefix)
			assert.Equal(t, tc.check, check)
			assert.Equal(t, tc.copied, copied)
			if tc.check {
				err := refuseRelocatedRebalance(m, tc.bucket, tc.prefix, true)
				if tc.copied == "" || tc.src.RelocatedFrom != "" {
					// readBalanceManifest refuses an upload-ID copy before.
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, "refusing to repair u1: "+tc.copied+" (a copied or moved upload)")
				}
			}
		})
	}
}
