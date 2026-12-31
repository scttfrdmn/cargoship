//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// unquotingProxy3201 fronts the emulator for the commands a test runs as a
// store that gives the ETag of the object at key without its quotes, as
// some S3-compatible stores do. It counts the answers it unquoted.
func unquotingProxy3201(t *testing.T, key string) *atomic.Int32 {
	t.Helper()
	var unquoted atomic.Int32
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		if etag := resp.Header.Get("ETag"); etag != "" && strings.HasSuffix(resp.Request.URL.Path, "/"+key) {
			resp.Header.Set("ETag", strings.Trim(etag, `"`))
			unquoted.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return &unquoted
}

// censusWrites3201 is what a census note (backupNotes) never says: a
// check of the manifest, or advice to write, delete or mark a backup (the
// #3201 review, round 3).
var censusWrites3201 = []string{"head-object", "delete-object", "copy-object", "aws s3 rm", "If it matches",
	"If it doesn't match", "delete it", "record on the backup", "mark the backup", "compare it to", "prune exits 1"}

// assertCensusNote3201 checks that msg names the backup bak, the version
// id it is beside, the manifest at key prune read, read (the ETag as a
// note says it), and says line, and gives no check and no advice to write.
func assertCensusNote3201(t *testing.T, msg, bucket, bak, id, key, read, line string) {
	t.Helper()
	assert.Contains(t, msg, "ℹ️  The backup s3://"+bucket+"/"+bak+" (LastModified ")
	assert.Contains(t, msg, "is beside version "+id+", whose manifest s3://"+bucket+"/"+key+" prune read "+read)
	assert.Contains(t, msg, line)
	for _, s := range censusWrites3201 {
		assert.NotContains(t, msg, s)
	}
	assertNoManifestParse3162(t, msg)
}

// TestPrune_NamesABackupBesideAVersionItKeepsAndDoesntCompact_3201 pins the
// #3201 review, rounds 2 and 3. A prune said a .pre-compact.bak only where
// it kept a version (beside a compaction) or stopped a compaction (beside
// the version compacted). One beside a version that builds on the one
// before it, which the prune keeps and doesn't compact, was never said, so
// the advice of an earlier prune, to run prune again, which "reads it
// again, and says which", led nowhere. Each prune, and its dry run, now
// names every backup its listing finds beside a version it keeps: its key,
// the version, and the ETag of the manifest prune read, quoted as S3 gives
// it, unquoted, or none. Round 3: and only names it. The note came before
// the kept chains were judged, and could name a backup a prune running
// meanwhile had just stored, so it asks for no write, and prune exits as it
// does without it, 0, on a store that gives no ETag too.
func TestPrune_NamesABackupBesideAVersionItKeepsAndDoesntCompact_3201(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store string // how the store gives the ETag of the version's manifest: "quoted", "unquoted" or "none"
	}{
		{"read with S3's quoted ETag", "quoted"},
		{"read with an ETag without quotes", "unquoted"},
		{"read with no ETag", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "census-3201-" + tc.store
			want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			compacted, kept := ids[1], ids[2]
			key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
			bak := key + preCompactBackupSuffix
			// A prune that stopped after its backup, before its compaction,
			// left this: a copy of a manifest that builds on its parent.
			_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
				CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(bak)})
			require.NoError(t, err)
			etag := e.manifestETag3162(t, prefix, kept)
			read := `with the ETag "` + manifest.ETagValue(etag) + `"`
			switch tc.store {
			case "unquoted":
				unquoted := unquotingProxy3201(t, key)
				t.Cleanup(func() { assert.Positive(t, unquoted.Load(), "prune read the ETag without quotes") })
			case "none":
				read = "with no ETag, as S3 gave none"
				etagStrippingProxy3184(t, func(r *http.Request) bool {
					return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
						strings.HasSuffix(r.URL.Path, "/"+key)
				})
			}
			line := "which a prune stores first beside a version it compacts, is beside version " + kept +
				", whose manifest s3://" + e.bucket + "/" + key + " prune read " + read + ", which builds on the " +
				"version before it. A prune that compacts this version stops on the backup, and says then what to " +
				"do with it."
			before := e.keys(t, prefix)

			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
			require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
			assert.Contains(t, stdout, "Compact: upload "+compacted)
			assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
			assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

			stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
			require.NoError(t, err, "%s%s", stdout, stderr)
			assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing else")
			assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
			assert.Empty(t, e.manifestOf(t, prefix, compacted).PreviousManifestID, "the prune compacted "+compacted)
			assert.Equal(t, compacted, e.manifestOf(t, prefix, kept).PreviousManifestID, "and not "+kept)
			assert.Contains(t, e.keys(t, prefix), bak, "nor did it delete the backup")

			// Gone, the backup is named no more.
			_, err = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(bak)})
			require.NoError(t, err)
			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2, args...)
				require.NoError(t, err, "%v: %s%s", args, stdout, stderr)
				assert.NotContains(t, stderr, "The backup", "%v", args)
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_NamesABackupBesideACompactionThatKeepsNoVersion_3201 pins the
// #3201 review, rounds 2 and 3, for a backup that records no check beside
// a compaction. A prune said one only where it kept a version the prune
// would remove (printPins). Beside a compaction whose versions the prune
// keeps anyway, it was never said. Each prune, and its dry run, names it
// now, and says that while it records no check a prune keeps the versions
// it builds on. It asks for no write, and prune exits 0, as it does without
// it, on a store that gives no ETag too. Once it records a check, it isn't
// named.
func TestPrune_NamesABackupBesideACompactionThatKeepsNoVersion_3201(t *testing.T) {
	for _, tc := range []struct {
		name   string
		noETag bool // the store gives no ETag for the compaction's manifest
	}{
		{"read with S3's ETag", false},
		{"read with no ETag", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "census-compaction-3201"
			if tc.noETag {
				prefix += "-no-etag"
			}
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			kept := ids[1]
			key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
			original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
			require.NoError(t, err)
			e.compactAndStop(t, prefix, dataset, kept)
			bak := e.putBackup(t, prefix, kept, original, types.StorageClassStandard, nil)
			read := `with the ETag "` + manifest.ETagValue(e.manifestETag3162(t, prefix, kept)) + `"`
			if tc.noETag {
				read = "with no ETag, as S3 gave none"
				etagStrippingProxy3184(t, func(r *http.Request) bool {
					return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
						strings.HasSuffix(r.URL.Path, "/"+key)
				})
			}
			line := "which a prune leaves beside the version it compacts until it has checked the compaction, is " +
				"beside version " + kept + ", whose manifest s3://" + e.bucket + "/" + key + " prune read " + read +
				", a compaction, and records no check: while it records no check, a prune keeps the versions it " +
				"builds on (one that would remove such a version says so)."
			before := e.keys(t, prefix)

			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
				require.NoError(t, err, "%v: the note changes no exit: %s%s", args, stdout, stderr)
				assert.Contains(t, stdout, "Nothing to prune", "%v", args)
				assert.NotContains(t, stderr, "Keep: version", "%v: the backup keeps no version the prune removes", args)
				assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
				assert.Equal(t, before, e.keys(t, prefix), "%v changes nothing", args)
			}

			// Once it records a check, as a prune's own marks it, it isn't
			// named.
			_, err = e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
				Bucket: aws.String(e.bucket), Key: aws.String(bak), CopySource: aws.String(e.bucket + "/" + bak),
				MetadataDirective: types.MetadataDirectiveReplace,
				Metadata:          map[string]string{compactionMetaKey: compactionChecked},
				ContentType:       aws.String("application/json"), ContentEncoding: aws.String("gzip"),
			})
			require.NoError(t, err)
			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
				require.NoError(t, err, "%v: %s%s", args, stdout, stderr)
				assert.NotContains(t, stderr, "The backup", "%v", args)
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// legacyBackupKey3201 is the key of the .pre-compact.bak of upload id under
// the legacy uploads prefix, "<prefix>//uploads/", which listUploadKeys
// lists too (manifest.UploadsPrefixes), and not the key a compaction stores
// its own backup at.
func legacyBackupKey3201(prefix, id string) string {
	return prefix + "//uploads/" + id + "/" + manifest.ManifestFileNameGZ + preCompactBackupSuffix
}

// TestPrune_NamesABackupAtTheLegacyKeyWithOnlyWhatIsTrueThere_3201 pins the
// #3201 review, round 4. A census note said of a backup beside a version
// that builds on its parent that a prune that compacts the version stops on
// it, and of one beside a compaction that a prune leaves it there until it
// has checked the compaction. Both hold only at the key a compaction stores
// its own backup at, whose If-None-Match stops it on one already there
// (storeCompactionBackup). The listing finds a backup under the legacy
// uploads prefix too, and the note said the same of it: a compaction of
// that version stores its own backup at the other key, and goes ahead. A
// note of one there names it, and says only what is true of it there: of
// one beside a compaction, that while it records no check, a prune keeps
// the versions it builds on, as pendingBackupsOf reads both keys. It asks
// for no write, and prune exits as it does without it.
func TestPrune_NamesABackupAtTheLegacyKeyWithOnlyWhatIsTrueThere_3201(t *testing.T) {
	ownKeyOnly := []string{"which a prune stores first", "which a prune leaves beside", "stops on the backup",
		"says then what to do with it"}
	t.Run("beside a version that builds on its parent", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "census-legacy-3201"
		want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
		compacted, kept := ids[1], ids[2]
		key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
		bak := legacyBackupKey3201(prefix, kept)
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(bak)})
		require.NoError(t, err)
		read := `with the ETag "` + manifest.ETagValue(e.manifestETag3162(t, prefix, kept)) + `"`
		line := ") is beside version " + kept + ", whose manifest s3://" + e.bucket + "/" + key + " prune read " + read +
			", which builds on the version before it.\n"
		before := e.keys(t, prefix)

		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
		require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
		assert.Contains(t, stdout, "Compact: upload "+compacted)
		assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
		for _, s := range ownKeyOnly {
			assert.NotContains(t, stderr, s, "true only of a backup at the key a compaction stores its own at")
		}
		assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

		stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
		require.NoError(t, err, "%s%s", stdout, stderr)
		assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing")
		assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
		for _, s := range ownKeyOnly {
			assert.NotContains(t, stderr, s, "true only of a backup at the key a compaction stores its own at")
		}
		assert.Empty(t, e.manifestOf(t, prefix, compacted).PreviousManifestID, "the prune compacted "+compacted)
		assert.Contains(t, e.keys(t, prefix), bak, "and left the backup")
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})

	t.Run("beside a compaction, recording no check", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "census-legacy-compaction-3201"
		want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
		parent, kept := ids[0], ids[1]
		key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
		original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
		require.NoError(t, err)
		e.compactAndStop(t, prefix, dataset, kept)
		bak := legacyBackupKey3201(prefix, kept)
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(bak), Body: bytes.NewReader(original)})
		require.NoError(t, err)
		read := `with the ETag "` + manifest.ETagValue(e.manifestETag3162(t, prefix, kept)) + `"`
		line := ") is beside version " + kept + ", whose manifest s3://" + e.bucket + "/" + key + " prune read " + read +
			", a compaction, and records no check: while it records no check, a prune keeps the versions it builds " +
			"on (one that would remove such a version says so).\n"
		before := e.keys(t, prefix)

		for _, args := range [][]string{{"--dry-run"}, nil} {
			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
			require.NoError(t, err, "%v: the note changes no exit: %s%s", args, stdout, stderr)
			assert.Contains(t, stdout, "Nothing to prune", "%v", args)
			assertCensusNote3201(t, stderr, e.bucket, bak, kept, key, read, line)
			for _, s := range ownKeyOnly {
				assert.NotContains(t, stderr, s, "%v: true only of a backup at the key a compaction stores its own at",
					args)
			}
			assert.Equal(t, before, e.keys(t, prefix), "%v changes nothing", args)
		}

		// What the note says is true of it there: a prune that would remove
		// the version it builds on keeps it.
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, "--dry-run")
		require.Error(t, err, "%s%s", stdout, stderr)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, stderr, "⚠️  Keep: version "+parent+" too, which this prune would remove")
		assert.Contains(t, stderr, "s3://"+e.bucket+"/"+bak)
		assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})
}
