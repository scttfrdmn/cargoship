//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// stripETag3184 is a transport that drops the ETag from the emulator's
// answer to each request of a manifest, manifest.json.gz, that strip is true
// of, as a store or proxy that doesn't give one would.
func stripETag3184(strip func(*http.Request) bool) *hookTransport {
	return &hookTransport{after: func(r *http.Request, resp *http.Response) {
		if strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) && strip(r) {
			resp.Header.Del("ETag")
		}
	}}
}

// reads3184 strips the ETag from each GET and HEAD of a manifest.
func reads3184(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// balanceDryVia is balanceVia, with dryRun.
func (e *uploadEmulator) balanceDryVia(t *testing.T, prefix, id string, rt http.RoundTripper, dryRun bool) (string, error) {
	t.Helper()
	ctx := context.Background()
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: rt} })
	m, src, err := readBalanceManifest(ctx, client, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Empty(t, src.ETag, "the read got no ETag")
	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, src, client, e.kms, e.bucket, prefix, id, dryRun, nil, nil)
	return out.String(), err
}

// TestBalance_ThatMovesNothingIsntRefusedForAReadWithNoETag pins the #3184
// review, round 1, A: a balance is refused for a read that got no ETag
// (#3150) only when it would store a manifest, so one of a balanced upload,
// which moves nothing and stores nothing, isn't. It was refused, exit 1,
// --execute before it planned and a dry run after, where it exited 0,
// "Nothing moved", as balance --repair does of a repair that changes
// nothing.
func TestBalance_ThatMovesNothingIsntRefusedForAReadWithNoETag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-etag-balanced-3184"
	_, ids, _ := compactionRaceChain(t, e, prefix, 2)
	id := ids[len(ids)-1]
	balanceSettings(t)
	balanceThreshold = 10 // the version is balanced at this threshold
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)

	out, err := e.balanceDryVia(t, prefix, id, stripETag3184(reads3184), true)
	require.NoError(t, err, "the dry run: %s", out)
	assert.Contains(t, out, "No rebalancing needed - shards are already balanced")
	assert.NotContains(t, out, noETag3150)

	out, err = e.balanceDryVia(t, prefix, id, stripETag3184(reads3184), false)
	require.NoError(t, err, "--execute: %s", out)
	assert.Contains(t, out, "✅ Nothing moved, so the manifest is left as it is\n")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing under the prefix changes")
}

// TestBalance_AWriteWhoseResponseGaveNoETagStopsBeforeTheLegacyDelete pins
// the #3184 review, round 1, B. A balance of a version a release before
// v0.44.0 stored at "<prefix>//uploads/" stores its manifest at the
// normalized key, then removes the legacy copy, and stores its manifest
// again, on condition that it is still its own (#1858 review round 7), should
// the removal take it too, as on a store that folds the two keys' bodies.
// With no ETag in the response to its write, that restore was refused, after
// the delete, and the version had no manifest. Now nothing after the write
// runs: the legacy copy, and the chunks the balance vacated, which it names,
// are kept, and the error says so.
func TestBalance_AWriteWhoseResponseGaveNoETagStopsBeforeTheLegacyDelete(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "no-etag-put-legacy-3184"
	_, ids, _ := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	before := e.keys(t, prefix)
	require.Contains(t, before, legacy)

	puts := stripETag3184(func(r *http.Request) bool { return r.Method == http.MethodPut })
	fold := &bodyFoldingStore{next: puts}
	out, err := e.balanceVia(prefix, kept, fold)
	require.Error(t, err, out)
	assert.False(t, fold.folded.Load(), "nothing was deleted that took the manifest's body")
	assert.Contains(t, err.Error(), "rebalanced, but its pre-#1012 copy is kept, and the chunks this run vacated are "+
		"left in place")
	assert.Contains(t, err.Error(), "the store gave no ETag for it, in the response to its write")
	assert.Contains(t, err.Error(), "nothing after its write ran")
	after := e.keys(t, prefix)
	assert.Contains(t, after, legacy, "the legacy copy is kept")
	for _, k := range before {
		assert.Contains(t, after, k, "nothing is deleted")
	}
	_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, kept)
	assert.NoError(t, err, "the version has its manifest")
}

// undoFixture3184 is a compaction of u-tgt, which builds on u-anc, whose
// manifest changed since prune read it, so the compaction is undone
// (undoIfAncestorChanged): what it needs, and the compaction's write.
type undoFixture3184 struct {
	ancestor, compacted *manifest.Manifest
	original            []byte
	reads               map[string]manifest.ManifestSource
	sent                manifest.SentObject
	bakKey              string
}

func newUndoFixture3184(t *testing.T, e *uploadEmulator, prefix string) *undoFixture3184 {
	t.Helper()
	ctx := context.Background()
	fx := &undoFixture3184{ancestor: &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc",
		Bucket: e.bucket, Prefix: prefix}}
	require.NoError(t, fx.ancestor.UploadToS3(ctx, e.s3, true))
	target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket, Prefix: prefix,
		PreviousManifestID: "u-anc"}
	var err error
	fx.original, err = target.ToJSON()
	require.NoError(t, err)
	compacted := *target
	compacted.PreviousManifestID = ""
	fx.compacted = &compacted
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&fx.sent)))
	require.NotEmpty(t, fx.sent.ETag)
	// The ancestor as read has another ETag: its manifest changed since.
	fx.reads = map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
		Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
	fx.bakKey = fx.sent.Key + preCompactBackupSuffix
	return fx
}

// undo runs undoIfAncestorChanged of fx through client.
func (fx *undoFixture3184) undo(t *testing.T, e *uploadEmulator, client *s3.Client, prefix string) error {
	t.Helper()
	var warn strings.Builder
	return undoIfAncestorChanged(context.Background(), &warn, client, e.bucket, prefix, fx.bakKey, "u-tgt", "run-3184",
		[]*manifest.Manifest{fx.ancestor}, fx.reads, &fx.sent, fx.original, fx.compacted, nil, manifest.StoredSSE{},
		manifest.StoredSSE{})
}

// TestUndoIfAncestorChanged_ARecoveryWriteTheStoreGaveNoETagFor pins the
// #3184 review, round 1, B. The undo of a compaction, once a version it
// merges changed, is on condition that the compaction is still the manifest
// there, by the ETag a read of it back gave: a store that gives none on a
// GET refused the undo, after the compaction, which may name chunks the
// other command deleted. The read-back is of the compaction's bytes, so the
// undo is on condition of the ETag the compaction's write gave, which the
// run holds. When it holds none, the refusal says the compaction stands,
// that it may name chunks that are gone, where the backup is, and the
// command that puts it back.
func TestUndoIfAncestorChanged_ARecoveryWriteTheStoreGaveNoETagFor(t *testing.T) {
	ctx := context.Background()
	gets := func(r *http.Request) bool { return r.Method == http.MethodGet }

	t.Run("the write gave one", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "undo-no-etag-get-3184"
		fx := newUndoFixture3184(t, e, prefix)
		client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: stripETag3184(gets)} })
		err := fx.undo(t, e, client, prefix)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "so the compaction is undone", "%v", err)
		got, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, "u-tgt")
		require.NoError(t, err)
		assert.Equal(t, "u-anc", got.PreviousManifestID, "the version builds on its ancestor again")
	})

	t.Run("neither gave one", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "undo-no-etag-3184"
		fx := newUndoFixture3184(t, e, prefix)
		fx.sent.ETag = "" // as the response to the compaction's write gave none
		client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: stripETag3184(gets)} })
		err := fx.undo(t, e, client, prefix)
		require.Error(t, err)
		key := manifest.UploadKey(prefix, "u-tgt", manifest.ManifestFileNameGZ)
		for _, want := range []string{
			"the compaction stands at s3://" + e.bucket + "/" + key,
			"it may name chunks that are gone",
			"The version's manifest from before the compaction is kept at s3://" + e.bucket + "/" + fx.bakKey,
			"put the backup back: `aws s3api copy-object --bucket " + shellArg(e.bucket) + " --key " + shellArg(key) +
				" --copy-source " + shellArg(e.bucket+"/"+fx.bakKey),
		} {
			assert.Contains(t, err.Error(), want)
		}
		assert.ErrorIs(t, err, manifest.ErrConditionNotApplicable)
		got, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, "u-tgt")
		require.NoError(t, err)
		assert.Empty(t, got.PreviousManifestID, "the compaction stands")
		_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
	})
}

// TestKeptChainsRefusal_AKeptVersionListedWithNoETag pins the #3184 review,
// round 1: before a prune deletes anything, a kept self-contained version's
// manifest is checked to be still the object listed, as an undo of its
// compaction since makes it build on a version the prune removes. A listing
// that gave no ETag for it was skipped, and the prune deleted. Nothing to
// compare is no answer: the prune refuses, and deletes nothing.
func TestKeptChainsRefusal_AKeptVersionListedWithNoETag(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "kept-no-etag-3184"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-kept", Bucket: e.bucket, Prefix: prefix}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	key := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
	plan := &manifest.PrunePlan{Keep: []*manifest.Manifest{m}}
	for _, etag := range []string{"", "listed"} {
		src := manifest.ManifestSource{Bucket: e.bucket, Key: key, ETag: etag}
		if etag != "" {
			head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err)
			src.ETag = aws.ToString(head.ETag)
		}
		err := keptChainsRefusal(ctx, e.s3, e.bucket, prefix, plan, []*manifest.Manifest{m},
			map[string]manifest.ManifestSource{m.UploadID: src}, nil)
		if etag != "" {
			assert.NoError(t, err, "a manifest that is still the one listed")
			continue
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to delete anything: the store gave no ETag for the manifest of "+
			"version u-kept, which this prune keeps, s3://"+e.bucket+"/"+key+", when prune listed it")
		assert.ErrorIs(t, err, manifest.ErrConditionNotApplicable)
	}
}
