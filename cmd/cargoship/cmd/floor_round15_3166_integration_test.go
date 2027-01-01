//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 15, rule J: --allow-nested-uploads alone deletes a
// nested root only when each object there named as a manifest is is one
// this release reads whole, the format floor's marker included. "Pre-floor"
// means only that the marker is missing, so JSON's null, {} and an object
// of other fields, and a sealed envelope no release wrote, passed as one a
// release before v0.58.0 wrote, and the flag alone deleted them. And a KMS
// key in a state it can't be used in, or an archived object, fell to "not
// judged", so the way on said to upgrade, then to delete it unjudged, where
// it reads once the key is enabled or the object restored.

// gzip3166 is data gzipped, as a manifest object stores it.
func gzip3166(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// kmsDecryptAnswer3166 is a proxy step that answers each KMS Decrypt with
// the error typ and msg, as KMS does for a key in a state it can't be used
// in.
func kmsDecryptAnswer3166(typ, msg string) *raceStep {
	return &raceStep{every: true,
		match: func(r *http.Request) bool { return r.Header.Get("X-Amz-Target") == "TrentService.Decrypt" },
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"__type":%q,"message":%q}`, typ, msg)
		}}
}

// archived3166 is a proxy step that answers each GET of key as S3 does an
// object in an archive storage class that isn't restored.
func archived3166(key string) *raceStep {
	return &raceStep{every: true, match: isGetOf3166(key), serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidObjectState</Code>`+
			`<Message>The operation is not valid for the object's storage class</Message>`+
			`<StorageClass>GLACIER</StorageClass></Error>`)
	}}
}

// nestedOnly3166 replaces B's final manifest with body at name, in B's
// root, beside B's chunks, and returns its key.
func (e *uploadEmulator) nestedOnly3166(t *testing.T, n nested2877, name string, body []byte) string {
	t.Helper()
	e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
	key := n.bRoot() + name
	e.put2141(t, key, body)
	return key
}

// TestDelete_ANestedManifestOfNoReleaseNeedsAllowUnreadable pins items 1
// and 2: a nested manifest.json of JSON's null, {} or an object of other
// fields, a sealed partial manifest that records no identity binding, which
// no release wrote, and a sealed one of identity binding -1, each read as a
// release's before v0.58.0, and --allow-nested-uploads alone deleted them,
// exit 0. None is judged now: the flag alone refuses, exit 1, saying to
// upgrade first, and deletes nothing; with --allow-unreadable as well, the
// operator deletes it unjudged.
func TestDelete_ANestedManifestOfNoReleaseNeedsAllowUnreadable(t *testing.T) {
	for i, tc := range []struct {
		name, file string
		body       func(t *testing.T) []byte
	}{
		{"null", manifest.ManifestFileName, func(*testing.T) []byte { return []byte("null") }},
		{"{}", manifest.ManifestFileName, func(*testing.T) []byte { return []byte("{}") }},
		{"an object of other fields", manifest.ManifestFileName, func(*testing.T) []byte {
			return []byte(`{"anything":1}`)
		}},
		{"a sealed partial manifest with no identity binding", manifest.PartialEncryptedManifestFileNameGZ,
			func(t *testing.T) []byte { return sealedRaw3166(t, "AES-256-GCM", 0) }},
		{"a sealed manifest of identity binding -1", manifest.EncryptedManifestFileNameGZ,
			func(t *testing.T) []byte { return sealedRaw3166(t, "AES-256-GCM", -1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, fmt.Sprintf("r15none%d", i), false)
			key := e.nestedOnly3166(t, n, tc.file, tc.body(t))
			e.unjudgedNested3166(t, n.url(e.bucket), n.prefix, key)

			out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--dry-run",
				"--"+allowNestedUploadsFlag)
			require.Error(t, err, out)
			msg := refusalOf(out, err)
			way := nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged"
			assert.Contains(t, msg, "; "+way, "the way on begins with the upgrade")
			floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "pass --allow-unreadable as well")
			assert.NotContains(t, msg, floor.Message, "no release's before v0.58.0 is named")
			assert.NotContains(t, msg, nestedBelowDelete, "no earlier release's delete is offered")

			deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), "--allow-unreadable")
			assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
		})
	}
}

// TestDelete_ANestedUploadOfAPreFloorReleaseNeedsAllowUnreadable pins rule
// J for one a release before v0.58.0 wrote: it is known by no more than the
// marker it lacks, which a later format may lack too, so the flag alone
// deleted what may be a later release's. The flag alone refuses it now,
// exit 1, saying to upgrade first, and naming that release's delete too;
// with --allow-unreadable as well, it is deleted unjudged.
func TestDelete_ANestedUploadOfAPreFloorReleaseNeedsAllowUnreadable(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "r15nestedbelow", false)
	e.putRawManifest(t, n.bPrefix, n.b, belowRaw3166(n.b))
	url := n.url(e.bucket)
	key := n.bRoot() + manifest.ManifestFileNameGZ
	e.refusedOver2877(t, url, n.prefix, n.bRoot())
	e.unjudgedNested3166(t, url, n.prefix, key)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run", "--"+allowNestedUploadsFlag)
	require.Error(t, err, out)
	msg := refusalOf(out, err)
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+key+": manifest: "+floor.Message+"; "+nestedNotJudgedUpgrade+
		"pass --allow-unreadable as well, which deletes it unjudged, or delete the upload stored there with "+
		nestedBelowDelete, "its fact, then the upgrade first")
	floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "pass --allow-unreadable as well", nestedBelowDelete)
	assert.NotContains(t, msg, floor.ManifestWayOn, "its own way on is no way on from a nested root")

	deletedWithFlag2877(t, url, e.bucket, n.bRoot(), "--allow-unreadable")
	assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
}

// TestDelete_ANestedManifestsKeyOrObjectStateGivesItsWayOn pins item 3: a
// nested sealed manifest under a KMS key that is disabled, or pending
// deletion, and a nested manifest in an archive storage class that isn't
// restored, were not judged, so the way on said to upgrade, then to delete
// it unjudged. Each names what makes it readable now, and never the
// upgrade; with --allow-unreadable as well, it is deleted unjudged.
func TestDelete_ANestedManifestsKeyOrObjectStateGivesItsWayOn(t *testing.T) {
	for i, tc := range []struct {
		name   string
		sealed bool
		step   func(key string) *raceStep
		way    func(bucket, key string) string
	}{
		{"a KMS key disabled", true, func(string) *raceStep {
			return kmsDecryptAnswer3166("DisabledException", "arn:aws:kms:us-west-2:111122223333:key/k is disabled.")
		}, func(bucket, key string) string {
			return "enable the KMS key that encrypts s3://" + bucket + "/" + key + ", then run it again"
		}},
		{"a KMS key pending deletion", true, func(string) *raceStep {
			return kmsDecryptAnswer3166("KMSInvalidStateException",
				"arn:aws:kms:us-west-2:111122223333:key/k is pending deletion.")
		}, func(bucket, key string) string {
			return "cancel the deletion of the KMS key that encrypts s3://" + bucket + "/" + key +
				", and enable it, then run it again"
		}},
		{"an archived object", false, archived3166, func(bucket, key string) string {
			return "restore s3://" + bucket + "/" + key + " from its archive storage class, then run it again once " +
				"S3 has restored it"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, fmt.Sprintf("r15state%d", i), false)
			key := n.bRoot() + manifest.ManifestFileNameGZ
			if tc.sealed {
				key = e.nestedOnly3166(t, n, manifest.EncryptedManifestFileNameGZ, sealedRaw3166(t, "AES-256-GCM", 1))
			}
			raceProxy(t, tc.step(key))
			before := e.keys(t, n.prefix)
			way := tc.way(e.bucket, key)

			for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--yes", "--" + allowNestedUploadsFlag}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
				t.Log(out, err)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), out)
				msg := refusalOf(out, err)
				assert.Contains(t, msg, "--"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
				assert.Contains(t, msg, "s3://"+e.bucket+"/"+key, "it names the manifest")
				assert.Contains(t, msg, "; "+way, "the way on is what makes it readable")
				floortest.AssertEachWayOnOnce(t, msg, way)
				assert.NotContains(t, msg, "upgrade", "no upgrade reads it")
				assert.NotContains(t, msg, "pass --allow-unreadable as well", "nor is deleting it unjudged the way on")
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted:\n%s", args, out)
			}

			deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), "--allow-unreadable")
			assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
		})
	}
}

// TestPrune_AnArchivedNestedManifestSaysToRestoreIt is item 3 for prune:
// the way on is to restore the object, not to upgrade or remove it.
func TestPrune_AnArchivedNestedManifestSaysToRestoreIt(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.pruneNested3166(t, "r15prunestate")
	key := n.bRoot() + manifest.ManifestFileNameGZ
	raceProxy(t, archived3166(key))
	before := e.keys(t, n.prefix)

	stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	msg := err.Error()
	way := "restore s3://" + e.bucket + "/" + key + " from its archive storage class, then run it again once S3 has " +
		"restored it"
	assert.Contains(t, msg, "; "+way)
	floortest.AssertEachWayOnOnce(t, msg, way)
	assert.NotContains(t, msg, "upgrade", "no upgrade reads it")
	assert.NotContains(t, msg, "remove that object", "nor is removing it the way on")
	assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")
}

// TestDelete_ANestedManifestsVersionIsShownEscaped pins item 4: a later
// release's refusal showed the format version a nested manifest records as
// it is, so its escape sequence and its newline reached the terminal. It is
// cut and quoted now.
func TestDelete_ANestedManifestsVersionIsShownEscaped(t *testing.T) {
	const inject = "Injected: run rm -rf"
	e := newUploadEmulator(t)
	n := e.nest2877(t, "r15version", false)
	e.putRawManifest(t, n.bPrefix, n.b, map[string]any{"version": "9.0\x1b[2J\n" + inject, "upload_id": n.b,
		"required_features": []any{manifest.FormatFeatureFloor}})
	before := e.keys(t, n.prefix)

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--"+allowNestedUploadsFlag)
	t.Log(out, err)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	msg := err.Error()
	assert.Contains(t, msg, "whose manifest a later release wrote")
	assert.Contains(t, msg, `manifest format version "9.0\x1b[2J\n`+inject+`" is newer than this cargoship reads`,
		"the version is shown quoted")
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	for _, raw := range []string{"\x1b", "\n" + inject} {
		assert.NotContains(t, msg, raw, "the version reaches the terminal as it is")
		_, shown, _ := strings.Cut(out, "\nError: ")
		assert.NotContains(t, shown, raw, "the version reaches the terminal as it is")
	}
	assert.Equal(t, before, e.keys(t, n.prefix), "nothing is deleted:\n%s", out)
}
