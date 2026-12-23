//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// bucketKeys2734 lists every object key of the emulator's bucket.
func bucketKeys2734(t *testing.T, e *uploadEmulator) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// rootVersions2734 returns the versions synced to the bucket root, oldest
// first.
func rootVersions2734(t *testing.T, e *uploadEmulator) []*manifest.Manifest {
	t.Helper()
	var ms []*manifest.Manifest
	for _, k := range bucketKeys2734(t, e) {
		id, name, ok := strings.Cut(strings.TrimPrefix(k, "uploads/"), "/")
		if !ok || name != manifest.ManifestFileNameGZ || !strings.HasPrefix(k, "uploads/") {
			continue
		}
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, "", id)
		require.NoError(t, err)
		ms = append(ms, m)
	}
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms
}

// plantPriorKey2734 stores, as anyone who may PutObject in the bucket can, a
// version of v1's dataset at the bucket root, older than v1, whose first
// chunk's prior key (#1637) is victim: it claims format 2.0, which a writer
// before #1637 wrote, and the bucket "uploads/<its id>", and names that
// chunk "uploads/<its id>/<victim>". Its key is in the version's own root,
// and the resolution before #1637 stripped that bucket from it. It returns
// the planted version.
func (e *uploadEmulator) plantPriorKey2734(t *testing.T, v1 *manifest.Manifest, victim string) *manifest.Manifest {
	t.Helper()
	p := *v1
	p.UploadID = "20200101-0000000000002734"
	p.CreatedAt = v1.CreatedAt.Add(-time.Hour)
	p.Bucket = "uploads/" + p.UploadID
	p.Version = "2.0"
	rekey := map[string]string{}
	p.Chunks = slices.Clone(v1.Chunks)
	for i := range p.Chunks {
		k := p.Chunks[i].S3Key
		rekey[k] = strings.Replace(k, v1.UploadID, p.UploadID, 1)
		if i == 0 {
			rekey[k] = "uploads/" + p.UploadID + "/" + victim
		}
		p.Chunks[i].S3Key = rekey[k]
	}
	p.Files = slices.Clone(v1.Files)
	for i := range p.Files {
		if k, ok := rekey[p.Files[i].S3Key]; ok {
			p.Files[i].S3Key = k
		}
	}
	p.Shards = slices.Clone(v1.Shards)
	for i := range p.Shards {
		p.Shards[i].ChunkKeys = slices.Clone(p.Shards[i].ChunkKeys)
		for j, k := range p.Shards[i].ChunkKeys {
			if n, ok := rekey[k]; ok {
				p.Shards[i].ChunkKeys[j] = n
			}
		}
	}
	at := manifest.NewObjectKeys(&p, p.Prefix)
	prior, ok := at.PriorObjectKey(at.Key(p.Chunks[0].S3Key))
	require.True(t, ok, "the chunk has a prior key")
	require.Equal(t, victim, prior)
	body, err := p.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey("", p.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return &p
}

// TestPrune_RefusesAPriorKeyOutsideThePrunedRoots pins #2734. Prune deleted
// a chunk's prior key (#1637), where a writer before #1637 may have stored
// the chunk, whenever the object is at none of its other keys and no
// upload's manifest is stored in a root it is in (deletablePriors): a
// weaker rule than the one it applies to the pruned versions' own keys
// (#2662, #2732). A version planted at the bucket root that claims format
// 2.0 and the bucket "uploads/<its id>", with a chunk at
// "uploads/<its id>/<key>", has the prior key <key>, any object of the
// bucket, and prune deleted it with the version. Now a prior key outside
// the pruned versions' roots is judged as their own keys there are: prune
// refuses, exit 1, in a dry run too, with nothing changed, unless
// --allow-outside-objects, which never deletes another upload's. Where the
// chunk is at its key, the object at the prior key is another, which prune
// keeps as before, and it prunes the rest.
func TestPrune_RefusesAPriorKeyOutsideThePrunedRoots(t *testing.T) {
	const line = "cargoship-test 2734 prune ......................................\n"
	for _, tc := range []struct {
		name string
		// atKey stores the planted chunk at its key too.
		atKey bool
	}{
		{name: "the chunk at none of its keys"},
		{name: "the chunk at its key", atKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
			require.NoError(t, e.sync(t, src, ""))
			touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, ""))
			vs := rootVersions2734(t, e)
			require.Len(t, vs, 2)
			v1 := vs[0]
			require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
			const victim = "notes/2734.txt"
			e.putObject(t, victim, "cargoship-test 2734: an object of the bucket no manifest here names\n")
			planted := e.plantPriorKey2734(t, v1, victim)
			if tc.atKey {
				e.putObject(t, "uploads/"+planted.UploadID+"/"+victim, "cargoship-test 2734: the planted chunk\n")
			}
			base := "s3://" + e.bucket + "/"

			if tc.atKey {
				out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", v1.DatasetID, "--keep-last", "1",
					"--force", "--region", testRegion)
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "may be another upload's", "prune says what it kept")
				assert.Contains(t, bucketKeys2734(t, e), victim, "the object at the prior key is another, and kept")
				return
			}
			before := bucketKeys2734(t, e)
			for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
				out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", v1.DatasetID,
					"--keep-last", "1", "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+victim+", the key a release before #1637 read", "%v",
					args)
				assert.ErrorContains(t, err, planted.UploadID, "%v: the version that names it", args)
				assert.ErrorContains(t, err, "--allow-outside-objects", "%v", args)
				assert.Equal(t, before, bucketKeys2734(t, e), "%v: nothing written or deleted", args)
			}
			assert.Contains(t, bucketKeys2734(t, e), victim, "the object at the prior key survives")

			// The flag takes it, as it takes an object a pruned version names
			// in no upload's root, and the dry run says so.
			out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", v1.DatasetID, "--keep-last", "1",
				"--dry-run", "--allow-outside-objects", "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Outside: 1 object(s)")
			assert.Contains(t, out, "s3://"+e.bucket+"/"+victim)
			assert.Equal(t, before, bucketKeys2734(t, e), "a dry run changes nothing")
		})
	}
}

// plantBalancePrior2769 stores under prefix, as anyone who may PutObject
// there can, a version of v1's dataset older than v1 whose first chunk is a
// chunk a balance made, "uploads/<its id>/shard-0/chunk-rebalance-0.tar.zst",
// and that claims format 2.0 and the bucket "uploads", as a balance from
// v0.42.0 until #1637 under that bucket recorded one. Its prior key (#1637)
// is "<prefix>/<its id>/shard-0/chunk-rebalance-0.tar.zst". id is its
// upload ID. It returns the planted version and that key.
func (e *uploadEmulator) plantBalancePrior2769(t *testing.T, prefix string, v1 *manifest.Manifest,
	id string) (*manifest.Manifest, string) {
	t.Helper()
	return e.plantBalancePriorIn2769(t, prefix, v1, id, id)
}

// plantBalancePriorIn2769 is plantBalancePrior2769 with the chunk in the root
// of upload in under prefix, "uploads/<in>/shard-0/chunk-rebalance-0.tar.zst",
// whose prior key is "<prefix>/<in>/shard-0/chunk-rebalance-0.tar.zst".
func (e *uploadEmulator) plantBalancePriorIn2769(t *testing.T, prefix string, v1 *manifest.Manifest,
	id, in string) (*manifest.Manifest, string) {
	t.Helper()
	p := *v1
	p.UploadID = id
	p.CreatedAt = v1.CreatedAt.Add(-time.Hour)
	p.Bucket = "uploads"
	p.Version = "2.0"
	rel := "uploads/" + in + "/shard-0/chunk-rebalance-0.tar.zst"
	rekey := map[string]string{}
	p.Chunks = slices.Clone(v1.Chunks)
	for i := range p.Chunks {
		k := p.Chunks[i].S3Key
		rekey[k] = strings.Replace(k, v1.UploadID, p.UploadID, 1)
		if i == 0 {
			rekey[k] = rel
		}
		p.Chunks[i].S3Key = rekey[k]
	}
	p.Files = slices.Clone(v1.Files)
	for i := range p.Files {
		if k, ok := rekey[p.Files[i].S3Key]; ok {
			p.Files[i].S3Key = k
		}
	}
	p.Shards = slices.Clone(v1.Shards)
	for i := range p.Shards {
		p.Shards[i].ChunkKeys = slices.Clone(p.Shards[i].ChunkKeys)
		for j, k := range p.Shards[i].ChunkKeys {
			if n, ok := rekey[k]; ok {
				p.Shards[i].ChunkKeys[j] = n
			}
		}
	}
	at := manifest.NewObjectKeys(&p, prefix)
	prior, ok := at.PriorObjectKey(at.Key(rel))
	require.True(t, ok, "the chunk has a prior key")
	require.Equal(t, prefix+"/"+in+"/shard-0/chunk-rebalance-0.tar.zst", prior)
	body, err := p.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, p.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return &p, prior
}

// TestPrune_RefusesABalancesPriorKeyInAnotherDatasetsRoot pins #2769. #2734
// let prune delete a chunk's prior key (#1637) outside the pruned versions'
// roots where a balance before #1637 stored a chunk there (samePriorRoot):
// "<prefix>/<id>/shard-N/chunk-rebalance-M.tar.zst" for a chunk at
// "<prefix>/uploads/<id>/…". Under a prefix that ends in "/uploads", that key
// is in the root of upload <id> of the dataset one level up, and the planter
// picks <id>: a version planted under q2769/uploads named the merged chunk
// of a pruned version of the dataset at q2769, and prune deleted it, exit 0.
// Now prune refuses it, exit 1, in a dry run too, with nothing changed, as
// it refuses any other prior key outside those roots, and names the
// balance's layout. No flag deletes it, as it is in an upload root (the
// #2769 review, round 4): the operator removes it by hand once checked.
func TestPrune_RefusesABalancesPriorKeyInAnotherDatasetsRoot(t *testing.T) {
	const line = "cargoship-test 2769 prune ......................................\n"
	e := newUploadEmulator(t)
	const prefix = "q2769/uploads"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1 := ms[0]
	require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
	planted, victim := e.plantBalancePrior2769(t, prefix, v1, "20200101-0000000000002769")
	// As a chunk a balance made in the root of upload P of the dataset at
	// q2769, which that dataset's compaction names once a prune has deleted
	// P's manifest.
	e.putObject(t, victim, "cargoship-test 2769: the dataset at q2769's merged chunk\n")
	url := "s3://" + e.bucket + "/" + prefix
	before := bucketKeys2734(t, e)

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", v1.DatasetID,
			"--keep-last", "1", "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+victim+", the key a release before #1637 read", "%v", args)
		assert.ErrorContains(t, err, planted.UploadID, "%v: the version that names it", args)
		assert.ErrorContains(t, err, "A balance --execute of a release from v0.42.0 to v0.51.1", "%v: and the genuine layout", args)
		assert.ErrorContains(t, err, "--allow-outside-objects", "%v", args)
		// The #2769 review, finding 1: named as in that root, not in none.
		assert.ErrorContains(t, err, "in s3://"+e.bucket+"/q2769/uploads/"+planted.UploadID+"/, an upload root that "+
			"holds no manifest: the data of a dataset at s3://"+e.bucket+"/q2769/", "%v", args)
		assert.ErrorContains(t, err, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+victim, "%v", args)
		assert.NotContains(t, err.Error(), "in no upload's root\n", "%v", args)
		assert.Equal(t, before, bucketKeys2734(t, e), "%v: nothing written or deleted", args)
	}
	assert.Contains(t, bucketKeys2734(t, e), victim, "the other dataset's chunk survives")

	// The #2769 review, round 4: no root of q2769/uploads/ holds a
	// manifest, and --allow-outside-objects deleted the chunk there. No flag
	// deletes one in an upload root now: the run lists it as Not deleted,
	// with how to remove it by hand, and leaves it in place.
	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", v1.DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)")
	assert.Contains(t, out, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+victim)
	assert.NotContains(t, out, "Outside: ", "nothing outside is deleted")
	assert.Contains(t, bucketKeys2734(t, e), victim, "the flag leaves the other dataset's chunk in place")
}

// storedDatasetPlant2769 is the #2769 review's case: a dataset at base whose
// first version a prune compacted, so that version's root holds its data
// and no manifest, and a dataset at base/uploads, with a version planted at
// that first version's upload ID naming a chunk whose prior key is in that
// root, where the test stores the victim, as a chunk a balance made there.
type storedDatasetPlant2769 struct {
	prefix, victim string
	upper, planted *manifest.Manifest // the dataset at base's compaction, and the plant
	datasetID      string             // of the dataset at base/uploads
}

// reviewLine2769 is the line the files of storedDatasetPlant2769's datasets
// repeat.
const reviewLine2769 = "cargoship-test 2769 review .....................................\n"

func (e *uploadEmulator) storedDatasetPlant2769(t *testing.T, base string) storedDatasetPlant2769 {
	t.Helper()
	return e.plantUnder2769(t, e.compactedDataset2769(t, base), base+"/uploads", "")
}

// versions2769 returns the final manifests of the dataset at prefix alone,
// oldest first: one at a prefix above has prefix's own root in its tree.
func (e *uploadEmulator) versions2769(t *testing.T, prefix string) []*manifest.Manifest {
	t.Helper()
	var ms []*manifest.Manifest
	for _, k := range e.keys(t, prefix+"/uploads") {
		id, name, ok := strings.Cut(strings.TrimPrefix(k, prefix+"/uploads/"), "/")
		if !ok || name != manifest.ManifestFileNameGZ {
			continue
		}
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err, "manifest %s", k)
		ms = append(ms, m)
	}
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms
}

// compactedDataset2769 syncs two versions of a dataset at base and prunes
// it to one, which compacts the second, so the first's root holds its data
// and no manifest. It returns both versions, oldest first.
func (e *uploadEmulator) compactedDataset2769(t *testing.T, base string) []*manifest.Manifest {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("upper "+reviewLine2769, 6)})
	require.NoError(t, e.sync(t, src, base))
	touchFile(t, src, "b.bin", bigFile("upper b "+reviewLine2769, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, base))
	up := e.versions2769(t, base)
	require.Len(t, up, 2)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+base, "--dataset-id", up[1].DatasetID,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+up[1].UploadID, "the first version is merged into the second")
	return up
}

// restoresUpper2769 checks the dataset compactedDataset2769 stored at base
// restores in full.
func restoresUpper2769(t *testing.T, e *uploadEmulator, base string, up []*manifest.Manifest) {
	t.Helper()
	restoresAll(t, "s3://"+e.bucket+"/"+base, map[string]string{
		"a.bin": bigFile("upper "+reviewLine2769, 6),
		"b.bin": bigFile("upper b "+reviewLine2769, 6),
	}, "--dataset-id", up[1].DatasetID)
}

// plantUnder2769 syncs a dataset at prefix and plants a version of it whose
// chunk's prior key holds the victim (plantBalancePrior2769), at upload ID
// id, or, for "", the ID of up's first version, whose root then holds it.
func (e *uploadEmulator) plantUnder2769(t *testing.T, up []*manifest.Manifest, prefix,
	id string) storedDatasetPlant2769 {
	t.Helper()
	const line = reviewLine2769
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.versions2769(t, prefix)
	require.Len(t, ms, 2)
	require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
	if id == "" {
		id = up[0].UploadID
	}
	planted, victim := e.plantBalancePrior2769(t, prefix, ms[0], id)
	root := manifest.UploadKey(up[0].Prefix, up[0].UploadID, "")
	require.True(t, strings.HasPrefix(victim, root), "%s is in the compacted version's root, %s", victim, root)
	e.putObject(t, victim, "cargoship-test 2769: the compacted dataset's merged chunk\n")
	return storedDatasetPlant2769{prefix: prefix, victim: victim, upper: up[1], planted: planted,
		datasetID: ms[0].DatasetID}
}

// TestPrune_NamesAPriorKeyInAStoredDatasetsRootAsItsData pins the #2769
// review, finding 1: the refusal of the plant above named the victim "in no
// upload's root", which --allow-outside-objects deletes, though it is in
// the root of a version of the dataset one level up that a prune compacted,
// whose compaction is stored in another root of the same tree. Now it names
// that root and that dataset, and says no flag deletes it.
func TestPrune_NamesAPriorKeyInAStoredDatasetsRootAsItsData(t *testing.T) {
	e := newUploadEmulator(t)
	c := e.storedDatasetPlant2769(t, "q2769s")
	url := "s3://" + e.bucket + "/" + c.prefix
	before := bucketKeys2734(t, e)
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", c.datasetID,
			"--keep-last", "1", "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+c.victim+", the key a release before #1637 read", "%v", args)
		assert.ErrorContains(t, err, "in s3://"+e.bucket+"/q2769s/uploads/"+c.planted.UploadID+"/, an upload root "+
			"that holds no manifest: the data of a dataset at s3://"+e.bucket+"/q2769s/", "%v", args)
		assert.ErrorContains(t, err, "which no flag deletes", "%v", args)
		assert.Equal(t, before, bucketKeys2734(t, e), "%v: nothing written or deleted", args)
	}
}

// TestPrune_TheFlagKeepsAPriorKeyInAStoredDatasetsRoot pins the #2769
// review, finding 2: the run the refusal points to. With
// --allow-outside-objects, the plant's prior key in the root of a version of
// the dataset one level up that a prune compacted is that dataset's data,
// as its compaction is stored in another root of the tree: the dry run names
// it as Not deleted, in that root, and the prune leaves it in place. Before,
// the flag deleted it as an object in no upload's root.
func TestPrune_TheFlagKeepsAPriorKeyInAStoredDatasetsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	c := e.storedDatasetPlant2769(t, "q2769f")
	url := "s3://" + e.bucket + "/" + c.prefix
	root := "s3://" + e.bucket + "/q2769f/uploads/" + c.planted.UploadID + "/"

	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--dry-run", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)", "the victim is kept")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+c.victim, "and named")
	assert.Contains(t, out, "in "+root+", an upload root that holds no manifest: the data of a dataset at s3://"+
		e.bucket+"/q2769f/", "in its root")
	assert.NotContains(t, out, "Outside: ", "nothing outside is deleted")

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted", "the run says what it kept")
	assert.Contains(t, bucketKeys2734(t, e), c.victim, "the dataset at q2769f's chunk survives")
	restoresAll(t, "s3://"+e.bucket+"/q2769f", map[string]string{
		"a.bin": bigFile("upper "+reviewLine2769, 6),
		"b.bin": bigFile("upper b "+reviewLine2769, 6),
	}, "--dataset-id", c.upper.DatasetID)
}

// TestPrune_TheFlagKeepsAPriorKeyInAnOuterStoredDatasetsRoot pins the #2769
// review, round 2, finding 1: of the upload roots a key is in, only the
// deepest one's tree was asked whether a manifest is stored there. A
// dataset at q2769n/uploads/<P>/uploads, P a version of the dataset at
// q2769n that a prune compacted, plants a chunk whose prior key is in the
// root of its own upload X there, and in P's root too. With
// --allow-outside-objects the prune deleted it: no root of
// q2769n/uploads/<P>/uploads/ holds a manifest, and q2769n/uploads/, where
// the compaction is, wasn't asked. Now every tree is, and the victim is
// kept, and the dataset at q2769n restores.
func TestPrune_TheFlagKeepsAPriorKeyInAnOuterStoredDatasetsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const base = "q2769n"
	up := e.compactedDataset2769(t, base)
	prefix := manifest.UploadKey(base, up[0].UploadID, "uploads")
	c := e.plantUnder2769(t, up, prefix, "20200101-0000000000027732")
	url := "s3://" + e.bucket + "/" + c.prefix
	root := "s3://" + e.bucket + "/" + manifest.UploadKey(base, up[0].UploadID, "")

	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--dry-run", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)", "the victim is kept")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+c.victim, "and named")
	assert.True(t, strings.HasPrefix(c.victim, strings.TrimPrefix(root, "s3://"+e.bucket+"/")),
		"the victim is in the outer dataset's root too")
	assert.Contains(t, out, "an upload root that holds no manifest", "in an upload root")
	assert.Contains(t, out, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+c.victim)
	assert.NotContains(t, out, "Outside: ", "nothing outside is deleted")

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, bucketKeys2734(t, e), c.victim, "the dataset at q2769n's chunk survives")
	restoresUpper2769(t, e, base, up)
}

// TestPrune_TheFlagKeepsAnObjectInAStoredDatasetsTwinRoot pins the #2769
// review, round 2, finding 2: an object at a key in the pre-#1012 spelling
// of a root, q2769t//uploads/<P>/, P a version of the dataset at q2769t
// that a prune compacted, had only q2769t//uploads/ listed, while that
// dataset's manifests are in q2769t/uploads/. A version planted at the
// bucket root, which names any key by its full key, named it, and
// --allow-outside-objects deleted it. Now both spellings of the tree are
// listed, and the object is kept, and the dataset at q2769t restores.
func TestPrune_TheFlagKeepsAnObjectInAStoredDatasetsTwinRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const base = "q2769t"
	up := e.compactedDataset2769(t, base)
	victim := base + "//uploads/" + up[0].UploadID + "/shard-0/chunk-0.tar.zst"
	e.putObject(t, victim, "cargoship-test 2769: the compacted dataset's chunk, at its pre-#1012 key\n")
	v1, _ := e.datasetOf2662(t, "")
	e.plantKey2662(t, "", v1, victim)
	url := "s3://" + e.bucket

	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", v1.DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--dry-run", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)", "the victim is kept")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+victim, "and named")
	assert.NotContains(t, out, "Outside: ", "nothing outside is deleted")

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", v1.DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, bucketKeys2734(t, e), victim, "the dataset at q2769t's chunk survives")
	restoresUpper2769(t, e, base, up)
}

// TestPrune_TheFlagKeepsAnObjectInARootedDatasetsRoot pins the #2769 review,
// round 3, finding 1: a release before v0.44.0 stored a dataset at s3://b//x
// under /x/uploads/, and its sync's, for s3://b//x/, under /x//uploads/,
// while a release since stores such a dataset's objects without the slash,
// as a balance or a resume does (rootedTwin). The dataset at q2769r is
// compacted and its manifests moved to /q2769r/uploads/, its data left at
// the keys without the slash, and the #2769 plant under q2769r/uploads names
// a chunk whose prior key is in the root of the version it compacted. Only
// q2769r/uploads/ and q2769r//uploads/ were listed with that tree, so no
// root held a manifest, and --allow-outside-objects deleted it. Now the
// rooted spellings are listed too, and the object is kept, as is the
// dataset's manifest.
func TestPrune_TheFlagKeepsAnObjectInARootedDatasetsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const base = "q2769r"
	up := e.compactedDataset2769(t, base)
	var live []string
	for _, k := range e.keys(t, base+"/uploads") {
		if manifest.IsManifestObjectName(k[strings.LastIndex(k, "/")+1:]) {
			e.rootObject(t, k)
			live = append(live, "/"+k)
		}
	}
	require.Contains(t, live, "/"+manifest.UploadKey(base, up[1].UploadID, manifest.ManifestFileNameGZ))
	c := e.plantUnder2769(t, up, base+"/uploads", "")
	url := "s3://" + e.bucket + "/" + c.prefix

	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--dry-run", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)", "the victim is kept")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+c.victim, "and named")
	assert.Contains(t, out, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+c.victim)
	assert.NotContains(t, out, "Outside: ", "nothing outside is deleted")

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", c.datasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	keys := bucketKeys2734(t, e)
	assert.Contains(t, keys, c.victim, "the dataset at q2769r's chunk survives")
	for _, k := range live {
		assert.Contains(t, keys, k, "as do its manifests")
	}
}

// TestPrune_SaysHowToRemoveABalancesChunkAStoredDatasetKeeps pins the #2769
// review, round 3, finding 2, as round 4 settled it: under the prefix
// "uploads", a balance of a release from v0.42.0 to v0.51.1 stored a chunk
// at its prior key, "uploads/<id>/shard-N/chunk-rebalance-M.tar.zst", in an
// upload root of the bucket root's uploads/ tree, which no flag deletes in,
// though the refusal said --allow-outside-objects deletes such chunks with
// the versions. It says now that they are removed by hand once checked, and
// how, and so does the flagged dry run, which lists the chunk as Not
// deleted; the prune keeps it, whether or not a dataset is stored at the
// bucket root.
func TestPrune_SaysHowToRemoveABalancesChunkAStoredDatasetKeeps(t *testing.T) {
	const line = "cargoship-test 2769 by hand ....................................\n"
	e := newUploadEmulator(t)
	const prefix = "uploads"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.versions2769(t, prefix)
	require.Len(t, ms, 2)
	require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
	_, chunk := e.plantBalancePrior2769(t, prefix, ms[0], "20200101-0000000000027692")
	e.putObject(t, chunk, "cargoship-test 2769: a balance's chunk at its prior key\n")
	url := "s3://" + e.bucket + "/" + prefix
	byHand := "remove it by hand: aws s3 rm s3://" + e.bucket + "/" + chunk

	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ms[0].DatasetID, "--keep-last", "1",
		"--dry-run", "--region", testRegion)
	t.Log(out)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "Under the prefix \"uploads\", that key is in an upload root, uploads/<id>/, so no "+
		"flag deletes such a chunk")
	assert.NotContains(t, err.Error(), "except where a manifest is stored")
	assert.ErrorContains(t, err, byHand)

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ms[0].DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--dry-run", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)", "the chunk is kept")
	assert.Contains(t, out, byHand)

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ms[0].DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, bucketKeys2734(t, e), chunk, "the chunk is left for the operator")
}

// TestPrune_AnOutsideKeyNotStoredAsksNoTree pins the #2769 review, round 3,
// finding 3: the tree an object outside the pruned roots is in was listed,
// in every spelling, before a HEAD showed whether S3 stores the object. A
// LIST of the outer tree that S3 refused then refused the prune over a key
// that holds nothing, which v0.54.0 never did. The plant under
// q2769h/uploads names a chunk whose prior key, in q2769h/uploads/, holds
// nothing, and S3 refuses a LIST of q2769h/uploads/: the prune goes on, as
// v0.54.0 did, and asked no such LIST.
func TestPrune_AnOutsideKeyNotStoredAsksNoTree(t *testing.T) {
	const line = "cargoship-test 2769 unstored .....................................\n"
	e := newUploadEmulator(t)
	const prefix = "q2769h/uploads"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.versions2769(t, prefix)
	require.Len(t, ms, 2)
	require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
	planted, prior := e.plantBalancePrior2769(t, prefix, ms[0], "20200101-0000000000027693")
	require.NotContains(t, bucketKeys2734(t, e), prior, "the prior key holds nothing")
	var denied atomic.Int32
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
		q := r.URL.Query()
		if r.Method != http.MethodGet || q.Get("list-type") != "2" || !slices.Contains([]string{"q2769h/uploads/",
			"q2769h//uploads/", "/q2769h/uploads/", "/q2769h//uploads/"}, q.Get("prefix")) {
			return false
		}
		denied.Add(1)
		return true
	}})
	url := "s3://" + e.bucket + "/" + prefix

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", ms[0].DatasetID,
			"--keep-last", "1", "--region", testRegion}, args...)...)
		t.Log(out)
		require.NoError(t, err, "%v:\n%s", args, out)
	}
	assert.Zero(t, denied.Load(), "no tree is listed for a key that holds nothing")
	assert.NotContains(t, bucketKeys2734(t, e), manifest.UploadKey(prefix, planted.UploadID, manifest.ManifestFileNameGZ),
		"the planted version is pruned")
}

// TestPrune_TheFlagListsNoTreeAnObjectIsIn pins the #2769 review, round 4,
// finding 2: with the prior key stored, --allow-outside-objects listed every
// spelling of the tree it is in, and a LIST S3 refused, as under a policy
// scoped to q2769g/*, which refuses /q2769g/uploads/, aborted a prune v0.54.0
// ran. No flag deletes an object in an upload root now, so no tree is
// listed: the prune goes on, keeps it, and says how to remove it by hand.
func TestPrune_TheFlagListsNoTreeAnObjectIsIn(t *testing.T) {
	const line = "cargoship-test 2769 scoped .......................................\n"
	e := newUploadEmulator(t)
	const prefix = "q2769g/uploads"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.versions2769(t, prefix)
	require.Len(t, ms, 2)
	require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
	_, prior := e.plantBalancePrior2769(t, prefix, ms[0], "20200101-0000000000027694")
	e.putObject(t, prior, "cargoship-test 2769: an object in an upload root of q2769g\n")
	var denied atomic.Int32
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
		q := r.URL.Query()
		if r.Method != http.MethodGet || q.Get("list-type") != "2" || !slices.Contains([]string{"q2769g/uploads/",
			"q2769g//uploads/", "/q2769g/uploads/", "/q2769g//uploads/"}, q.Get("prefix")) {
			return false
		}
		denied.Add(1)
		return true
	}})
	url := "s3://" + e.bucket + "/" + prefix

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", ms[0].DatasetID,
			"--keep-last", "1", "--allow-outside-objects", "--region", testRegion}, args...)...)
		t.Log(out)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "Not deleted: 1 object(s)", "%v", args)
		assert.Contains(t, out, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+prior, "%v", args)
	}
	assert.Zero(t, denied.Load(), "no tree is listed")
	assert.Contains(t, bucketKeys2734(t, e), prior, "the object is left for the operator")
}

// TestPrune_KeepsAChunkWhosePriorKeyIsInAnotherUploadRoot pins the #2769
// review, round 4, fix 2: the containment checks judged an object by its key
// alone, while the prune deletes it at every key it is stored at. A version
// planted under q2769o/uploads names a balanced chunk in the root of upload
// P there, which holds nothing, so the chunk was taken for a compacted
// ancestor's and deleted at each of its keys, flag or not, exit 0. Its prior
// key, q2769o/uploads/P/…, is in the root of the version P of the dataset at
// q2769o that a prune compacted, whose data it is. Now an object stored at
// another key in another upload root is kept: the prune refuses without the
// flag, with nothing changed, and with it leaves the object in place, and
// the dataset at q2769o restores.
func TestPrune_KeepsAChunkWhosePriorKeyIsInAnotherUploadRoot(t *testing.T) {
	const line = "cargoship-test 2769 another key ................................\n"
	e := newUploadEmulator(t)
	const base = "q2769o"
	up := e.compactedDataset2769(t, base)
	const prefix = base + "/uploads"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.versions2769(t, prefix)
	require.Len(t, ms, 2)
	require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
	planted, prior := e.plantBalancePriorIn2769(t, prefix, ms[0], "20200101-0000000000027695", up[0].UploadID)
	require.Equal(t, manifest.UploadKey(base, up[0].UploadID, "shard-0/chunk-rebalance-0.tar.zst"), prior,
		"the prior key is in the compacted version's root")
	e.putObject(t, prior, "cargoship-test 2769: the compacted dataset's chunk\n")
	url := "s3://" + e.bucket + "/" + prefix
	before := bucketKeys2734(t, e)

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", ms[0].DatasetID,
			"--keep-last", "1", "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+prior, "%v", args)
		assert.ErrorContains(t, err, planted.UploadID, "%v: the version that names it", args)
		assert.ErrorContains(t, err, "an upload root that holds no manifest", "%v", args)
		assert.Equal(t, before, bucketKeys2734(t, e), "%v: nothing written or deleted", args)
	}
	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ms[0].DatasetID, "--keep-last", "1",
		"--allow-outside-objects", "--force", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not deleted: 1 object(s)")
	assert.Contains(t, out, "remove it by hand: aws s3 rm s3://"+e.bucket+"/"+prior)
	assert.Contains(t, bucketKeys2734(t, e), prior, "the dataset at q2769o's chunk survives")
	restoresUpper2769(t, e, base, up)
}

// TestPrune_KeepsARootedUploadsChunkAPlantNames pins the #2769 review, round
// 5, finding 1. Round 4's fix 1 took /p/uploads/<id>/ and /p//uploads/<id>/
// as a pruned version's own root, so an object there skipped containment. A
// release before v0.44.0 stored upload X of s3://b//p under /p/uploads/X/,
// its manifest too. Here a version of the dataset at p is planted at
// p/uploads/X/, recording the prefix /p and naming X's objects there, or at
// another ID: X's objects are kept, flag or not, and X restores.
//
// It passed at 38cf26c9b too, as prune never reaches such a key: the plant
// at X is held rooted, X's objects being under /p/uploads/X/, so
// refuseRootedPrune refuses the prune, and one at another ID is read without
// the slash (manifest.HeldRootedAt), so it names none of them.
// TestPrunedOutside pins the roots themselves, and failed at 38cf26c9b.
func TestPrune_KeepsARootedUploadsChunkAPlantNames(t *testing.T) {
	for _, at := range []string{"X", "another ID"} {
		t.Run(at, func(t *testing.T) { keepsARootedUploadsChunk2769(t, at == "X") })
	}
}

func keepsARootedUploadsChunk2769(t *testing.T, atX bool) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "q2769x"
	want := map[string]string{"a.txt": "cargoship-test 2769 rooted a\n", "b/c.txt": "cargoship-test 2769 rooted c\n"}
	_, err := e.upload(t, writeSourceTree(t, want), prefix, "--direct-upload=false")
	require.NoError(t, err)
	x := e.newUploadID(t, prefix)
	e.rootUpload(t, prefix, x)
	xm, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, x)
	require.NoError(t, err)
	require.Equal(t, "/"+prefix, xm.Prefix, "X records the rooted prefix")
	e.rootObject(t, manifest.UploadKey(prefix, x, manifest.ManifestFileNameGZ))
	genuine := e.keys(t, "/"+prefix)
	require.NotEmpty(t, genuine)
	require.Empty(t, e.keys(t, prefix), "all of X is under /"+prefix+"/uploads/"+x+"/")

	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"d.txt": "cargoship-test 2769 d\n"}), prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	v := ms[0]
	require.Positive(t, v.VersionOrdinal)

	// The plant: X's manifest, at X's current location, as a version of the
	// dataset at prefix below v, recording /prefix and naming X's objects.
	planted := *xm
	if !atX {
		planted.UploadID, err = manifest.NewUploadID(time.Now())
		require.NoError(t, err)
	}
	planted.DatasetID = v.DatasetID
	planted.VersionOrdinal = v.VersionOrdinal - 1
	planted.PreviousManifestID = ""
	planted.SyncType = manifest.SyncTypeFull
	planted.CreatedAt = v.CreatedAt.Add(-time.Hour)
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, planted.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)

	// The plant's files are in no kept version: the drop is allowed, so
	// that what is judged is where its objects are.
	for _, args := range [][]string{{"--dry-run"}, nil, {"--allow-outside-objects"}} {
		out, err := e.prune2614(t, prefix, v.DatasetID, append(args, "--allow-dropping-files")...)
		t.Logf("%v: %v\n%s", args, err, out)
		assert.Equal(t, genuine, e.keys(t, "/"+prefix), "%v: X's objects under /%s/uploads/%s/ are kept", args, prefix, x)
	}
	dest := t.TempDir()
	url := "s3://" + e.bucket + "//" + prefix + "/uploads/" + x
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, "restore %s:\n%s", url, out)
	for rel, body := range want {
		got, err := os.ReadFile(findRestored(t, dest, path.Base(rel)))
		require.NoError(t, err, url)
		assert.Equal(t, body, string(got), rel)
	}
}

// TestPrune_GoesOnWhereAChunkAtItsKeyKeepsItsPriorKey pins the #2769 review,
// round 6, finding 2, with finding 1's layout. Round 4's fix 2 HEADed each
// key of an object in a pruned root that holds no manifest that is in
// another upload root, and kept and refused it over one S3 stores, without
// the check deletablePriors makes: a prior key is deleted only when none of
// the chunk's other keys holds it. So an object at a compacted ancestor's
// prior key had every prune without the flag exit 1, with the chunk intact at
// its own key, where v0.54.0 neither deleted nor refused. Now such a prior key
// is left to deletablePriors, which keeps it, and the prune goes on, flag or
// not: the object at the prior key is kept, and the one at the chunk's own
// key deleted (finding 1).
func TestPrune_GoesOnWhereAChunkAtItsKeyKeepsItsPriorKey(t *testing.T) {
	const line = "cargoship-test 2769 own key ....................................\n"
	for _, flag := range []bool{false, true} {
		t.Run(map[bool]string{false: "without the flag", true: "with --allow-outside-objects"}[flag], func(t *testing.T) {
			e := newUploadEmulator(t)
			const base = "q2769k"
			up := e.compactedDataset2769(t, base)
			const prefix = base + "/uploads"
			src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
			require.NoError(t, e.sync(t, src, prefix))
			touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, prefix))
			ms := e.versions2769(t, prefix)
			require.Len(t, ms, 2)
			require.NotEmpty(t, ms[0].Chunks, "v1 must be chunked")
			planted, prior := e.plantBalancePriorIn2769(t, prefix, ms[0], "20200101-0000000000027696", up[0].UploadID)
			own := manifest.UploadKey(prefix, up[0].UploadID, "shard-0/chunk-rebalance-0.tar.zst")
			e.putObject(t, own, "cargoship-test 2769: the planted version's chunk at its own key\n")
			e.putObject(t, prior, "cargoship-test 2769: an object at the chunk's prior key\n")
			url := "s3://" + e.bucket + "/" + prefix
			var args []string
			if flag {
				args = []string{"--allow-outside-objects"}
			}

			for _, run := range []string{"--dry-run", "--force"} {
				out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", ms[0].DatasetID,
					"--keep-last", "1", run, "--region", testRegion}, args...)...)
				t.Log(out)
				require.NoError(t, err, "%s: the chunk is at its key, so its prior key isn't deleted:\n%s", run, out)
				assert.NotContains(t, out, "Not deleted", run)
				assert.NotContains(t, out, "aws s3 rm", run)
			}
			keys := bucketKeys2734(t, e)
			assert.Contains(t, keys, prior, "the object at the prior key is kept")
			assert.NotContains(t, keys, own, "the planted version %s's chunk at its own key is deleted", planted.UploadID)
			restoresUpper2769(t, e, base, up)
		})
	}
}
