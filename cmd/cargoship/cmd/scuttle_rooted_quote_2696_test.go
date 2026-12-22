package cmd

import (
	"context"
	"maps"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// escRoot2696 is a rooted root whose upload ID segment holds an ESC
// sequence: anyone who may store objects under the prefix can name one so.
const escRoot2696 = "/p/uploads/V\x1b[2J/"

// TestRootedCheck_QuotesEachURL pins the #2696 review's quoting nit. The way
// on from a rooted root that holds another upload's manifest named the root
// and each manifest by URL raw, so a key that holds a control sequence
// reached the terminal as one. Each is quoted now, as the upload IDs were.
func TestRootedCheck_QuotesEachURL(t *testing.T) {
	got := rootedCheck{bucket: "b", root: escRoot2696, others: []rootedOther{
		{key: escRoot2696 + manifest.ManifestFileName, upload: "A"},
		{key: escRoot2696 + manifest.ManifestFileNameGZ, upload: "../x", invalid: true},
	}}.text()
	assert.NotContains(t, got, "\x1b")
	for _, s := range []string{
		`Check whose the objects held under "s3://b//p/uploads/V\x1b[2J/" are`,
		`"s3://b//p/uploads/V\x1b[2J/manifest.json.gz" records the upload ID "../x", which isn't valid`,
		`If "s3://b//p/uploads/V\x1b[2J/manifest.json", of upload "A", isn't a genuine upload's manifest`,
		`move that upload's copy out of "s3://b//p/uploads/V\x1b[2J/" first`,
	} {
		assert.Contains(t, got, s)
	}
}

// TestRootedRootUnclaimed_QuotesEachURL pins the same for why a rooted root
// is held: the manifests of other uploads there, and a listing of it that
// failed.
func TestRootedRootUnclaimed_QuotesEachURL(t *testing.T) {
	other := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p", SourcePath: "/src"}
	data, err := other.ToJSON()
	require.NoError(t, err)
	mkey, held := escRoot2696+manifest.ManifestFileName, escRoot2696+"a.txt"

	t.Run("another upload's manifest there", func(t *testing.T) {
		f := &fakeBuckets{bodies: map[string]map[string][]byte{"b": {mkey: data}}}
		c := rootedRootUnclaimed(context.Background(), f, "b", escRoot2696, []string{held, mkey},
			map[string]rootedListed{held: {size: 1}, mkey: {size: int64(len(data))}}, false, nil)
		assert.NotContains(t, c.why, "\x1b")
		assert.Contains(t, c.why, `("s3://b//p/uploads/V\x1b[2J/manifest.json", of upload "A")`)
	})
	t.Run("a listing of it that failed", func(t *testing.T) {
		f := &fakeBuckets{deniedPrefixes: map[string]bool{"b/" + escRoot2696: true}}
		c := rootedRootUnclaimed(context.Background(), f, "b", escRoot2696, []string{held}, nil, true, nil)
		assert.NotContains(t, c.why, "\x1b")
		assert.Contains(t, c.why, `the listing of "s3://b//p/uploads/V\x1b[2J/" failed`)
	})
}

// TestRefuseRootedSweep_NothingActsOnTheTerminal pins the #2774 review's
// second finding. An upload ID is anyone's to write who may store objects
// under the prefix, and the refusal of a scuttle named the rooted root it
// keys raw, in what the root holds and in the command to run first: one
// that held a terminal escape reached the terminal as one. Each URL is
// quoted now, a command whose argument holds one isn't printed, and
// nothing else in the refusal holds one.
func TestRefuseRootedSweep_NothingActsOnTheTerminal(t *testing.T) {
	const id = "E\x1b[2J"
	root := "/p/uploads/" + id + "/"
	manifestOf := func(prefix string) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	for _, tc := range []struct {
		name, records string
		stored        []string
		want          []string
	}{
		{name: "a manifest that records p, and a chunk under the rooted root", records: "p",
			stored: []string{root + "shard-0/chunk-0.tar.zst"},
			want: []string{`objects are under "s3://b//p/uploads/E\x1b[2J/"`,
				`no command is printed for "/p/uploads/E\x1b[2J/", which holds a character a terminal acts on`}},
		{name: "a manifest that records p, and an object of no chunk's shape under the rooted root", records: "p",
			stored: []string{root + "other.bin"},
			want: []string{`Find out whose each object under "s3://b//p/uploads/E\x1b[2J/" is`,
				`"s3://b//p/uploads/E\x1b[2J/other.bin", which is neither a chunk nor under files/`}},
		{name: "a manifest that records /p", records: "/p", stored: []string{root + "shard-0/chunk-0.tar.zst"},
			want: []string{`upload E\x1b[2J, whose manifest records the prefix "/p"`,
				`no command is printed for "s3://b/p/uploads/E\x1b[2J", which holds a character a terminal acts on`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			key := "p/uploads/" + id + "/" + manifest.ManifestFileName
			body := manifestOf(tc.records)
			f := &fakeBuckets{pageSize: 100, deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": {key: body}}}
			f.put("b", key, int64(len(body)), s3types.ObjectStorageClassStandard, cleanedAt)
			for _, k := range tc.stored {
				f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			before, err := listObjectsUnder(ctx, f, "b", []string{"p/"})
			require.NoError(t, err)
			err = refuseRootedSweep(ctx, f, fakeSweepManifestsDenying(f, nil, nil), "b", "p/", maps.Keys(before))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "\x1b")
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}

// TestTerminalSafe escapes what doesn't print, and leaves the rest.
func TestTerminalSafe(t *testing.T) {
	for in, want := range map[string]string{
		"s3://b/p/uploads/V/a b.txt": "s3://b/p/uploads/V/a b.txt",
		"café/日本":                    "café/日本",
		"V\x1b[2J":                   `V\x1b[2J`,
		"a\nb\tc":                    `a\nb\tc`,
		"\u202eevil":                 `\u202eevil`,
		"x\x9by":                     `x\x9by`,
	} {
		assert.Equal(t, want, terminalSafe(in), "%q", in)
	}
}
