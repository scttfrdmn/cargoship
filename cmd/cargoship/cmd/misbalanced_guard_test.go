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
// names each version that fails, the files it counts and both remedies of
// each; and, for files whose order can't be told, a warning that the
// command goes ahead, with no refusal.
func TestMisbalancedGuard(t *testing.T) {
	const why = "Pruning can delete the chunk that holds its own bytes"
	moved := func(p string) manifest.MovedFile { return manifest.MovedFile{Path: p, Key: "k/" + p, Why: "w " + p} }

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
		g := &misbalancedGuard{bucket: "b", prefix: "p", failed: []*manifest.RebalanceCheckResult{
			{UploadID: "u1", Misbalanced: []manifest.MovedFile{moved("a")}, Unresolved: []manifest.MovedFile{moved("b")}},
			{UploadID: "u2", Unresolved: []manifest.MovedFile{moved("c")}},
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
		assert.True(t, strings.HasSuffix(msg, "Then run delete again"), msg)

		var out, errOut strings.Builder
		g.report(&out, &errOut, "delete")
		assert.Contains(t, out.String(), "🔎 Version u1 holds files")
		assert.Contains(t, out.String(), "   ✗ a MISBALANCED: w a (k/a)\n")
		assert.Contains(t, out.String(), "   ✗ b UNRESOLVED: w b (k/b)\n")
		assert.Contains(t, out.String(), "🔎 Version u2 holds files")
		assert.Empty(t, errOut.String())
	})
	t.Run("order unknown only", func(t *testing.T) {
		g := &misbalancedGuard{bucket: "b", prefix: "p", unknown: []*manifest.RebalanceCheckResult{
			{UploadID: "u1", OrderUnknown: []manifest.MovedFile{moved("a"), moved("b")}},
		}}
		assert.NoError(t, g.refusal("prune", why))
		var out, errOut strings.Builder
		g.report(&out, &errOut, "prune")
		assert.Empty(t, out.String())
		assert.Contains(t, errOut.String(), "⚠️  order unknown: version u1 holds 2 file(s) ")
		assert.Contains(t, errOut.String(), ": a, b. The prune goes ahead (#1940).")
		assert.Contains(t, errOut.String(), "`cargoship balance "+uploadURL("b", "p", "u1")+
			" --repair --execute --accept-unresolved`")
	})
}
