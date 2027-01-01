//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// censusSaysNot3201 is what a census note (takeCensus) never says (the
// #3201 review, round 5): a check of the manifest, advice to write, delete
// or mark a backup, or what a prune or a writer does because of it.
var censusSaysNot3201 = []string{"head-object", "delete-object", "copy-object", "aws s3 rm", "If it matches",
	"If it doesn't match", "delete it", "record on the backup", "mark the backup", "compare it to", "exits 1",
	"stops on", "stores first", "leaves beside", "until it has checked", "records no check", "keeps the versions",
	"says then what to do", "says so", "takes the version"}

// censusNote3201 is the line of msg that is the census note of the backup
// at bak in bucket, or "" when msg holds none.
func censusNote3201(msg, bucket, bak string) string {
	lead := "ℹ️  The backup s3://" + bucket + "/" + bak + " (LastModified "
	for _, line := range strings.Split(msg, "\n") {
		if strings.HasPrefix(line, lead) {
			return line
		}
	}
	return ""
}

// assertCensusNote3201 checks that msg holds the census note of the backup
// at bak in bucket, once, which is its key, its LastModified, and then
// exactly rest, and says nothing of censusSaysNot3201.
func assertCensusNote3201(t *testing.T, msg, bucket, bak, rest string) {
	t.Helper()
	lead := "ℹ️  The backup s3://" + bucket + "/" + bak + " (LastModified "
	assert.Equal(t, 1, strings.Count(msg, lead), "the backup is noted once: %s", msg)
	note := censusNote3201(msg, bucket, bak)
	require.NotEmpty(t, note, "no note of %s in: %s", bak, msg)
	at, ok := strings.CutSuffix(strings.TrimPrefix(note, lead), rest)
	require.True(t, ok, "%q doesn't end %q", note, rest)
	_, err := time.Parse(time.RFC3339, at)
	assert.NoError(t, err, "the LastModified of %q", note)
	for _, s := range censusSaysNot3201 {
		assert.NotContains(t, note, s)
	}
	assertNoManifestParse3162(t, note)
}

// builtOn3201 and selfContained3201 are what a census note says of the
// version whose manifest at key in bucket prune read, read (the ETag as a
// note says it), by whether it records a previous_manifest_id.
func builtOn3201(bucket, key, read string) string {
	return ". Its manifest, s3://" + bucket + "/" + key + ", which prune read " + read + ", built on the version " +
		"before it (it records a previous_manifest_id)."
}

func selfContained3201(bucket, key, read string) string {
	return ". Its manifest, s3://" + bucket + "/" + key + ", which prune read " + read + ", was self-contained (it " +
		"records no previous_manifest_id)."
}

// readETag3201 is the ETag S3 gives the manifest of upload id under prefix
// now, as a census note says it.
func (e *uploadEmulator) readETag3201(t *testing.T, prefix, id string) string {
	t.Helper()
	return `with the ETag "` + manifest.ETagValue(e.manifestETag3162(t, prefix, id)) + `"`
}

// legacyBackupKey3201 is the key of the .pre-compact.bak of upload id under
// the legacy uploads prefix, "<prefix>//uploads/", which listUploadKeys
// lists too (manifest.UploadsPrefixes), and not the key a compaction stores
// its own backup at.
func legacyBackupKey3201(prefix, id string) string {
	return prefix + "//uploads/" + id + "/" + manifest.ManifestFileNameGZ + preCompactBackupSuffix
}

// markChecked3201 records on the backup at key that its compaction is
// checked, as the copy-object a prune's advice gives does.
func (e *uploadEmulator) markChecked3201(t *testing.T, key string) {
	t.Helper()
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(key), CopySource: aws.String(e.bucket + "/" + key),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          map[string]string{compactionMetaKey: compactionChecked},
		ContentType:       aws.String("application/json"), ContentEncoding: aws.String("gzip"),
	})
	require.NoError(t, err)
}

// copyManifestTo3201 stores a copy of the manifest of upload id under
// prefix at key, as a prune that stopped after its backup, before its
// compaction, left one.
func (e *uploadEmulator) copyManifestTo3201(t *testing.T, prefix, id, key string) {
	t.Helper()
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)),
		Key:        aws.String(key)})
	require.NoError(t, err)
}

// TestPrune_NamesABackupBesideAVersionItKeepsAndDoesntCompact_3201 pins the
// #3201 review, rounds 2, 3 and 5. A prune said a .pre-compact.bak only
// where it kept a version (beside a compaction) or stopped a compaction
// (beside the version compacted). One beside a version that builds on the
// one before it, which the prune keeps and doesn't compact, was never said.
// A prune, and its dry run, once it has made its plan, now names every
// backup its listing finds (round 6: one refused before then names none,
// TestPrune_RefusedBeforeItsPlanNamesNoBackup_3201):
// its key and LastModified, the version it is beside, and the manifest of
// it prune read, with its ETag, quoted as S3 gives it, unquoted, or none,
// and whether it records a previous_manifest_id. Round 5: and no more. The
// notes of rounds 2 to 4 said what a prune does because of the backup, and
// it was false of some backup each time. A note asks for nothing, and
// prune exits as it does without it, 0, on a store that gives no ETag too.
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
			e.copyManifestTo3201(t, prefix, kept, bak)
			read := e.readETag3201(t, prefix, kept)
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
			rest := ") is beside version " + kept + builtOn3201(e.bucket, key, read)
			before := e.keys(t, prefix)

			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
			require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
			assert.Contains(t, stdout, "Compact: upload "+compacted)
			assertCensusNote3201(t, stderr, e.bucket, bak, rest)
			assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

			stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
			require.NoError(t, err, "%s%s", stdout, stderr)
			assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing else")
			assertCensusNote3201(t, stderr, e.bucket, bak, rest)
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
// #3201 review, rounds 2, 3 and 5, for a backup that records no check
// beside a compaction. A prune said one only where it kept a version the
// prune would remove (printPins). Beside a compaction whose versions the
// prune keeps anyway, it was never said. A prune, and its dry run, once it
// has made its plan, names it now, by the facts alone, and exits 0, as it does without it, on a
// store that gives no ETag too. Once it records a check, at either key, it
// isn't named (TestPrune_NamesABackupAtTheLegacyKeyAsAnyOther_3201).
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
			read := e.readETag3201(t, prefix, kept)
			if tc.noETag {
				read = "with no ETag, as S3 gave none"
				etagStrippingProxy3184(t, func(r *http.Request) bool {
					return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
						strings.HasSuffix(r.URL.Path, "/"+key)
				})
			}
			rest := ") is beside version " + kept + selfContained3201(e.bucket, key, read)
			before := e.keys(t, prefix)

			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
				require.NoError(t, err, "%v: the note changes no exit: %s%s", args, stdout, stderr)
				assert.Contains(t, stdout, "Nothing to prune", "%v", args)
				assert.NotContains(t, stderr, "Keep: version", "%v: the backup keeps no version the prune removes", args)
				assertCensusNote3201(t, stderr, e.bucket, bak, rest)
				assert.Equal(t, before, e.keys(t, prefix), "%v changes nothing", args)
			}

			e.markChecked3201(t, bak)
			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
				require.NoError(t, err, "%v: %s%s", args, stdout, stderr)
				assert.NotContains(t, stderr, "The backup", "%v: one that records a check isn't named", args)
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_NamesABackupAtTheLegacyKeyAsAnyOther_3201 pins the #3201
// review, rounds 4 and 5. The listing finds a .pre-compact.bak under the
// legacy uploads prefix, "<prefix>//uploads/", too. A note of one said what
// holds only at the key a compaction stores its own backup at (round 4),
// and then what a prune keeps because of it, which the prune that compacted
// its version had already removed (round 5). And one beside a version the
// prune compacts was never named: the census left out every backup beside
// such a version, as the one at the compaction's key stops it and is said
// there, but one at the legacy key stops nothing. A note says the facts
// alone, at either key, and names every backup no other message of the
// prune names. One a pin names (printPins) isn't named again, nor one that
// records a check, at either key. Exits are as without the notes.
func TestPrune_NamesABackupAtTheLegacyKeyAsAnyOther_3201(t *testing.T) {
	t.Run("beside a version that builds on its parent, which the prune keeps", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "census-legacy-3201"
		want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
		compacted, kept := ids[1], ids[2]
		key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
		bak := legacyBackupKey3201(prefix, kept)
		e.copyManifestTo3201(t, prefix, kept, bak)
		rest := ") is beside version " + kept + builtOn3201(e.bucket, key, e.readETag3201(t, prefix, kept))
		before := e.keys(t, prefix)

		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
		require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
		assertCensusNote3201(t, stderr, e.bucket, bak, rest)
		assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

		stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
		require.NoError(t, err, "%s%s", stdout, stderr)
		assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing")
		assertCensusNote3201(t, stderr, e.bucket, bak, rest)
		assert.Empty(t, e.manifestOf(t, prefix, compacted).PreviousManifestID, "the prune compacted "+compacted)
		assert.Contains(t, e.keys(t, prefix), bak, "and left the backup")
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})

	t.Run("beside the version the prune compacts", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "census-legacy-compacted-3201"
		want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
		compacted, kept := ids[1], ids[2]
		key := manifest.UploadKey(prefix, compacted, manifest.ManifestFileNameGZ)
		bak := legacyBackupKey3201(prefix, compacted)
		e.copyManifestTo3201(t, prefix, compacted, bak)
		// As prune read it, the manifest built on its parent: the run's note
		// says so, though the run compacts it before it says the note.
		rest := ") is beside version " + compacted + builtOn3201(e.bucket, key, e.readETag3201(t, prefix, compacted))
		before := e.keys(t, prefix)

		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
		require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
		assert.Contains(t, stdout, "Compact: upload "+compacted)
		assert.NotContains(t, stdout, "doesn't compact upload", "the backup at the legacy key stops no compaction")
		assertCensusNote3201(t, stderr, e.bucket, bak, rest)
		assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

		stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
		require.NoError(t, err, "%s%s", stdout, stderr)
		assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing")
		assertCensusNote3201(t, stderr, e.bucket, bak, rest)
		assert.Empty(t, e.manifestOf(t, prefix, compacted).PreviousManifestID, "the prune compacted "+compacted)

		// The next prune reads the compaction.
		stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
		require.NoError(t, err, "%s%s", stdout, stderr)
		assertCensusNote3201(t, stderr, e.bucket, bak, ") is beside version "+compacted+
			selfContained3201(e.bucket, key, e.readETag3201(t, prefix, compacted)))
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
		rest := ") is beside version " + kept + selfContained3201(e.bucket, key, e.readETag3201(t, prefix, kept))
		before := e.keys(t, prefix)

		for _, args := range [][]string{{"--dry-run"}, nil} {
			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
			require.NoError(t, err, "%v: the note changes no exit: %s%s", args, stdout, stderr)
			assert.Contains(t, stdout, "Nothing to prune", "%v", args)
			assertCensusNote3201(t, stderr, e.bucket, bak, rest)
			assert.Equal(t, before, e.keys(t, prefix), "%v changes nothing", args)
		}

		// A prune that would remove the version it builds on keeps it, and
		// exits 1, as without the census, whose note it doesn't repeat: the
		// pin names the backup.
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, "--dry-run")
		require.Error(t, err, "%s%s", stdout, stderr)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, stderr, "⚠️  Keep: version "+parent+" too, which this prune would remove")
		assert.Contains(t, stderr, "s3://"+e.bucket+"/"+bak)
		assert.Empty(t, censusNote3201(stderr, e.bucket, bak), "the pin names the backup: %s", stderr)
		assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

		e.markChecked3201(t, bak)
		for _, args := range [][]string{{"--dry-run"}, nil} {
			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
			require.NoError(t, err, "%v: %s%s", args, stdout, stderr)
			assert.NotContains(t, stderr, "The backup", "%v: one that records a check isn't named", args)
		}
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})
}

// TestPrune_NamesABackupBesideAVersionItRemoves_3201 pins the #3201 review,
// round 5: the census left out a backup beside a version the prune
// removes. It names it, with that kind, in the dry run and the run, which
// exit as without it.
func TestPrune_NamesABackupBesideAVersionItRemoves_3201(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "census-removed-3201"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	removed := ids[0]
	key := manifest.UploadKey(prefix, removed, manifest.ManifestFileNameGZ)
	bak := key + preCompactBackupSuffix
	e.copyManifestTo3201(t, prefix, removed, bak)
	rest := ") is beside version " + removed + ", which the prune's plan removes" +
		selfContained3201(e.bucket, key, e.readETag3201(t, prefix, removed))
	before := e.keys(t, prefix)

	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
	require.NoError(t, err, "the note changes no exit:\n%s%s", stdout, stderr)
	assert.Contains(t, stdout, "Prune: v1("+removed+")")
	assertCensusNote3201(t, stderr, e.bucket, bak, rest)
	assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

	stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
	require.NoError(t, err, "%s%s", stdout, stderr)
	assert.Contains(t, stdout, "Pruned 1 version(s)")
	assertCensusNote3201(t, stderr, e.bucket, bak, rest)
	assert.NotContains(t, versionsUnder(t, e, prefix), removed)
}

// TestPrune_RefusedBeforeItsPlanNamesNoBackup_3201 pins the #3201 review,
// round 6. A prune names the backups its listing finds once it has made its
// plan (planPrune), as a note says whether the plan removes the version a
// backup is beside. One refused before then, here as a version is held
// rooted (refuseRootedPrune, #2141), names none, and is refused as it is
// without the backup, with the same error and exit code, in its dry run
// too. It passed before round 6, which narrowed what the docs and comments
// claimed of the census to match it.
func TestPrune_RefusedBeforeItsPlanNamesNoBackup_3201(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"keep.txt": "cargoship-test 3201 keep\n",
		"old.txt": "cargoship-test 3201 old\n"})
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v1 := e.newUploadID(t, prefix)
	require.NoError(t, os.Remove(filepath.Join(src, "old.txt")))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v2 := e.newUploadID(t, prefix, v1)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	dataset, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	e.rootUpload(t, prefix, v1)

	runs := [][]string{{"--dry-run"}, nil}
	without := make([]error, len(runs))
	for i, args := range runs {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, args...)
		require.Error(t, err, "%s%s", stdout, stderr)
		require.Contains(t, err.Error(), "refusing to prune dataset "+dataset, "refused as a version is held rooted")
		without[i] = err
	}

	bak := manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + preCompactBackupSuffix
	e.copyManifestTo3201(t, prefix, v2, bak)
	for i, args := range runs {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, args...)
		require.Error(t, err, "%s%s", stdout, stderr)
		assert.Equal(t, without[i].Error(), err.Error(), "%v: the backup changes nothing the refusal says", args)
		assert.Equal(t, ExitCode(without[i]), ExitCode(err), "%v: nor its exit code", args)
		assert.NotContains(t, stdout+stderr, "ℹ️  The backup", "%v: a prune refused before its plan names no backup", args)
	}
	assert.Contains(t, e.keys(t, prefix), bak, "the refused prunes left the backup")
}
