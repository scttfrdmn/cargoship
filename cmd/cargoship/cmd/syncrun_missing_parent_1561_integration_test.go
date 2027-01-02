//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// fleetRoleS3 is base limited to what a fleet writer's role may read (#1561):
// a List only of a prefix the s3:ListBucket grant of the policy
// fleet.WriterIAMPolicy emits for writerPrefix allows (writerListGrant: its
// own writers/<id>/*, since the #3167 review that prefix's rooted twin,
// and since the #3251 delta review the uploads/ trees under its other
// spellings), and a Get or Head only of a key read allows (nil: none). Writes go
// through, and so does a read of the bucket's default encryption, which the
// policy grants (s3:GetEncryptionConfiguration, #3064). The emulator
// doesn't check IAM, so this is how a test gets the answers S3 gives that
// role.
func fleetRoleS3(base *s3.Client, writerPrefix string, read func(key string) bool) *s3.Client {
	return roleS3(base, writerListGrant(writerPrefix), read)
}

// writerListGrant is whether the s3:ListBucket grant of the writer policy
// fleet.WriterIAMPolicy emits for writerPrefix allows a listing of a
// prefix, as IAM's StringLike matches s3:prefix: "*" matches any run of
// characters, "/" included. A policy it can't emit or read allows none.
func writerListGrant(writerPrefix string) func(prefix *string) bool {
	none := func(*string) bool { return false }
	policy, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{Bucket: "b", DataPrefix: writerPrefix, WriteOnly: true})
	if err != nil {
		return none
	}
	var doc struct {
		Statement []struct {
			Effect    string
			Action    []string
			Condition map[string]map[string][]string
		}
	}
	if json.Unmarshal([]byte(policy), &doc) != nil {
		return none
	}
	var like []*regexp.Regexp
	for _, st := range doc.Statement { // its own listing, its rooted twin's (#3250 review), its other spellings' (#3251)
		if st.Effect != "Allow" || !slices.Contains(st.Action, "s3:ListBucket") {
			continue
		}
		if len(st.Condition) == 0 {
			return func(*string) bool { return true }
		}
		for _, v := range st.Condition["StringLike"]["s3:prefix"] {
			like = append(like, regexp.MustCompile("^"+strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(
				regexp.QuoteMeta(v))+"$"))
		}
	}
	return func(prefix *string) bool {
		if prefix == nil { // a listing with no prefix has no s3:prefix to match
			return false
		}
		return slices.ContainsFunc(like, func(re *regexp.Regexp) bool { return re.MatchString(*prefix) })
	}
}

// roleS3 is base limited to a role that may list a prefix list allows, and
// Get or Head a key read allows (nil: none), as fleetRoleS3 is.
func roleS3(base *s3.Client, list func(prefix *string) bool, read func(key string) bool) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("fleetRole", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		var denied bool
		switch params := in.Parameters.(type) {
		case *s3.ListObjectsV2Input:
			denied = !list(params.Prefix)
		case *s3.GetObjectInput:
			denied = read == nil || !read(aws.ToString(params.Key))
		case *s3.HeadObjectInput:
			denied = read == nil || !read(aws.ToString(params.Key))
		}
		if denied {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// manifestObjectsOnly is what the write-only policy lets a writer read since
// #1561, as IAM matches it: an Allow on uploads/*/NAME for each manifest
// object name, where "*" crosses "/", and a Deny on uploads/*/files/*.
func manifestObjectsOnly(writerPrefix string) func(string) bool {
	uploads := manifest.UploadsPrefix(writerPrefix)
	names := []string{
		manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName,
		manifest.PartialManifestFileNameGZ, manifest.PartialEncryptedManifestFileNameGZ,
	}
	return func(key string) bool {
		rest, ok := strings.CutPrefix(key, uploads)
		if !ok || strings.Contains(rest, "/files/") {
			return false
		}
		for _, name := range names {
			if strings.HasSuffix(rest, "/"+name) {
				return true
			}
		}
		return false
	}
}

// noDirectDecrypt is a KMS client that may generate data keys but not call
// Decrypt itself, like a write-only writer, whose kms:Decrypt is only through
// S3 (#990).
func noDirectDecrypt(c *kms.Client) *kms.Client {
	deny := middleware.InitializeMiddlewareFunc("noDirectDecrypt", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if awsmiddleware.GetOperationName(ctx) == "Decrypt" {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform kms:Decrypt"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return kms.New(c.Options(), func(o *kms.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// fleetCycleParams is a write-only fleet writer's cycle of src, under
// writers/w1 at the bucket root as a --config-url agent writes, with a
// manifest cache.
func fleetCycleParams(t *testing.T, e *uploadEmulator, src string, client *s3.Client) syncRunParams {
	t.Helper()
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	return syncRunParams{s3Client: client, bucket: e.bucket, prefix: "writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", manifestCache: store}
}

// TestRunOneSync_DeletedHeadGivesAFullVersion pins #1561. A write-only
// writer diffs against its manifest cache, since it can't read its
// manifests. When an operator deleted its HEAD with `cargoship delete`, the
// next cycle didn't see it: with nothing changed it reported no changes, so
// the dataset lost what the deleted version held, and with a change it wrote
// a version chained to the deleted one, which doesn't restore. The cycle now
// lists the cached version first (the role may list its own prefix), and when
// it is gone writes a full version in the same dataset.
func TestRunOneSync_DeletedHeadGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceNone, res.DeltaSource)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	ds, head := vs[0].DatasetID, vs[1]
	require.Equal(t, vs[0].UploadID, head.PreviousManifestID)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+head.UploadID, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)

	// Nothing changed locally, but a.txt v2 was only in the deleted version.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the cache says a.txt v2 is stored, but the version that stored it was deleted")
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	full := vs[1]
	assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the deleted one (%s)", head.UploadID)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
	assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal, "numbered after the deleted HEAD")
	assert.Len(t, full.Files, 2, "every file is uploaded again")
	assert.Equal(t, head.UploadID, full.ReplacesManifestID,
		"#1890: it records the writer's own last version, as the cache names it, though it is gone")

	// The dataset restores, with what the deleted version held.
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+p.prefix, dest, "--dataset-id", ds, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	assertFileContent(t, filepath.Join(dest, "a.txt"), "cargoship-test a, v2\n")
	assertFileContent(t, filepath.Join(dest, "b.txt"), "cargoship-test b\n")

	// And the cycle after builds on the full version again.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
}

// TestRunOneSync_CachedParentDeletedMidCycleIsRefused: the cached version is
// listed again just before the new version's manifest is written, as a
// version read from S3 is (#1506), so a delete of it while the cycle uploads
// is refused, not recorded on a deleted parent (#1561).
func TestRunOneSync_CachedParentDeletedMidCycleIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent := first.Result.UploadID

	race := newParentRace(t, e, firstDataWrite(p.prefix, parent), parentChanges[0].act(t, e, p.prefix, parent))
	p.s3Client = fleetRoleS3(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) }), "writers/w1", nil)
	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-30*time.Minute))
	res, err := runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)

	require.Error(t, err, "a cycle whose cached parent was deleted while it ran must not record a version on it")
	t.Log(err)
	assert.Contains(t, err.Error(), parent)
	if res != nil {
		assert.Equal(t, deltaSourceCache, res.DeltaSource)
	}
	e.assertRefusedCycleLeft(t, p.prefix, err, parent) // #2039

	// The next cycle finds the parent gone and uploads in full.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	assert.Empty(t, vs[0].PreviousManifestID)
	assert.Len(t, vs[0].Files, 2)
}

// TestRunOneSync_UnlistableParentWarns: a writer whose role can't even list
// its own prefix (a policy written by hand without s3:ListBucket) can't
// confirm the cached version is still stored. The cycle goes ahead on the
// cache as before, and says so for the heartbeat, with what to do (#1561).
// #3062: nor can it check how the versions stored there are encrypted
// before it starts a new dataset. With no key it goes ahead, and says that
// too, and why.
func TestRunOneSync_UnlistableParentWarns(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, writeOnlyS3(e))

	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	// A first cycle builds on nothing. #1939: a writer that can't list its
	// prefix can't tell it from a cycle whose manifest cache entry was lost,
	// so it says that it starts a new dataset, and why. #1961 review: and
	// how to grant the listing, which tells a first cycle from one that forks.
	assert.Contains(t, first.ParentWarning, "this writer can't read its manifests under s3://"+e.bucket+"/"+p.prefix+
		", and its manifest cache has no entry for this watch path, so this cycle starts a new dataset")
	assert.Contains(t, first.ParentWarning, "S3 denied this writer the listing of its prefix")
	assert.Contains(t, first.ParentWarning, "ghostship iam-policy --write-only", "it says how to grant the listing")
	assert.Contains(t, first.ParentWarning, "it couldn't check any version of the watch path stored under its prefix, s3://"+e.bucket+"/"+
		p.prefix+", for stronger encryption than its config names: S3 refused it the listing of s3://"+e.bucket+"/"+
		manifest.UploadsPrefix(p.prefix)+". It refuses only for what it can show, so it went ahead (#3001, #3062)", "#3062: and that it couldn't check")
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a parent that can't be confirmed doesn't fail the cycle")
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "nor does it make every cycle a full upload")
	assert.Equal(t, first.Result.UploadID, res.PrevUploadID)
	assert.Contains(t, res.ParentWarning, first.Result.UploadID)
	assert.Contains(t, res.ParentWarning, "ghostship iam-policy --write-only", "it says how to grant the listing")
	assert.NotContains(t, res.ParentWarning, "#3062", "it builds on its cache, so it starts no new dataset")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, first.Result.UploadID, vs[1].PreviousManifestID, "it chains to the cached version, as before")

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.NotEmpty(t, res.ParentWarning, "a cycle with no changes still couldn't confirm it")
}

// TestRunOneSync_EncryptedManifestsReadableButNotDecryptable: with the
// #1561 policy a write-only writer may GET its manifests, but its kms:Decrypt
// is only through S3, so it can't open an --encrypt-manifest one itself. That
// is the same as being refused the manifest, and the cycle diffs against its
// cache as before. Counting the KMS refusal as any other failure would fail
// every cycle of such a writer once its policy is re-minted.
func TestRunOneSync_EncryptedManifestsReadableButNotDecryptable(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}

	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a manifest the writer may read but not decrypt is a denial, not a broken dataset")
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
	assert.Equal(t, first.Result.UploadID, res.PrevUploadID)
}

// TestRunOneSync_ManifestReadPolicyDiffsAgainstS3 shows what the #1561
// policy changes for a writer whose manifests aren't encrypted: it reads them,
// so it diffs against what S3 holds, not its cache, and after its HEAD is
// deleted it builds on the version left. (This passes before the fix too:
// what it pins is the effect of the read access, which the emulator can't
// enforce; the policy itself is pinned in pkg/fleet.)
func TestRunOneSync_ManifestReadPolicyDiffsAgainstS3(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))

	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	head := res.Result.UploadID

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+head, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	touchFile(t, src, "b.txt", "cargoship-test b, v3\n", time.Now().Add(-30*time.Minute))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	assert.Equal(t, first.Result.UploadID, res.PrevUploadID, "it builds on the version left, never the deleted one")
}

// assertFileContent checks that the file at path holds want.
func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}
