//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 16: what a prune keeps is judged from the same read as
// its deletes, the look just before them included, and S3's answer for an
// object under a KMS key is judged by KMS's code before its status.

// s3Error3166 is a proxy step that answers each GET of key with status and
// an S3 error of code, as S3 passes KMS's answer on for an object under a
// KMS key.
func s3Error3166(key string, status int, code string) *raceStep {
	return &raceStep{every: true, match: isGetOf3166(key), serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code>`+
			`<Message>cargoship-test 3166 r16</Message></Error>`, code)
	}}
}

// namingBody3166 is m's manifest, its first file entry naming the object at
// key under prefix instead, as a version stored since a prune's plan may
// name a file there, gzipped as it is stored. It records the key as
// plantKey2662 does (a direct file's key whole, #3168).
func namingBody3166(t *testing.T, prefix string, m *manifest.Manifest, key string) []byte {
	t.Helper()
	named := *m
	named.Files = slices.Clone(m.Files)
	require.NotEmpty(t, named.Files)
	rel, ok := strings.CutPrefix(key, prefix+"/")
	require.True(t, ok, "%s is under %s", key, prefix)
	if directShaped2653.MatchString(rel) {
		rel = key
	}
	named.Files[0].S3Key = rel
	require.Equal(t, key, manifest.NewObjectKeys(&named, prefix).Key(rel), "the entry names %s", key)
	body, err := named.ToJSONCompressed()
	require.NoError(t, err)
	return body
}

// TestPrune_JudgesWhatItKeepsAgainJustBeforeTheDeletes pins item 1: what a
// prune kept was judged once, from the plan's versions and the first keys
// it would delete, and the look just before the deletes judged with it. An
// upload stored since the plan, here another dataset's version stored
// again naming it, that reads a web app's manifest.json in a nested root in
// the pruned version's files/ had that look's refusal say to remove it by
// hand, which would lose it from that upload. The first look judged only by
// the dataset's versions too, so it said the same of one an upload stored
// before the plan reads. Round 17, rule K: no kept set is judged, and a
// prune says to remove nothing by hand, so each says this release's prune
// can't go past it, and nothing is deleted.
func TestPrune_JudgesWhatItKeepsAgainJustBeforeTheDeletes(t *testing.T) {
	for _, since := range []bool{true, false} {
		t.Run(map[bool]string{true: "stored since the plan", false: "stored before it"}[since], func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "r16kept"
			v1, v2 := e.datasetOf2662(t, prefix)
			require.True(t, v1.IsDirectUpload(), "v1 stores its tree under files/")
			other := e.otherUpload2662(t, prefix)
			root := prefix + "/uploads/" + v1.UploadID + "/files/site/uploads/x/"
			target := root + "files/f.txt" // marks nothing until a manifest is stored beside it
			e.putObject(t, target, "cargoship-test 3166 r16 a file there")
			e.plantKey2662(t, prefix, v1, target)
			late := root + "manifest.json"
			stored := map[string][]byte{
				late: []byte(`{"name": "cargoship-test 3166 r16 web app"}`),
				manifest.UploadKey(prefix, other.UploadID, manifest.ManifestFileNameGZ): namingBody3166(t, prefix, other,
					late),
			}
			store := func() {
				for key, data := range stored {
					if _, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
						Key: aws.String(key), Body: bytes.NewReader(data)}); err != nil {
						t.Errorf("store %s: %v", key, err)
					}
				}
			}
			race := &raceStep{match: func(r *http.Request) bool {
				return since && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ".pre-compact.bak")
			}, run: func(*http.Request) { store() }}
			raceProxy(t, race)
			if !since {
				store()
			}

			stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.Equal(t, since, race.fired.Load(), "the manifests were stored while prune compacted, or before")
			require.Error(t, err)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			msg := err.Error()
			t.Log(msg)
			if since {
				assert.Contains(t, msg, "so nothing was deleted (the compacted versions are valid)")
				assert.Contains(t, msg, "found re-checking just before the deletes")
			} else {
				assert.Contains(t, msg, "so nothing was changed")
			}
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+late)
			assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+nestedPruneCantPass, msg)
			floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
			noRemovalByHand3166(t, msg, stdout, stderr)
			left := e.keys(t, prefix)
			assert.Contains(t, left, target, "nothing was deleted")
			assert.Contains(t, left, late, "nothing was deleted")
			assert.Contains(t, left, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ), "v1 is kept")
		})
	}
}

// TestNested_AKMSThrottleS3PassesOnSaysToRetry pins item 2: S3 answers a
// GET of an object under a KMS key that KMS throttled with 400
// KMS.ThrottlingException, which its status alone left unjudged, so the way
// on said to upgrade, then to delete it unjudged (delete) or remove it
// (prune), where a retry reads it. It is transient now: the way on is a
// retry, once; delete with --allow-unreadable as well deletes it unjudged.
func TestNested_AKMSThrottleS3PassesOnSaysToRetry(t *testing.T) {
	const way = "retry once S3 and KMS serve it"
	t.Run("delete", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "r16throttle", false)
		key := n.bRoot() + manifest.ManifestFileNameGZ
		raceProxy(t, s3Error3166(key, http.StatusBadRequest, "KMS.ThrottlingException"))
		before := e.keys(t, n.prefix)
		for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--yes", "--" + allowNestedUploadsFlag}} {
			out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
			t.Log(out, err)
			require.Error(t, err, "%v:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			msg := refusalOf(out, err)
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+key, "it names the manifest")
			assert.Contains(t, msg, "; "+way, "a retry reads it")
			floortest.AssertEachWayOnOnce(t, msg, way)
			assert.NotContains(t, msg, "upgrade", "no upgrade reads it")
			assert.NotContains(t, msg, "pass --allow-unreadable as well", "nor is deleting it unjudged the way on")
			assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted:\n%s", args, out)
		}
		deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), "--allow-unreadable")
		assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
	})
	t.Run("prune", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.pruneNested3166(t, "r16prunethrottle")
		key := n.bRoot() + manifest.ManifestFileNameGZ
		raceProxy(t, s3Error3166(key, http.StatusBadRequest, "KMS.ThrottlingException"))
		before := e.keys(t, n.prefix)
		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.Error(t, err)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		msg := err.Error()
		assert.Contains(t, msg, "; "+way)
		floortest.AssertEachWayOnOnce(t, msg, way)
		assert.NotContains(t, msg, "upgrade", "no upgrade reads it")
		assert.NotContains(t, msg, "remove that object", "nor is removing it the way on")
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")
	})
}
