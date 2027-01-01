//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deniedGets answers each GET of upload id's manifest with 403.
type deniedGets struct{ id string }

func (d deniedGets) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/uploads/"+d.id+"/"+manifest.ManifestFileNameGZ) {
		return s3Reply(r, http.StatusForbidden, s3Codes[http.StatusForbidden]), nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// TestUndoIfAncestorChanged_SaysWhetherToStoreTheBackup pins the #1981
// review's F2. An undo that failed said "Store the backup … at … again"
// whatever was at the version's key: when another command, such as a
// balance of the compaction, had stored its manifest there, which names
// what it stored and not the chunks it deleted, storing the backup over it
// named those chunks, and left the balance's named by nothing. Now the
// error says not to store the backup when another command's manifest is
// there, or none is, and otherwise to check first that the compaction,
// whose ETag it gives, is still there.
func TestUndoIfAncestorChanged_SaysWhetherToStoreTheBackup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, e *uploadEmulator, sent *manifest.SentObject, other *manifest.Manifest)
		client func(e *uploadEmulator, other *manifest.Manifest) (*s3.Client, *atomic.Bool)
		want   []string
		keep   bool // the other command's manifest is there at the end
	}{
		{name: "another command stored its manifest over the compaction",
			before: func(t *testing.T, e *uploadEmulator, _ *manifest.SentObject, other *manifest.Manifest) {
				require.NoError(t, other.UploadToS3(context.Background(), e.s3, true))
			},
			want: []string{"has stored its manifest at s3://", "don't store the backup s3://", "over it",
				"cargoship verify s3://", "--deep"},
			keep: true},
		{name: "another command stored its manifest before the undo's write",
			client: func(e *uploadEmulator, other *manifest.Manifest) (*s3.Client, *atomic.Bool) {
				hook := &beforeUndoWrite{next: http.DefaultTransport, id: "u-tgt", rewrite: func() {
					_ = other.UploadToS3(context.Background(), e.s3, true)
				}}
				return undoClient(hook), &hook.done
			},
			want: []string{"has stored its manifest at s3://", "don't store the backup s3://", "over it"},
			keep: true},
		{name: "another command removed the version",
			before: func(t *testing.T, e *uploadEmulator, sent *manifest.SentObject, _ *manifest.Manifest) {
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(sent.Key)})
				require.NoError(t, err)
			},
			want: []string{"removed the version meanwhile", "don't store the backup s3://"}},
		{name: "the read of what is there fails",
			client: func(*uploadEmulator, *manifest.Manifest) (*s3.Client, *atomic.Bool) {
				return undoClient(deniedGets{id: "u-tgt"}), nil
			},
			want: []string{"First check that the manifest at s3://", "is still this compaction: read its ETag (`",
				"aws s3api head-object --bucket ", "Only then store the backup s3://"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "undo-advice-1981"
			ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: prefix}
			require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true))
			target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket,
				Prefix: prefix, PreviousManifestID: "u-anc"}
			original, err := target.ToJSON()
			require.NoError(t, err)
			compacted := *target
			compacted.PreviousManifestID = ""
			var sent manifest.SentObject
			require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent)))
			other := compacted
			other.SourcePath = "/cargoship-test-1981/another-command"
			if tc.before != nil {
				tc.before(t, e, &sent, &other)
			}
			client, done := e.s3, (*atomic.Bool)(nil)
			if tc.client != nil {
				client, done = tc.client(e, &other)
			}

			reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
				Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
			bakKey := sent.Key + preCompactBackupSuffix
			var warn strings.Builder
			err = undoIfAncestorChanged(ctx, &warn, client, e.bucket, prefix, bakKey, "u-tgt", "run-1", []*manifest.Manifest{ancestor},
				reads, &sent, original, &compacted, nil, manifest.StoredSSE{}, manifest.StoredSSE{})
			if done != nil {
				require.True(t, done.Load(), "the undo writes")
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "undoing the compaction failed")
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bakKey)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			if !strings.HasPrefix(tc.want[0], "First check") {
				assert.NotContains(t, err.Error(), "Store the backup")
				assert.NotContains(t, err.Error(), "store the backup s3://"+e.bucket+"/"+bakKey+" at")
			} else {
				assert.Contains(t, err.Error(), "compare it to "+sent.ETag)
			}
			if tc.keep {
				assert.Equal(t, other.SourcePath, e.manifestOf(t, prefix, "u-tgt").SourcePath, "the other command's manifest stays")
			}
		})
	}
}

// undoClient is an S3 client of the emulator whose requests go through rt.
func undoClient(rt http.RoundTripper) *s3.Client {
	return s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: rt} })
}

// TestPrune_AnUncheckedLegacyCompactionGivesTheETagStoredLast pins the #1981
// review's F5. The compaction of a version a release before v0.44.0 stored
// at "<prefix>//uploads/" (#1012) is stored again once its legacy copy is
// removed, where the store folds the two keys' bodies into one. An SSE-KMS
// bucket gives that write another ETag than the first, and the error of a
// check that then failed gave the first's, which is no object's: the check it
// advised failed on the compaction itself.
//
// #2715: the emulator folded the bodies before v0.136.0, so the removal took
// the compaction's body too, and its read-back failed. It keeps each key's
// body apart now, as S3 does, so the proxy plays the folding store
// (foldingSteps): once the legacy copy is deleted, the read-back of the
// compaction finds no body.
func TestPrune_AnUncheckedLegacyCompactionGivesTheETagStoredLast(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unchecked-legacy-etag-1981"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	const restored = `"0f1e2d3c4b5a69788796a5b4c3d2e1f0"`
	var writes atomic.Int32
	write := isManifestWrite(kept)
	removed, folded := foldingSteps(kept)
	// The second write of v2's manifest, the restore, is answered with
	// another ETag, as an SSE-KMS bucket answers each write.
	again := &raceStep{match: func(r *http.Request) bool { return write(r) && writes.Add(1) == 2 },
		serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			for k, vs := range rec.Header() {
				w.Header()[k] = vs
			}
			if rec.Code == http.StatusOK {
				w.Header().Set("ETag", restored)
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		}}
	deny := &raceStep{match: afterStep(again, isManifestHead(pruned)), status: http.StatusForbidden}
	raceProxy(t, again, deny, removed, folded)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	again.off.Store(true)
	deny.off.Store(true)
	folded.off.Store(true)
	require.True(t, folded.fired.Load(), "the read-back after the legacy copy's removal finds no body: %v\n%s", err, out)
	require.True(t, again.fired.Load(), "the compaction is stored again: %v\n%s", err, out)
	require.True(t, deny.fired.Load(), "the check is denied: %v\n%s", err, out)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "first check that the manifest at s3://")
	assert.Contains(t, err.Error(), "compare it to "+restored)
}
