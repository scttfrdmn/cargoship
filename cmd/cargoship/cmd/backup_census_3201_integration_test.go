//go:build integration

package cmd

import (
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

// TestPrune_NamesABackupBesideAVersionItKeepsAndDoesntCompact_3201 pins the
// #3201 review, round 2. A prune said a .pre-compact.bak only where it kept
// a version (beside a compaction) or stopped a compaction (beside the
// version compacted). One beside a version that builds on the one before
// it, which the prune keeps and doesn't compact, was never said, so the
// advice of an earlier prune, to run prune again, which "reads it again,
// and says which", led nowhere, while a writer that can't read the
// version's manifests took it for compacted. Each prune, and its dry run,
// now says every backup its listing finds beside a version it keeps, with
// the advice the version calls for, and exits 1.
//
// Finding 1: the check that the manifest is still the one prune read named
// the ETag as prune read it, and gave a command that prints JSON, in which
// the two never matched, so the user ran prune again, which said the same.
// The command prints the ETag alone, and the value to compare it to is what
// it prints, whether prune read the ETag in S3's quotes or, from a store
// that gives it so, without them.
func TestPrune_NamesABackupBesideAVersionItKeepsAndDoesntCompact_3201(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unquoted bool // prune reads the version's manifest from a store that gives its ETag without quotes
	}{
		{"read with S3's quoted ETag", false},
		{"read with an ETag without quotes", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "census-3201-quoted"
			if tc.unquoted {
				prefix = "census-3201-unquoted"
			}
			want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			compacted, kept := ids[1], ids[2]
			key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
			bak := key + preCompactBackupSuffix
			// A prune that stopped after its backup, before its compaction,
			// left this: a copy of a manifest that builds on its parent.
			_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
				CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(bak)})
			require.NoError(t, err)
			// What `aws s3api head-object --query ETag --output text` prints
			// for the manifest: S3's ETag, in its quotes.
			printed := e.manifestETag3162(t, prefix, kept)
			require.True(t, strings.HasPrefix(printed, `"`) && strings.HasSuffix(printed, `"`), printed)
			unquoted := &atomic.Int32{}
			if tc.unquoted {
				unquoted = unquotingProxy3201(t, key)
			}
			said := []string{
				"⚠️  The backup s3://" + e.bucket + "/" + bak + " (LastModified ",
				"is beside version " + kept + ", which this prune doesn't compact, so prune exits 1",
				"built on the version before it when prune read it (it records a previous_manifest_id). Check " +
					"whether it is still that object: " + etagCheck3162(e.bucket, key, printed) + ". If it matches, " +
					"the backup marks no compaction: delete it (`aws s3api delete-object --bucket " + shellArg(e.bucket) +
					" --key " + shellArg(bak) + "`)",
				"If it doesn't match, the manifest changed since: neither mark the backup nor delete it, and run prune " +
					"again, which reads the manifest again, and names the backup with what to do with it",
			}
			before := e.keys(t, prefix)

			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
			require.Error(t, err, "the dry run exits 1, as the prune does:\n%s%s", stdout, stderr)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, stdout, "Compact: upload "+compacted)
			for _, s := range said {
				assert.Contains(t, stderr, s, "the dry run")
			}
			assert.Equal(t, printed, comparedETag3201(t, stderr), "the value to compare is what the command prints")
			assert.Equal(t, tc.unquoted, unquoted.Load() > 0, "prune read the manifest's ETag without quotes")
			assertNoManifestParse3162(t, stderr)
			assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

			stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 2)
			require.Error(t, err, "%s%s", stdout, stderr)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, stdout, "Pruned 1 version(s)", "the backup stops nothing else")
			for _, s := range said {
				assert.Contains(t, stderr, s, "the prune")
			}
			assert.Equal(t, printed, comparedETag3201(t, stderr), "the value to compare is what the command prints")
			assert.Empty(t, e.manifestOf(t, prefix, compacted).PreviousManifestID, "the prune compacted "+compacted)
			assert.Equal(t, compacted, e.manifestOf(t, prefix, kept).PreviousManifestID, "and not "+kept)
			assert.Contains(t, e.keys(t, prefix), bak, "nor did it delete the backup")

			// The advice, followed: the HEAD prints the value it names, so
			// the backup is deleted, and the next prune says nothing of it.
			require.Equal(t, printed, e.manifestETag3162(t, prefix, kept))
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
// #3201 review, round 2, for a backup that records no check beside a
// compaction. A prune said one only where it kept a version the prune would
// remove (printPins). Beside a compaction whose versions the prune keeps
// anyway, it was never said, and a prune, and its dry run, exited 0. Each
// says it now, with the check by the ETag of the manifest prune read, and
// exits 1. The advice, followed, marks it checked, and prune says no more.
func TestPrune_NamesABackupBesideACompactionThatKeepsNoVersion_3201(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "census-compaction-3201"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	kept := ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
	require.NoError(t, err)
	e.compactAndStop(t, prefix, dataset, kept)
	bak := e.putBackup(t, prefix, kept, original, types.StorageClassStandard, nil)
	printed := e.manifestETag3162(t, prefix, kept)
	said := []string{
		"⚠️  The backup s3://" + e.bucket + "/" + bak + " (LastModified ",
		"is beside version " + kept + ", and records no check, so prune exits 1",
		"was a compaction when prune read it (it records no previous_manifest_id). Check whether it is still that " +
			"object: " + etagCheck3162(e.bucket, key, printed) + ". If it matches, the backup marks the compaction: " +
			"record on the backup that its compaction is checked",
	}
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
		require.Error(t, err, "%v: %s%s", args, stdout, stderr)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, stdout, "Nothing to prune", "%v", args)
		assert.NotContains(t, stderr, "Keep: version", "%v: the backup keeps no version the prune removes", args)
		for _, s := range said {
			assert.Contains(t, stderr, s, "%v", args)
		}
		assert.Equal(t, printed, comparedETag3201(t, stderr), "%v", args)
		assertNoManifestParse3162(t, stderr)
		assert.Equal(t, before, e.keys(t, prefix), "%v changes nothing", args)
	}

	// The advice, followed: the HEAD prints the value it names, so the
	// backup is marked checked, as its copy-object does.
	require.Equal(t, printed, e.manifestETag3162(t, prefix, kept))
	_, err = e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(bak), CopySource: aws.String(e.bucket + "/" + bak),
		MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{compactionMetaKey: compactionChecked},
		ContentType: aws.String("application/json"), ContentEncoding: aws.String("gzip"),
	})
	require.NoError(t, err)
	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
		require.NoError(t, err, "%v: %s%s", args, stdout, stderr)
		assert.NotContains(t, stderr, "The backup", "%v", args)
	}
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
