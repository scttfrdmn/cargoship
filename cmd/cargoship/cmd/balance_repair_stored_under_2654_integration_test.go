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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceRepair_StoresTheRepairAsItsDataIsStored pins #2654: balance
// --repair --execute stored the repaired manifest under the KMS key its
// content records, which whoever wrote that manifest chose. The guard
// judges the chain by where its data is found stored (#2614), so a
// manifest a read trusts could record another key than its data's, and the
// repair stored it under that key with the operator's credentials. Of an
// upload outside KMS, a manifest stored again by anyone who may PutObject,
// recording the dataset's key, was stored under that key, so every read
// after took it as written by someone who may use the key. Now the repair
// is stored under the key its data is found under (DataKey), or, with none
// of its data under a KMS key, as its manifest object is stored. A manifest
// that records the key its data is under is stored under it, as before.
//
// The #2840 review, 4: and as the data is stored, aws:kms:dsse and an S3
// Bucket Key included. The repair of a dataset stored so, recording its
// key, was stored as single-layer SSE-KMS with no Bucket Key.
func TestBalanceRepair_StoresTheRepairAsItsDataIsStored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		data     bool // the upload's data is under a KMS key, which its manifest object is stored under
		recorded bool // the manifest records another key than the one its object is stored under
		// sse, when not nil, is how the upload's objects are stored again:
		// as a bucket that encrypts so stores them.
		sse func(key string) manifest.StoredSSE
	}{
		{name: "data under a key, the manifest recording another", data: true, recorded: true},
		{name: "data under a key, the manifest recording it", data: true, recorded: false},
		{name: "data outside KMS, the manifest stored under a key and recording another", data: false, recorded: true},
		{name: "data dual-layer under a key, the manifest recording it", data: true, sse: func(key string) manifest.StoredSSE {
			return manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKmsDsse, KMSKeyID: key}
		}},
		{name: "data under a key with a Bucket Key, the manifest recording it", data: true,
			sse: func(key string) manifest.StoredSSE {
				return manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key, BucketKey: true}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			storedKey, other := e.newKey(t), e.newKey(t)
			const prefix = "repair2654"
			want := manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: storedKey}
			if tc.sse != nil {
				want = tc.sse(storedKey)
			}
			var m *manifest.Manifest
			if tc.data {
				m = e.keyedChunked2614(t, prefix, storedKey, 12, 2048)
				if tc.sse != nil {
					e.storeAgainAs2614(t, want, e.keys(t, prefix)...)
				}
			} else {
				m = e.chunked2641(t, prefix, 12, 2048)
			}
			var stored *manifest.StoredSSE
			if tc.data {
				stored = &want
			}
			var recorded string
			if tc.recorded {
				recorded = other
			}
			e.plantRepair2654(t, prefix, m, stored, want, recorded)

			out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
			t.Log(out)
			require.NoError(t, err, out)
			require.Contains(t, out, "Storing the repaired manifest", "the test needs a repair that is stored")
			assert.Equal(t, want, e.storedAs2614(t, manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)),
				"the repair is stored as its data, or its manifest object, is")
			got, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, m.UploadID)
			require.NoError(t, err)
			require.NotNil(t, got.RebalanceCheck, "the repair is stored")
		})
	}
}

// plantRepair2654 stores a manifest of m that names one file in a chunk
// named as a balance names one, for a repair to point back at its own
// chunk: the chunk stored as data says, or, nil, as the bucket stores
// objects by default; the manifest object as sse says; and, when recorded
// isn't "", its content recording recorded as its data's key.
func (e *uploadEmulator) plantRepair2654(t *testing.T, prefix string, m *manifest.Manifest, data *manifest.StoredSSE,
	sse manifest.StoredSSE, recorded string) {
	t.Helper()
	ctx := context.Background()
	planted := *m
	planted.Files = append([]manifest.FileEntry(nil), m.Files...)
	rebalanced := "uploads/" + m.UploadID + "/shard-1/chunk-rebalance-9.tar.zst"
	cp := &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, planted.Files[0].S3Key)),
		Key:        aws.String(prefix + "/" + rebalanced)}
	if data != nil {
		cp.ServerSideEncryption, cp.SSEKMSKeyId = data.Algorithm, aws.String(data.KMSKeyID)
		if data.BucketKey {
			cp.BucketKeyEnabled = aws.Bool(true)
		}
	}
	_, err := e.s3.CopyObject(ctx, cp)
	require.NoError(t, err)
	planted.Files[0].S3Key = rebalanced
	if recorded != "" {
		planted.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: recorded}
	}
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	in := &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)),
		Body: bytes.NewReader(body), ServerSideEncryption: sse.Algorithm, SSEKMSKeyId: aws.String(sse.KMSKeyID)}
	if sse.BucketKey {
		in.BucketKeyEnabled = aws.Bool(true)
	}
	_, err = e.s3.PutObject(ctx, in)
	require.NoError(t, err)
}

// dataHeadDeniedEndpoint2654 points the CLI at a proxy in front of the
// emulator that answers each HEAD of an upload's data, the chunks of its
// shards, with 403, as S3 answers one a role may not make. It returns how
// many it answered.
func dataHeadDeniedEndpoint2654(t *testing.T) func() int {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/shard-") {
			denied.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return func() int { return int(denied.Load()) }
}

// TestBalanceRepair_AKeyItCantShowStopsOnlyARepairItStores pins the #2840
// review, 1 and 5. How the data of a manifest recording a KMS key is stored
// was asked of the guard (DataKey), and a HEAD of it S3 refused, or that
// failed, was passed over, and the repair stored as the manifest object is,
// which says nothing of the data's key. Now that is the run's error, exit
// 1, with nothing changed. And it is asked only of a repair that is stored:
// asked before the repair, it stopped a run of a manifest with nothing to
// repair, which exits 0 as before. Round 2, 3: a dry run of a repair to
// store asks it too, and a read S3 refused is its error, as --execute's.
func TestBalanceRepair_AKeyItCantShowStopsOnlyARepairItStores(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant bool // the manifest names a file in a chunk named as a balance names one
		args  []string
		want  string
	}{
		{name: "nothing to repair", args: []string{"--repair", "--execute"}, want: "nothing to repair"},
		{name: "nothing to repair, a dry run", args: []string{"--repair"}, want: "nothing to repair"},
		{name: "a repair to store", plant: true, args: []string{"--repair", "--execute"},
			want: "and a read of how its data is stored failed"},
		{name: "a repair to store, a dry run", plant: true, args: []string{"--repair"},
			want: "and a read of how its data is stored failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			const prefix = "repair2654-denied"
			m := e.keyedChunked2614(t, prefix, key, 12, 2048)
			under := manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key}
			if tc.plant {
				e.plantRepair2654(t, prefix, m, &under, under, "")
			}
			at := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
			before, was := e.keys(t, prefix), e.objectBody(t, at)
			denied := dataHeadDeniedEndpoint2654(t)

			out, err := e.balance(t, prefix, m.UploadID, nil, tc.args...)
			t.Log(out)
			said := out
			if err != nil {
				said += err.Error()
			}
			require.Positive(t, denied(), "the test needs a HEAD of the data S3 refuses")
			if tc.plant {
				require.Error(t, err, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.Contains(t, said, "unable to repair "+m.UploadID+", so nothing was changed")
				assert.NotContains(t, said, "Storing the repaired manifest")
			} else {
				require.NoError(t, err, out)
			}
			assert.Contains(t, said, tc.want)
			assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
			assert.Equal(t, was, e.objectBody(t, at), "the manifest is as it was")
		})
	}
}

// manifestSSEHiddenEndpoint2654 points the CLI at a proxy in front of the
// emulator that answers the second HEAD of a manifest object, and each
// after, since the last call of reset, with no encryption reported: as a
// store that reports none does of the manifest stored again with the same
// bytes, which keep their ETag, between the guard's HEAD of it and the
// repair's. It returns how many it answered so.
func manifestSSEHiddenEndpoint2654(t *testing.T) (hidden func() int, reset func()) {
	t.Helper()
	return sseHiddenEndpoint(t, func(p string) bool { return strings.HasSuffix(p, "/"+manifest.ManifestFileNameGZ) })
}

// sseHiddenEndpoint is manifestSSEHiddenEndpoint2654 for the objects whose
// path match picks.
func sseHiddenEndpoint(t *testing.T, match func(path string) bool) (hidden func() int, reset func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var n int
	heads := map[string]int{}
	proxy.ModifyResponse = func(resp *http.Response) error {
		r := resp.Request
		if r.Method != http.MethodHead || !match(r.URL.Path) {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		heads[r.URL.Path]++
		if heads[r.URL.Path] > 1 {
			n++
			for _, h := range []string{"X-Amz-Server-Side-Encryption", "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id",
				"X-Amz-Server-Side-Encryption-Bucket-Key-Enabled"} {
				resp.Header.Del(h)
			}
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		}, func() {
			mu.Lock()
			defer mu.Unlock()
			clear(heads)
		}
}

// TestBalanceRepair_ADryRunSaysHowTheRepairWouldBeRefused pins the #2840
// review, round 2, 3. balance --repair without --execute didn't work out
// how the repair would be stored (repairStoredUnder), so it exited 0 where
// --execute of the same manifest refused, exit 1. A dry run says why
// --execute would be refused, and exits 1 (#2665). Of an upload outside
// KMS whose manifest object is under a key and records another, that
// object is the evidence, and S3 reports no encryption for it by the time
// the repair asks: both refuse, naming it, and nothing is changed. (The
// guard refuses such a manifest itself when its first HEAD of it finds
// it so.)
func TestBalanceRepair_ADryRunSaysHowTheRepairWouldBeRefused(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "repair2654-dry"
	m := e.chunked2641(t, prefix, 12, 2048)
	e.plantRepair2654(t, prefix, m, nil, manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key},
		other)
	at := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
	before, was := e.keys(t, prefix), e.objectBody(t, at)
	hidden, reset := manifestSSEHiddenEndpoint2654(t)
	reason := "S3 reports no encryption for s3://" + e.bucket + "/" + at

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "a dry run", args: []string{"--repair"},
			want: "⛔ This balance --repair --execute would be REFUSED: refusing to repair " + m.UploadID},
		{name: "--execute", args: []string{"--repair", "--execute"}, want: "refusing to repair " + m.UploadID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reset()
			was0 := hidden()
			out, err := e.balance(t, prefix, m.UploadID, nil, tc.args...)
			t.Log(out)
			said := out
			if err != nil {
				said += err.Error()
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			require.Greater(t, hidden(), was0, "the test needs a HEAD of the manifest that reports no encryption")
			assert.Contains(t, said, tc.want)
			assert.Contains(t, said, reason)
			assert.NotContains(t, said, "Storing the repaired manifest")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
			assert.Equal(t, was, e.objectBody(t, at), "the manifest is as it was")
		})
	}
}

// TestBalanceRepair_StoresARepairRecordingNoKeyAsItsDataIs pins #2841, (2)
// (the #2840 review, round 3, (b)): the repair of a manifest whose content records no
// KMS key was stored with no encryption asked for, as the bucket stores
// objects by default, whatever its data and its manifest object are under.
// A manifest under its data's key K that records none, which a read trusts,
// was repaired outside KMS on a bucket whose default isn't K, and every read
// after refused the dataset: a plaintext manifest over data under K. It is
// stored as its data is found stored now, as one that records a key is.
func TestBalanceRepair_StoresARepairRecordingNoKeyAsItsDataIs(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "repair2654-nokey"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	bare := *m
	bare.Encryption = nil
	under := manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key}
	e.plantRepair2654(t, prefix, &bare, &under, under, "")

	out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Storing the repaired manifest", "the test needs a repair that is stored")
	assert.Equal(t, under, e.storedAs2614(t, manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)),
		"the repair is stored as its data is")
	out, err = e.balance(t, prefix, m.UploadID, nil, "--repair")
	t.Log(out)
	require.NoError(t, err, "a read after trusts it:\n%s", out)
}

// TestBalanceRepair_ARerunRestoresTheManifestAsItWasStored pins #2841, (3).
// A rerun of balance --repair --execute of a version a repair marked, which
// has nothing to repair, removes a pre-#1012 copy of its manifest that the
// repair left, and on a store that folds the two keys' bodies, where the
// removal takes the manifest's too, stores the manifest again
// (pipeline.RemoveLegacyManifests). Of a chain a read trusts with no flag,
// that restore was stored as the manifest's content records, which whoever
// wrote it chose: a manifest under its data's key K that records none was
// restored outside KMS, and every read after refused the dataset. It is
// stored again as S3 reported it stored before the removal.
func TestBalanceRepair_ARerunRestoresTheManifestAsItWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	const prefix = "repair2841-restore"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	at := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
	legacy := prefix + "//uploads/" + m.UploadID + "/" + manifest.ManifestFileNameGZ
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy),
		Body: bytes.NewReader(e.objectBody(t, at))})
	require.NoError(t, err, "a pre-#1012 copy, stored before the manifest")
	marked := *m
	marked.Encryption = nil
	marked.RebalanceCheck = &manifest.RebalanceCheck{CheckedAt: time.Now().UTC(), CargoshipVersion: "0.54.0"}
	body, err := marked.ToJSONCompressed()
	require.NoError(t, err)
	under := manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key}
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(at),
		Body: bytes.NewReader(body), ServerSideEncryption: under.Algorithm, SSEKMSKeyId: aws.String(key)})
	require.NoError(t, err, "the manifest, marked, recording no key, under its data's")
	removed, folded := foldingSteps(m.UploadID)
	raceProxy(t, removed, folded)

	out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
	t.Log(out)
	require.NoError(t, err, out)
	require.True(t, folded.fired.Load(), "the test needs the restore: the read-back found no body\n%s", out)
	assert.Contains(t, out, "Removed the pre-#1012 manifest s3://"+e.bucket+"/"+legacy)
	assert.Equal(t, under, e.storedAs2614(t, at), "the manifest is stored again as it was")
	out, err = e.balance(t, prefix, m.UploadID, nil, "--repair")
	t.Log(out)
	require.NoError(t, err, "a read after trusts it:\n%s", out)
}

// TestBalanceRepair_ARepairRecordingNoKeyIsNeverRefusedForItsEvidence pins
// the #2847 review: how the repair of a manifest whose content records no
// KMS key is stored is worked out as best it can be, and never refuses the
// repair. v0.54.0 stored such a repair with no read of how its data is
// stored. Asked of the guard (DataKey), a HEAD of the data S3 refused
// refused the repair, exit 1, on a plain dataset, and so did data found
// stored again since the guard found it. The manifest object, which shows
// how it is stored, is the evidence then, and the repair is stored, exit 0,
// as at v0.54.0, as that object is.
func TestBalanceRepair_ARepairRecordingNoKeyIsNeverRefusedForItsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keyed bool // the upload's data and manifest object are under a KMS key
		// setup makes how the data is stored something the repair can't
		// show by it.
		setup func(t *testing.T) (asked func() int)
	}{
		{name: "its data's HEADs refused", setup: dataHeadDeniedEndpoint2654},
		{name: "its data stored again since the guard found it", keyed: true, setup: func(t *testing.T) func() int {
			hidden, _ := sseHiddenEndpoint(t, func(p string) bool { return strings.Contains(p, "/shard-") })
			return hidden
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "repair2847-nokey"
			var m *manifest.Manifest
			var data *manifest.StoredSSE
			var sse manifest.StoredSSE
			if tc.keyed {
				key := e.newKey(t)
				m = e.keyedChunked2614(t, prefix, key, 12, 2048)
				sse = manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms, KMSKeyID: key}
				data = &sse
				bare := *m
				bare.Encryption = nil
				m = &bare
			} else {
				m = e.chunked2641(t, prefix, 12, 2048)
			}
			e.plantRepair2654(t, prefix, m, data, sse, "")
			at := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
			was := e.storedAs2614(t, at)
			asked := tc.setup(t)

			out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
			t.Log(out)
			require.Positive(t, asked(), "the test needs a HEAD of the data that shows nothing")
			require.NoError(t, err, out)
			require.Contains(t, out, "Storing the repaired manifest")
			assert.Equal(t, was, e.storedAs2614(t, at), "the repair is stored as its manifest object was")
			got, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, m.UploadID)
			require.NoError(t, err)
			require.NotNil(t, got.RebalanceCheck, "the repair is stored")
		})
	}
}
