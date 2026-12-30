package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// tell3079 begins what a counterpart root's refusal says to tell a
// multipart upload a balance of this upload left there from one that isn't
// (#3079, 1).
const tell3079 = "To tell whether a multipart upload named here is a leftover"

// abortLead3079 begins the commands that abort them, which follow it.
const abortLead3079 = "these commands abort them"

// keep3079 begins what the refusal says of the chunks there that may be
// this upload's leftovers: keep them (#3079 review, round 2, 3).
const keep3079 = "Keep each chunk named here where it is"

// abort3079 is the command the refusal gives that aborts the multipart upload
// id at key in the bucket b.
func abort3079(key, id string) string {
	return "\n  aws s3api abort-multipart-upload --bucket b --key " + key + " --upload-id " + id + "\n"
}

// requireRecipe3079 fails unless msg names each of keys, chunks in a
// counterpart root that may be this upload's leftovers, with the command
// that checks it and no command that removes it, and says to keep them, as
// a balance since #3010 leaves a chunk it vacated there that another upload
// or a dataset's compacted version may still name (#2781); and, for uploads,
// the multipart uploads there of a chunk a balance writes, names each, says
// how to tell it is a leftover, and to leave them all unless each is
// confirmed, and only then gives the command that aborts each, by its exact
// key and upload ID (#3079, 1, and its review, round 2, 3).
func requireRecipe3079(t *testing.T, msg string, keys []string, uploads []s3listtest.Upload) {
	t.Helper()
	assert.NotContains(t, msg, "aws s3 rm", "no command that removes a chunk")
	for _, k := range keys {
		assert.Contains(t, msg, headObject3010(k), "each is named, with the command that checks it")
	}
	if len(keys) > 0 {
		keep := strings.Index(msg, keep3079)
		require.GreaterOrEqual(t, keep, 0, "it says to keep them")
		assert.Contains(t, msg[keep:], "#2781", "as another upload, or a compacted version, may still name one")
	}
	assert.NotContains(t, msg, "\n  ... and ", "every one is named")
	assert.NotContains(t, msg, "names the next")
	if len(uploads) == 0 {
		assert.NotContains(t, msg, "abort-multipart-upload")
		return
	}
	tell := strings.Index(msg, tell3079)
	require.GreaterOrEqual(t, tell, 0, "it says how to tell a multipart upload is a leftover")
	leave := strings.Index(msg, "leave them all")
	assert.Greater(t, leave, tell, "then to leave them all unless each is confirmed")
	abort := strings.Index(msg, abortLead3079)
	require.Greater(t, abort, leave, "and only then how to abort them")
	for _, u := range uploads {
		assert.Contains(t, msg, multipart3010(u.Key, u.UploadID))
		assert.Greater(t, strings.Index(msg, abort3079(u.Key, u.UploadID)), abort, "aborted: %s", u.Key)
	}
	assert.Equal(t, len(uploads), strings.Count(msg, "abort-multipart-upload"), "one abort a leftover, and no other")
}

// requireWhatToDo3079 fails unless msg's What to do says the balance runs
// once its possible leftovers are confirmed and aborted only when they are
// all multipart uploads (unless): with a chunk among them, nothing it says
// gets past the refusal.
func requireWhatToDo3079(t *testing.T, msg string, chunks bool) {
	t.Helper()
	if chunks {
		assert.Contains(t, msg, "What to do: don't balance this upload")
		assert.NotContains(t, msg, "unless")
		return
	}
	assert.Contains(t, msg, "What to do: unless you confirm that each multipart upload said above")
}

// TestCounterpartMark_NamesEveryLeftover pins #3079, 1: a counterpart root
// whose possible leftovers a genuine upload must remove by hand named ten a
// run, and gave no command that removes one, so with thousands it took
// hundreds of runs, each key copied by hand. It names every one. Its review,
// round 2, 3: a chunk there may be one a balance since #3010 vacated and
// kept, which another upload, or a dataset's compacted version, may still
// name (#2781), so it is to be kept, with no command that removes it; only a
// multipart upload of a chunk a balance writes, which an abort leaves no
// object of, gets the command that aborts it, once the refusal has said how
// to tell it is a leftover. Once they are gone the balance runs.
func TestCounterpartMark_NamesEveryLeftover(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	for _, tc := range []struct {
		name    string
		chunks  int
		uploads int
	}{
		{"one chunk", 1, 0},
		{"one multipart upload", 0, 1},
		{"thousands", 3000, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys []string
			for i := range tc.chunks {
				keys = append(keys, fmt.Sprintf("uploads/A/shard-1/chunk-rebalance-%d.tar.zst", i))
			}
			var uploads []s3listtest.Upload
			for i := range tc.uploads {
				uploads = append(uploads, s3listtest.Upload{
					Key: fmt.Sprintf("uploads/A/shard-2/chunk-rebalance-%d.tar.zst", i), UploadID: fmt.Sprintf("mpu-%d", i)})
			}
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(keys...)...), uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			require.Error(t, err)
			msg := err.Error()
			if tc.chunks < 10 {
				t.Log(msg)
			}
			assert.Contains(t, msg, fmt.Sprintf("%d chunk(s) and %d multipart upload(s)", tc.chunks, tc.uploads))
			requireRecipe3079(t, msg, keys, uploads)
			requireKept3010(t, msg, chunk)
			requireWhatToDo3079(t, msg, tc.chunks > 0)

			srv = s3listtest.NewServer(t, stored, nil)
			assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
				"once they are gone, the balance runs")
		})
	}
}

// refuseOutright3079 fails unless err refuses the balance of upload A
// outright, over what no CargoShip run writes in its counterpart root
// uploads/A/, naming named, with no command that removes or aborts
// anything (#3079, 2, and its review, round 2).
func refuseOutright3079(t *testing.T, err error, named string) string {
	t.Helper()
	require.Error(t, err, "refused")
	msg := err.Error()
	assert.Contains(t, msg, "refusing to balance upload A, so nothing was read or written")
	assert.Contains(t, msg, named)
	assert.Contains(t, msg, "Leave all of it where it is")
	assert.Contains(t, msg, "What to do: don't balance this upload")
	assert.NotContains(t, msg, "unless")
	assert.NotContains(t, msg, "leftover")
	requireNoRemoval3010(t, msg)
	return msg
}

// TestCounterpartMark_OnlyWhatARunWritesMayBeALeftover pins the #3079
// review, round 2, 1: any key under a shard- directory was a possible
// leftover, each given the command that removes it, though a balance writes
// only shard-N/chunk-rebalance-M.tar.zst (or .tar) there, and an upload
// shard-N/chunk-M. A key of any other shape, as shard-backup/db.sqlite, a
// file or a nested root's manifest under shard-1/, a dot segment, an empty
// one, or another extension, is no CargoShip run's: it refuses outright,
// with no command. So does a multipart upload at one, and a multipart upload
// of an upload's chunk, shard-N/chunk-M, which no balance writes: another
// upload's still storing there.
func TestCounterpartMark_OnlyWhatARunWritesMayBeALeftover(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const root = "uploads/A/"
	for _, k := range []string{
		root + "shard-backup/db.sqlite",
		root + "shard-1/files/x",
		root + "shard-1/x/uploads/B/manifest.json",
		root + "shard-1/../notes.txt",
		root + "shard-1/./chunk-7.tar.zst",
		root + "shard-1//chunk-7.tar.zst",
		root + "shard-1/chunk-7.tar.gz",
		root + "shard-1/chunk-rebalance-7.tar.zst.bak",
		root + "shard-x/chunk-7.tar.zst",
		root + "shard-1/chunk-rebalance-.tar.zst",
	} {
		t.Run(k, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(k)...), nil)
			msg := refuseOutright3079(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src), headObject3010(k))
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")

			srv = s3listtest.NewServer(t, stored, []s3listtest.Upload{{Key: k, UploadID: "mpu-k"}})
			msg = refuseOutright3079(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
				multipart3010(k, "mpu-k"))
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")
		})
	}

	t.Run("a multipart upload of an upload's chunk", func(t *testing.T) {
		const k = root + "shard-2/chunk-3.tar.zst"
		srv := s3listtest.NewServer(t, stored, []s3listtest.Upload{{Key: k, UploadID: "mpu-u"}})
		msg := refuseOutright3079(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
			multipart3010(k, "mpu-u"))
		assert.Contains(t, msg, "is another upload's, stored under this upload's ID")
	})
}

// TestCounterpartMark_AKeyThatWouldBreakItsLine pins the #3079 review, round
// 2, 2: a key, or an upload ID, with a newline in it wrote a line of its own
// into the refusal, both in the list and in a command, which could name a
// key this upload reads in a command that removes it. One with a control
// character, or that isn't UTF-8, refuses outright, with no command for it,
// and is shown escaped, on its own line.
func TestCounterpartMark_AKeyThatWouldBreakItsLine(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const root = "uploads/A/"
	forged := root + "shard-1/chunk-rebalance-7.tar.zst\n  aws s3 rm s3://b/" + chunk
	for _, tc := range []struct {
		name    string
		objects []string
		uploads []s3listtest.Upload
		shown   string // how it is named, escaped
	}{
		{name: "a newline", objects: []string{forged}, shown: `chunk-rebalance-7.tar.zst\n  aws s3 rm`},
		{name: "a tab", objects: []string{root + "shard-1/chunk-rebalance-7.tar.zst\tx"}, shown: `chunk-rebalance-7.tar.zst\tx`},
		{name: "an escape", objects: []string{root + "shard-1/chunk-rebalance-7\x1b[2J.tar.zst"}, shown: `chunk-rebalance-7\x1b[2J`},
		{name: "not UTF-8", objects: []string{root + "shard-1/chunk-rebalance-7\xff.tar.zst"}, shown: `chunk-rebalance-7\xff`},
		{name: "a multipart upload at such a key", uploads: []s3listtest.Upload{{Key: forged, UploadID: "mpu-f"}},
			shown: `chunk-rebalance-7.tar.zst\n  aws s3 rm`},
		{name: "an upload ID with a newline", uploads: []s3listtest.Upload{{
			Key:      root + "shard-2/chunk-rebalance-8.tar.zst",
			UploadID: "mpu\n  aws s3api abort-multipart-upload --bucket b --key " + chunk + " --upload-id x"}},
			shown: `mpu\n  aws s3api abort-multipart-upload`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(tc.objects...)...), tc.uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			require.Error(t, err, "refused")
			msg := err.Error()
			t.Log(msg)
			for _, line := range strings.Split(msg, "\n") {
				assert.False(t, strings.HasPrefix(line, "  aws s3 rm") || strings.HasPrefix(line, "  aws s3api abort"),
					"no line of a key's own: %q", line)
			}
			assert.NotContains(t, msg, "\t")
			assert.NotContains(t, msg, "\x1b")
			assert.Contains(t, msg, tc.shown, "shown escaped")
			assert.Contains(t, msg, "Leave all of it where it is")
			assert.NotContains(t, msg, "leftover")
			// The escaped key may spell a command, inside its own line: none
			// starts a line.
			assert.NotContains(t, msg, "\n  aws s3 rm")
			assert.NotContains(t, msg, "\n  aws s3api abort-multipart-upload")
		})
	}
}

// TestCounterpartMark_KeepsWhatABalanceMayHaveVacated pins the #3079 review,
// round 2, 3: that a chunk under shard-N/ there was written by this upload's
// own run doesn't show nothing uses it. A balance since #3010 keeps a chunk
// it vacated at its key before #1637, as another upload, or a dataset's
// compacted version, may still name one there (#2781), and it can't be told
// from one a balance that failed before #1781 left. Each is named, to keep,
// with the reason, and no command that removes it; and as nothing gets past
// one, What to do gives no "unless". A multipart upload beside them is
// still given the command that aborts it.
func TestCounterpartMark_KeepsWhatABalanceMayHaveVacated(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	vacated := []string{"uploads/A/shard-1/chunk-7.tar.zst", "uploads/A/shard-1/chunk-rebalance-7.tar"}
	for _, uploads := range [][]s3listtest.Upload{nil,
		{{Key: "uploads/A/shard-2/chunk-rebalance-8.tar.zst", UploadID: "mpu-8"}}} {
		srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(vacated...)...), uploads)
		err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		requireRecipe3079(t, msg, vacated, uploads)
		requireWhatToDo3079(t, msg, true)
	}
}

// TestRefuseBalanceForeign_AKeyNoRunWritesInACounterpartRoot pins #3079, 2:
// an object, or a multipart upload, in the bucket root's uploads/A/, where a
// balance reads a chunk of uploads/uploads/A/ at its key before #1637, at a
// key no CargoShip run writes in an upload's root (outside shard-N/, files/
// and its manifests) refused nothing, so a balance went on beside what
// something else keeps there. It refuses outright, as for another upload's,
// erring safe: no CargoShip run wrote it, so it isn't this upload's leftover,
// and the refusal gives no command that removes it. So does one at such a
// key that the manifest reads a chunk at, which no CargoShip manifest does:
// it isn't named to keep.
func TestRefuseBalanceForeign_AKeyNoRunWritesInACounterpartRoot(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const orphan = "uploads/A/shard-1/chunk-rebalance-7.tar.zst"
	for _, tc := range []struct {
		name    string
		objects []string
		uploads []s3listtest.Upload
		named   []string
	}{
		{name: "an object", objects: []string{"uploads/A/notes.txt"}, named: []string{headObject3010("uploads/A/notes.txt")}},
		{name: "an object under a subtree", objects: []string{"uploads/A/x/shard-0/chunk-0.tar.zst"},
			named: []string{headObject3010("uploads/A/x/shard-0/chunk-0.tar.zst")}},
		{name: "a folder marker", objects: []string{"uploads/A/"}, named: []string{headObject3010("uploads/A/")}},
		{name: "a multipart upload", uploads: []s3listtest.Upload{{Key: "uploads/A/tmp.bin", UploadID: "mpu-t"}},
			named: []string{multipart3010("uploads/A/tmp.bin", "mpu-t")}},
		{name: "a multipart upload under a subtree",
			uploads: []s3listtest.Upload{{Key: "uploads/A/x/shard-0/chunk-0.tar.zst", UploadID: "mpu-x"}},
			named:   []string{multipart3010("uploads/A/x/shard-0/chunk-0.tar.zst", "mpu-x")}},
		{name: "beside a possible leftover", objects: []string{"uploads/A/notes.txt", orphan},
			named: []string{headObject3010("uploads/A/notes.txt"), headObject3010(orphan)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(tc.objects...)...), tc.uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			require.Error(t, err, "refused")
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, "refusing to balance upload A, so nothing was read or written")
			at := 0
			for _, n := range tc.named {
				i := strings.Index(msg, n)
				require.GreaterOrEqual(t, i, 0, "named, with the command that checks it: %q", n)
				assert.Greater(t, i, at, "in order, what refuses it first: %q", n)
				at = i
			}
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")
			assert.Contains(t, msg, "Leave all of it where it is")
			assert.NotContains(t, msg, "leftover")
			assert.NotContains(t, msg, "unless")
			assert.Contains(t, msg, "What to do: don't balance this upload")
			requireNoRemoval3010(t, msg)
			requireKept3010(t, msg, chunk)
		})
	}

	// Only a key shaped as a chunk's relative key has a key before #1637
	// (manifest.ObjectKeys), so a balance reads none of these at such a key;
	// the mark is told it does, as TestCounterpartMark_ListsShareNoKey tells
	// it of a file and a manifest.
	t.Run("one the manifest reads a chunk at", func(t *testing.T) {
		const root = "uploads/A/"
		for _, odd := range []string{root + "notes.txt", root + "x/shard-0/chunk-0.tar.zst"} {
			for _, upload := range []bool{false, true} {
				objects, uploads := []string{odd}, []s3listtest.Upload(nil)
				if upload {
					objects, uploads = nil, []s3listtest.Upload{{Key: odd, UploadID: "mpu-r"}}
				}
				srv := s3listtest.NewServer(t, s3listtest.Keys(objects...), uploads)
				r := newChunkReadCheck(srv.Client(), "b", "uploads", m, src)
				r.readable[odd] = true
				require.NoError(t, r.list(ctx, []string{root}))
				require.NoError(t, r.mark(ctx, []string{root}))
				c := r.marks[root]
				require.NotNil(t, c, "refused: %s, a multipart upload %v", odd, upload)
				assert.True(t, c.another(), "outright: %s, a multipart upload %v", odd, upload)
				assert.NotContains(t, c.reads, odd, "not named to keep")
			}
		}
	})
}

// TestCounterpartMark_APaddedNumberIsNoRunsKey pins the #3079 review, round
// 3, 1: parseBalanceChunkName takes any run of digits, so
// shard-01/chunk-rebalance-0007.tar.zst was a balance's chunk, and a
// multipart upload there was given the command that aborts it. No release
// writes N or M padded (archiver, RebalanceShards: %d), so a key that
// doesn't spell them as %d does is no run's: it refuses outright, with no
// command that removes or aborts anything. One spelled as a run spells it
// still may be a leftover.
func TestCounterpartMark_APaddedNumberIsNoRunsKey(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const root = "uploads/A/"
	for _, k := range []string{
		root + "shard-01/chunk-rebalance-0007.tar.zst",
		root + "shard-1/chunk-rebalance-07.tar",
		root + "shard-00/chunk-rebalance-1.tar.zst",
		root + "shard-1/chunk-rebalance-00.tar.zst",
		root + "shard-01/chunk-7.tar.zst",
		root + "shard-1/chunk-007.tar.zst",
	} {
		t.Run(k, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(k)...), nil)
			msg := refuseOutright3079(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src), headObject3010(k))
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")

			srv = s3listtest.NewServer(t, stored, []s3listtest.Upload{{Key: k, UploadID: "mpu-k"}})
			msg = refuseOutright3079(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
				multipart3010(k, "mpu-k"))
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")
		})
	}

	t.Run("as a run spells it", func(t *testing.T) {
		uploads := []s3listtest.Upload{{Key: root + "shard-10/chunk-rebalance-70.tar.zst", UploadID: "mpu-k"}}
		srv := s3listtest.NewServer(t, stored, uploads)
		err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
		require.Error(t, err)
		requireRecipe3079(t, err.Error(), nil, uploads)
	})
}

// escaped3079 is what the refusal says of a key it shows escaped: why no
// command names it.
const escaped3079 = "shown escaped: it holds a character a terminal acts on, or bytes that aren't UTF-8, so no " +
	"command here can name it"

// forged3079 is a key a manifest may name, with a newline in it, whose
// second line spells a command that names uploads/uploads/A/'s own chunk.
const forged3079 = "uploads/A/shard-0/chunk-1.tar.zst\n  aws s3api head-object --bucket b --key " +
	"uploads/uploads/A/shard-0/chunk-0.tar.zst"

// requireNoCommandFor3079 fails unless msg names key, which can't be shown on
// one line as it is, escaped, with why no command names it, and gives no
// command built from it: one built from it, then escaped, names another key
// (the #3079 review, round 3, 2 and 3).
func requireNoCommandFor3079(t *testing.T, msg, key string) {
	t.Helper()
	assert.Contains(t, msg, termsafe.Line(key), "shown escaped")
	assert.Contains(t, msg, escaped3079, "with why no command names it")
	for _, q := range []string{shellarg.Quote(key), shellarg.Quote("s3://b/" + key),
		shellarg.Quote(strings.TrimSuffix("s3://b/"+key, "/"))} {
		assert.NotContains(t, msg, termsafe.Line(q), "no command built from it, then escaped")
		assert.NotContains(t, msg, q, "nor as it is")
	}
	for _, line := range strings.Split(msg, "\n") {
		assert.False(t, strings.HasPrefix(line, "  aws ") && strings.Contains(line, termsafe.Line(key)),
			"no command line names it: %q", line)
	}
	assert.NotContains(t, msg, "\n  aws s3api head-object --bucket b --key uploads/uploads/A/", "no line of its own")
	assert.NotContains(t, msg, "\x1b")
}

// TestBalanceRefusal_AManifestKeyThatWouldBreakItsLine pins the #3079 review,
// round 3, 2: a command was built from a key a manifest names, quoted, and
// then escaped (termsafe.Line), so a key with a newline in it was given a
// command that named another key, with a literal \n in it: the late check's
// head-object, both commands for the manifest, and the checks of a vacated
// chunk left in place. Each such key is shown escaped, with no command.
func TestBalanceRefusal_AManifestKeyThatWouldBreakItsLine(t *testing.T) {
	own := []string{"uploads/uploads/A/"}
	const manifestKey = "uploads/uploads/A/manifest.json.gz"
	for _, tc := range []struct {
		name string
		key  string
		out  func() string
	}{
		{"the late check's chunk", forged3079, func() string {
			return balanceForeignRefusal("b", "A", own[0], manifestKey, []balanceForeignKey{{key: forged3079}}, true).Error()
		}},
		{"the manifest", manifestKey + "\n  x", func() string {
			return balanceForeignRefusal("b", "A", own[0], manifestKey+"\n  x",
				[]balanceForeignKey{{key: "uploads/B/shard-0/chunk-0.tar.zst"}}, false).Error()
		}},
		{"a vacated chunk left unlooked", forged3079, func() string {
			var w bytes.Buffer
			printKeptUnlooked(&w, "b", own, []string{forged3079}, errors.New("AccessDenied"))
			return w.String()
		}},
		{"a vacated chunk left outside", forged3079, func() string {
			var w bytes.Buffer
			printKeptOutside(&w, "b", own, []string{forged3079})
			return w.String()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.out()
			t.Log(msg)
			requireNoCommandFor3079(t, msg, tc.key)
		})
	}

	t.Run("a command for one that shows as it is", func(t *testing.T) {
		var w bytes.Buffer
		const k = "uploads/A/shard-0/chunk-2.tar.zst"
		printKeptOutside(&w, "b", own, []string{forged3079, k})
		assert.Contains(t, w.String(), "aws s3api head-object --bucket b --key "+k+" shows when it was written",
			"the command is given for one that shows as it is")
	})
}

// TestBalanceRefusal_ANestedRootThatWouldBreakItsLine pins the #3079 review,
// round 3, 3: an upload root a listing gave, with an escape in it, was
// printed as it is, in the list of nested roots and what each holds, in the
// checks of each root, and in what to allow s3:ListBucket on, and a command
// was built from it. Each is shown escaped, with no command.
func TestBalanceRefusal_ANestedRootThatWouldBreakItsLine(t *testing.T) {
	own := []string{"uploads/uploads/A/"}
	const nested = "uploads/uploads/A/uploads/B\x1b[2J/"
	const outer = "uploads/B\x1b[2J/"
	for _, tc := range []struct {
		name, root string
		out        func() string
	}{
		{"a nested root a vacated chunk is in", nested, func() string {
			var w bytes.Buffer
			touched := nestedTouched{roots: []nestedTouch{{root: nested,
				nestedRoot: nestedRoot{objects: []string{nested + "manifest.json.gz"}}}}, keys: 1}
			printKeptNested(&w, "b", []string{nested + "shard-0/chunk-0.tar.zst"}, touched)
			return w.String()
		}},
		{"the root of a vacated chunk left outside", outer, func() string {
			var w bytes.Buffer
			printKeptOutside(&w, "b", own, []string{outer + "shard-0/chunk-0.tar.zst"})
			return w.String()
		}},
		{"a root the refusal names", outer, func() string {
			return balanceForeignRefusal("b", "A", own[0], own[0]+"manifest.json.gz",
				[]balanceForeignKey{{key: outer + "shard-0/chunk-0.tar.zst"}}, false).Error()
		}},
		{"a root to allow s3:ListBucket on", outer, func() string {
			return balanceUnlisted("b", "A", []string{own[0], outer}, false, false, errors.New("AccessDenied")).Error()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.out()
			t.Log(msg)
			assert.NotContains(t, msg, "\x1b", "no escape as it is")
			assert.Contains(t, msg, termsafe.Line(tc.root), "shown escaped")
			for _, line := range strings.Split(msg, "\n") {
				if strings.Contains(line, termsafe.Line(tc.root)) {
					assert.False(t, strings.HasPrefix(line, "  aws ") || strings.HasPrefix(line, "  cargoship "),
						"no command names it: %q", line)
				}
			}
		})
	}
}

// TestNestedTouched_APipedPlanIsData pins the #3079 review, round 4: list
// escaped every root, so delete's and dataset prune's plan of what
// --allow-nested-uploads takes, which they write to stdout, escaped a tab or
// a newline piped too, where stdout is data (#2879). Each root is written as
// termsafe.LineFor writes it to the writer: as it is, piped, and escaped, on
// one line, to a terminal. So is the list of what was taken (printDeleted),
// which wrote each root raw.
func TestNestedTouched_APipedPlanIsData(t *testing.T) {
	const root = "p/uploads/A/uploads/B\t\n   - s3://b/p/uploads/A/uploads/C/"
	touched := nestedTouched{roots: []nestedTouch{{root: root,
		nestedRoot: nestedRoot{objects: []string{root + "manifest.json.gz"}}}}, keys: 1}
	for _, tc := range []struct {
		name  string
		print func(w io.Writer)
	}{
		{"the plan", func(w io.Writer) { touched.printTaken(w, "b", "   ") }},
		{"what was taken", func(w io.Writer) { touched.printDeleted(w, "b", "   ") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var piped bytes.Buffer
			tc.print(&piped)
			assert.Contains(t, piped.String(), "s3://b/"+root, "piped, the root is written as it is")

			var shown bytes.Buffer
			term := termsafe.Writer(&shown)
			tc.print(term)
			require.NoError(t, termsafe.Flush(term))
			assert.Contains(t, shown.String(), "s3://b/"+termsafe.Line(root), "to a terminal, escaped")
			assert.NotContains(t, shown.String(), "\t")
			assert.NotContains(t, shown.String(), "\n   - s3://b/p/uploads/A/uploads/C/", "no line of its own")
		})
	}
}

// TestNestedTouched_ARefusalHintNamesNoUnsafeKey pins the #3079 review, round
// 4, 1: the hints of a refusal over a nested root, that a file there may be
// the command's own, named the file, and gave the head-object that checks
// it, built from its key as it is, so a key with a newline wrote a line of
// its own, which could be a command naming another key. One that can't be
// shown on one line as it is is shown escaped, with why no command names it,
// and no command.
func TestNestedTouched_ARefusalHintNamesNoUnsafeKey(t *testing.T) {
	const root = "p/uploads/A/uploads/B/"
	const file = root + "files/x\n  aws s3api head-object --bucket b --key p/uploads/A/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name  string
		r     nestedRoot
		named func(string) bool
	}{
		{"a file no manifest names", nestedRoot{unnamed: file}, nil},
		{"a file its manifest names", nestedRoot{namedFile: file}, func(string) bool { return false }},
		{"an object its manifest names", nestedRoot{objects: []string{file}}, func(k string) bool { return k == file }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			touched := nestedTouched{roots: []nestedTouch{{root: root, nestedRoot: tc.r}}, keys: 1}
			err := touched.refusal("b", "refusing to delete upload A", "upload A's", tc.named)
			require.Error(t, err)
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, "s3://b/"+termsafe.Line(file), "shown escaped")
			assert.Contains(t, msg, escaped3079, "with why no command names it")
			assert.NotContains(t, msg, "\n  aws s3api head-object --bucket b --key p/uploads/A/shard-0/", "no line of its own")
			assert.NotContains(t, msg, shellarg.Quote(file), "no command built from it")
			assert.NotContains(t, msg, termsafe.Line(shellarg.Quote(file)), "nor from it escaped")
		})
	}
}

// TestBalanceRefusal_ARelocatedPrefixThatWouldBreakItsLine pins the #3079
// review, round 4, 3: the refusal of a balance of a copied or moved upload
// named the bucket and prefix its manifest records, as they are, so a
// manifest's prefix with a newline wrote a line of its own. Both are shown
// escaped, on one line.
func TestBalanceRefusal_ARelocatedPrefixThatWouldBreakItsLine(t *testing.T) {
	const forged = "q\n  aws s3 rm --recursive s3://b/p/uploads/A/"
	for _, m := range []*manifest.Manifest{
		{UploadID: "A", Prefix: forged, Bucket: "b"},
		{UploadID: "A", Prefix: "p", Bucket: "c\n  aws s3 rm --recursive s3://b/p/uploads/A/"},
	} {
		err := refuseRelocatedRebalance(m, "b", "p", false)
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		assert.NotContains(t, msg, "\n", "on one line")
		assert.Contains(t, msg, "would modify the upload at s3://"+termsafe.Line(recordedBucketOf(m, "b"))+"/"+
			termsafe.Line(m.Prefix))
	}
}

// TestBalance_AChunkDeleteWarningThatWouldBreakItsLine pins the #3079
// review, round 4, 4: a vacated chunk whose delete failed was warned of with
// its key as it is, so a key with a newline wrote a line of its own, as
// another warning. It is shown escaped, on the warning's one line.
func TestBalance_AChunkDeleteWarningThatWouldBreakItsLine(t *testing.T) {
	const key = "p/uploads/A/shard-0/chunk-1.tar.zst\nWarning: left s3://b/p/uploads/A/shard-0/chunk-0.tar.zst"
	var w bytes.Buffer
	failed := warnChunkDeletes(&w, []error{&pipeline.ChunkDeleteError{Key: key, Err: errors.New("AccessDenied")}})
	assert.Equal(t, map[string]bool{key: true}, failed, "the chunk it left, by its key")
	t.Log(w.String())
	assert.Equal(t, 1, strings.Count(w.String(), "\n"), "one line")
	assert.Contains(t, w.String(), termsafe.Line(key), "shown escaped")
	assert.Contains(t, w.String(), "AccessDenied (left in place; nothing references it)")
}
