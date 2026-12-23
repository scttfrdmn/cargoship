//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttle_APlantedManifestClearsOnlyWhatItNames pins #2713 against the
// emulator. Upload V's manifest records p, and a chunk of V is under its
// rooted root /p/uploads/V/, as a v0.44.0-v0.51.1 resume of an upload to
// s3://b//p stored one. A manifest of another upload, A, that records "/p",
// stored there by anyone who may store objects under the prefix, cleared the
// root: a scuttle of p took the chunk for A's, closed V's entry and deleted
// V's manifest, so the chunk stayed billed with nothing naming it. Such a
// manifest clears only the objects it names now, and the scuttle refuses,
// names the chunk and deletes nothing. The review: and one that names the
// chunk by the name upload A gives it, which an upload's names make
// predictable, read as a copy there is, re-keyed to V, did the same. It
// clears an object only at the size the listing shows, as its writer
// recorded it wrote it. Round 2: no object there is read, so one in GLACIER,
// which S3 refuses a GET of, is judged as any other; and one who may list,
// HEAD or GET the chunk, or who knows its size, can record its size, which
// clears the root (the residual). #2755: the scuttle of p then deletes V's
// manifest, as before, but its record counts the chunk on V's entry, which
// stays open on it, where it closed it, which left the chunk billed with
// nothing naming it.
func TestScuttle_APlantedManifestClearsOnlyWhatItNames(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-planted-2713-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	root := "/" + prefix + "/uploads/" + id + "/"
	chunk := root + "shard-0/chunk-9.tar.zst"
	vData := "V's data"
	put := func(k, body string) {
		t.Helper()
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: strings.NewReader(body)})
		require.NoError(t, err)
	}
	put(chunk, vData)
	// The chunk is in GLACIER, not restored: each GET of it is refused, and
	// counted.
	var gets atomic.Int64
	archivedChunkGets(t, chunk, &gets)
	// byName is the chunk as upload A's manifest names it, by the name A
	// gives its first chunk of shard 0 numbered 9.
	byName := func(c manifest.ChunkEntry) []manifest.ChunkEntry {
		c.S3Key = "uploads/A/shard-0/chunk-9.tar.zst"
		return []manifest.ChunkEntry{c}
	}
	otherSum := sha256.Sum256([]byte("cargoship-test 2713 other bytes"))
	// #2713 review round 2: the way forward deletes nothing there, by a
	// scuttle of the root or by an object's key, since either can delete a
	// genuine copy of A: it says to check whose the objects are.
	check := fmt.Sprintf("Check whose the objects held under %[1]q are, and don't scuttle that root: it holds the "+
		"manifest of another upload. If %[2]q, of upload \"A\", isn't a genuine upload's manifest, delete it. "+
		"If it is, move that upload's copy out of %[1]q first, its manifest and every object it names, held or not, "+
		"to a prefix where no upload is stored: list that prefix first, to check that it is empty. Then scuttle this prefix "+
		"again", "s3://"+e.bucket+"/"+root, "s3://"+e.bucket+"/"+root+manifest.ManifestFileName)
	for _, plant := range []struct {
		name   string
		chunks []manifest.ChunkEntry
		why    string // why the chunk is held
	}{
		{name: "naming nothing", why: "which no other upload's manifest there names"},
		{name: "naming V's chunk by its name, recording no size", chunks: byName(manifest.ChunkEntry{}),
			why: "which the manifest of upload \"A\" records no size of"},
		{name: "naming V's chunk by its name, at another size",
			chunks: byName(manifest.ChunkEntry{CompressedSize: int64(len(vData)) + 1, Checksum: hex.EncodeToString(otherSum[:])}),
			why:    fmt.Sprintf("which the manifest of upload \"A\" records at %d bytes, where S3 lists %d", len(vData)+1, len(vData))},
	} {
		planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
			SourcePath: "/src", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, TotalChunks: len(plant.chunks),
			Chunks: plant.chunks}).ToJSON()
		require.NoError(t, err)
		put(root+manifest.ManifestFileName, string(planted))
		gets.Store(0)
		manifests := e.keysUnder(t, prefix, id)
		require.NotEmpty(t, manifests)
		rooted := e.keys(t, strings.TrimSuffix(root, "/"))

		for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
			out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
				args...)...)
			require.Error(t, err, "%s %v: the scuttle took V's chunk for another upload's:\n%s", plant.name, args, out)
			assert.Contains(t, err.Error(), fmt.Sprintf("upload %q, whose manifest records the prefix %q and names nothing under "+
				"its rooted roots, but objects there aren't named by the manifest of another upload "+
				"stored there (%q, of upload \"A\")", id, prefix, "s3://"+e.bucket+"/"+root+manifest.ManifestFileName), "%s %v",
				plant.name, args)
			assert.Contains(t, err.Error(), "("+strconv.Quote("s3://"+e.bucket+"/"+chunk)+", "+plant.why+")", "%s %v: it names the chunk, and why",
				plant.name, args)
			assert.Contains(t, err.Error(), "Nothing was deleted", "%s %v", plant.name, args)
			assert.Contains(t, err.Error(), check, "%s %v", plant.name, args)
			assert.NotContains(t, err.Error(), "--prefix "+shellArg(root), "%s %v: the root isn't named to scuttle", plant.name, args)
			assert.NotContains(t, err.Error(), "delete-object", "%s %v: no command deletes an object there", plant.name, args)
			assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%s %v: V's manifest is kept", plant.name, args)
			assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%s %v: and what is under the rooted root",
				plant.name, args)
			assert.Len(t, openEntriesOf(t, id), 1, "%s %v: V's entry stays open", plant.name, args)
			assert.Zero(t, gets.Load(), "%s %v: the chunk isn't read", plant.name, args)
		}
	}

	// The residual: a manifest that names the chunk at the size the listing
	// shows clears the root, whatever checksum it records, since nothing
	// there is read. #2755: V's chunk stays, billed, and V's entry stays
	// open on it.
	planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
		SourcePath: "/src", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, TotalChunks: 1,
		Chunks: byName(manifest.ChunkEntry{CompressedSize: int64(len(vData)), Checksum: hex.EncodeToString(otherSum[:])})}).ToJSON()
	require.NoError(t, err)
	put(root+manifest.ManifestFileName, string(planted))
	gets.Store(0)
	rooted := e.keys(t, strings.TrimSuffix(root, "/"))
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
			args...)...)
		require.NoError(t, err, "%v: a manifest at the chunk's size credits it:\n%s", args, out)
		assert.Zero(t, gets.Load(), "%v: the chunk isn't read", args)
		assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: nothing under the rooted root is deleted", args)
	}
	assert.Empty(t, e.keysUnder(t, prefix, id), "V's manifest is deleted")
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]cost.ListedClass{string(cargoconfig.StorageClassStandard): {Bytes: int64(len(vData)), Objects: 1}},
		mgr.ReconcileOpenSizes("s3://" + e.bucket + "/" + prefix)[id], "and its entry stays open on the chunk (#2755)")
}

// archivedChunkGets answers each GET of key as S3 answers one of a GLACIER
// object that isn't restored, 403 InvalidObjectState, and counts them in
// gets (#2713 review round 2).
func archivedChunkGets(t *testing.T, key string, gets *atomic.Int64) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, key) {
			return false
		}
		gets.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidObjectState</Code>`+
			`<Message>The operation is not valid for the object's storage class</Message>`+
			`<StorageClass>GLACIER</StorageClass><RequestId>cargoship-test-2713</RequestId></Error>`)
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}
