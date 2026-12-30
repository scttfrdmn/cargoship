package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// Keys as S3 reports them: a HEAD shows a key ARN, the AWS managed key's too.
const (
	customer3001 = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	another3001  = "arn:aws:kms:us-east-1:111122223333:key/5678abcd-12ab-34cd-56ef-1234567890ab"
	awsS3ARN3001 = "arn:aws:kms:us-east-1:111122223333:key/0a5b3c1d-0000-4000-8000-00000000a053"
)

// prefix3001 is a writer's prefix as its role sees it: the keys it lists,
// newest last, unless sameTime stores them all in the same second, what a
// HEAD of each answers, what a read of each upload's plaintext manifest
// gives, and the bucket's default encryption.
type prefix3001 struct {
	keys     []string
	sameTime bool
	sse      map[string]string // key -> KMS key a HEAD reports; "" for SSE-S3
	// written is when a HEAD reports each object stored; the zero time,
	// before v0.44.0, when CargoShip stored a plaintext manifest outside
	// KMS, unless it is set.
	written   time.Time
	headErr   map[string]error
	listErr   map[string]error // by the prefix listed
	headed    []string
	manifests map[string]*manifest.Manifest // by upload ID
	readErr   map[string]error
	reads     []string
	// The bucket's default: SSE-KMS when defaultKMS, under defaultKey or,
	// when that is "", the AWS managed key; SSE-S3 otherwise.
	defaultKey  string
	defaultKMS  bool
	defaultErr  error
	defaultRead int
}

func (f *prefix3001) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if err := f.listErr[aws.ToString(in.Prefix)]; err != nil {
		return nil, err
	}
	out := &s3.ListObjectsV2Output{}
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	for i, k := range f.keys {
		if f.sameTime {
			i = 0
		}
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k),
				LastModified: aws.Time(base.Add(time.Duration(i) * time.Minute))})
		}
	}
	return out, nil
}

func (f *prefix3001) HeadObject(_ context.Context, in *s3.HeadObjectInput,
	_ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	f.headed = append(f.headed, k)
	if err := f.headErr[k]; err != nil {
		return nil, err
	}
	if key := f.sse[k]; key != "" {
		return &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key),
			LastModified: aws.Time(f.written)}, nil
	}
	return &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAes256, LastModified: aws.Time(f.written)}, nil
}

// GetObject is never called: the fake reads a manifest with read.
func (f *prefix3001) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("prefix3001 reads manifests with read")
}

func (f *prefix3001) GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput,
	...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error) {
	f.defaultRead++
	if f.defaultErr != nil {
		return nil, f.defaultErr
	}
	d := &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256}
	if f.defaultKMS {
		d = &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms}
		if f.defaultKey != "" {
			d.KMSMasterKeyID = aws.String(f.defaultKey)
		}
	}
	return &s3.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
		Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: d}}}}, nil
}

// read is the fake's plaintextReader: it reads the first plaintext manifest
// of upload id it lists.
func (f *prefix3001) read(_ context.Context, id string) (*manifest.Manifest, string, error) {
	f.reads = append(f.reads, id)
	if err := f.readErr[id]; err != nil {
		return nil, "", err
	}
	m := f.manifests[id]
	for _, k := range f.keys {
		if base := k[strings.LastIndex(k, "/")+1:]; m != nil && strings.Contains(k, "/"+id+"/") &&
			(base == manifest.ManifestFileNameGZ || base == manifest.ManifestFileName) {
			return m, k, nil
		}
	}
	return nil, "", &types.NoSuchKey{}
}

func upload3001(id, name string) string {
	return manifest.UploadsPrefix("writers/w1") + id + "/" + name
}

var denied3001 = &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}

// S3's answer to a GET of an object under a KMS key that is disabled, or
// pending deletion: KMS's code, prefixed, with KMS's message. KMS words a key
// state as the developer guide's "Key states of AWS KMS keys" table does:
// "<key ARN> is disabled", "<key ARN> is pending deletion (or pending replica
// deletion)", the latter under KMSInvalidStateException or, for a
// cryptographic operation, DisabledException. The SDK passes the message
// through (types.KMSInvalidStateException.Message).
var (
	disabled3001 = &smithy.GenericAPIError{Code: "KMS.DisabledException", Message: customer3001 + " is disabled."}
	pending3001  = keyState3001(customer3001 + " is pending deletion.")
)

// keyState3001 is S3's KMS.KMSInvalidStateException with KMS's message msg.
func keyState3001(msg string) error {
	return &smithy.GenericAPIError{Code: "KMS.KMSInvalidStateException", Message: msg}
}

// since3001 is a time after v0.44.0, since when CargoShip has stored the
// plaintext manifest of data under a KMS key under a KMS key too.
var since3001 = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

// version3001 is upload id's manifest, a version of the watch path src
// stored under the key its config named, key, "" for none.
func version3001(id, src, key string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, SourcePath: src}
	if key != "" {
		m.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}
	}
	return m
}

// watchPath3001 is a watch path, and the source path its manifests record.
func watchPath3001(t *testing.T) (dir, recorded string) {
	t.Helper()
	dir = t.TempDir()
	root, err := manifest.DirectoryRoot(dir)
	require.NoError(t, err)
	return dir, root.Resolved
}

// TestJudgePrefix pins what a writer's prefix shows of a watch path whose
// cycle would start a new dataset (#3001, review round 3): the uploads are
// taken newest first, an encrypted manifest before any version of the watch
// path is decisive, the watch path's newest version, read, after every
// encrypted one is, a version of another watch path is passed over, and a
// manifest the writer can't read is counted.
func TestJudgePrefix(t *testing.T) {
	dir, src := watchPath3001(t)
	other := src + "-other"
	sealed, older := upload3001("u2", manifest.EncryptedManifestFileNameGZ), upload3001("u1", manifest.EncryptedManifestFileNameGZ)
	plain, plainOlder := upload3001("u3", manifest.ManifestFileNameGZ), upload3001("u1", manifest.ManifestFileNameGZ)
	chunk := upload3001("u2", "shard-0/chunk-0.tar.zst")
	legacy := manifest.UploadsPrefixes("writers/w1")[1]
	for _, tc := range []struct {
		name        string
		f           *prefix3001
		key         string
		sealed      string // the upload judged sealed
		sealedKey   string
		own         string // the upload judged own
		unread      int
		unlisted    []string
		blind       bool // #3062: it sees nothing of how the versions are stored
		wantErr     string
		downgrade   bool // the error is a manifest not trusted
		notHeadRead bool // nothing is read or HEADed
	}{
		{name: "nothing stored", f: &prefix3001{}, notHeadRead: true},
		{name: "an encrypted manifest, with the key S3 reports", key: "alias/aws/s3",
			f:      &prefix3001{keys: []string{older, chunk, sealed}, sse: map[string]string{sealed: customer3001}},
			sealed: "u2", sealedKey: customer3001},
		{name: "an encrypted manifest whose HEAD S3 refuses", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed}, headErr: map[string]error{sealed: denied3001}}, sealed: "u2"},
		{name: "the watch path's version after an encrypted manifest", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: awsS3ARN3001},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, own: "u3"},
		{name: "another watch path's version after an encrypted manifest", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", other, "alias/aws/s3")}}, sealed: "u2"},
		{name: "the watch path's version before an encrypted manifest", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plainOlder, sealed},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "alias/aws/s3")}}, sealed: "u2"},
		{name: "the watch path's newest version is decisive", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{older, plainOlder, plain}, manifests: map[string]*manifest.Manifest{
				"u1": version3001("u1", src, customer3001), "u3": version3001("u3", src, "alias/aws/s3")}}, own: "u3"},
		{name: "a manifest it can't read, after an encrypted one", key: "alias/aws/s3",
			f:      &prefix3001{keys: []string{sealed, plain}, readErr: map[string]error{"u3": denied3001}},
			sealed: "u2", unread: 1},
		{name: "a manifest it can't read, after the watch path's version",
			f: &prefix3001{keys: []string{plainOlder, plain}, readErr: map[string]error{"u3": denied3001},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "")}}, own: "u1", unread: 1},
		{name: "a manifest it can't read, for a customer managed key", key: customer3001,
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": denied3001}}},
		// #3001 review, round 4, item 2: KMS refuses a key only a customer
		// managed key is in, so the manifest is as unread as one refused.
		{name: "a manifest under a disabled key", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": disabled3001}}, unread: 1},
		{name: "a manifest under a key pending deletion, for no key",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": pending3001}}, unread: 1},
		{name: "a manifest under a disabled key, for a customer managed key", key: customer3001,
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": disabled3001}}},
		// Round 5, item 3: KMSInvalidStateException is also a custom key
		// store that is disconnected, or a multi-Region replica still being
		// created or updated, which may be readable minutes later. Only a
		// key pending deletion is counted.
		{name: "a manifest under a key pending deletion, as DisabledException", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": &smithy.GenericAPIError{
				Code: "KMS.DisabledException", Message: customer3001 + " is pending deletion."}}}, unread: 1},
		{name: "a manifest under a replica key pending deletion", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{
				"u3": keyState3001(customer3001 + " is pending replica deletion.")}}, unread: 1},
		{name: "a manifest under a key pending deletion, as the emulator words it", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
				`the KMS key "1234abcd-12ab-34cd-56ef-1234567890ab" is in state "PendingDeletion", which this ` +
					"operation does not permit")}}, unread: 1},
		{name: "a manifest under a key whose custom key store is disconnected", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
				customer3001 + " is unavailable: its custom key store cks-1234567890abcdef0 is disconnected.")}},
			wantErr: "read the manifest of upload u3, s3://b/" + plain + ": api error KMS.KMSInvalidStateException"},
		{name: "a manifest under a replica key being created", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
				`the KMS key "mrk-1234abcd12ab34cd56ef1234567890ab" is in state "Creating", which this operation ` +
					"does not permit")}},
			wantErr: "is in state \"Creating\""},
		{name: "a manifest under a replica key being updated", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
				customer3001 + " is updating.")}}, wantErr: "is updating"},
		{name: "a key not pending deletion", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
				customer3001 + " is not pending deletion.")}}, wantErr: "is not pending deletion"},
		// Item 3: a manifest is judged only when it is stored as CargoShip
		// stores it (manifest.CheckWrittenManifest).
		{name: "the watch path's version, recording a KMS key, stored outside KMS", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, written: since3001,
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}},
			downgrade: true, wantErr: "upload u3's plaintext manifest s3://b/" + plain + ", the newest version of the " +
				"watch path that this writer can read, records its data stored with SSE-KMS under alias/aws/s3, but is " +
				"stored with SSE-S3"},
		// Round 5, item 2: another watch path's is passed over, not refused.
		{name: "another watch path's version, recording a KMS key, stored outside KMS", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, written: since3001,
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", other, customer3001)}}, sealed: "u2"},
		{name: "another watch path's version stored outside KMS, after the watch path's", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plainOlder, plain}, written: since3001, sse: map[string]string{plainOlder: awsS3ARN3001},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "alias/aws/s3"),
					"u3": version3001("u3", other, customer3001)}}, own: "u1"},
		{name: "a version recording an encrypted manifest, with none stored", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, written: since3001, manifests: map[string]*manifest.Manifest{
				"u3": {UploadID: "u3", SourcePath: src, Encryption: &manifest.EncryptionMetadata{Enabled: true,
					DataKMSKeyID: customer3001, ManifestEncrypted: true}}}},
			downgrade: true, wantErr: "upload u3 was written with an encrypted manifest, but s3://b holds only a plaintext one"},
		{name: "the watch path's version stored outside KMS before v0.44.0", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, own: "u3"},
		{name: "the watch path's version under a KMS key", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, written: since3001, sse: map[string]string{plain: awsS3ARN3001},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, own: "u3"},
		{name: "the watch path's version whose HEAD S3 refuses", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, written: since3001, headErr: map[string]error{plain: denied3001},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, own: "u3"},
		{name: "the watch path's version whose HEAD failed", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, written: since3001, headErr: map[string]error{plain: errors.New("timeout")},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}},
			wantErr: "HEAD s3://b/" + plain + ": timeout"},
		{name: "a manifest deleted since the listing", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{sealed, plain}, readErr: map[string]error{"u3": &types.NoSuchKey{}}}, sealed: "u2"},
		{name: "a manifest whose read failed", key: "alias/aws/s3",
			f:       &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": errors.New("timeout")}},
			wantErr: "read the manifest of upload u3, s3://b/" + plain + ": timeout"},
		{name: "an encrypted and a plaintext manifest in the same second", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain, sealed}, sameTime: true,
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, sealed: "u2"},
		{name: "an upload with both manifests", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{upload3001("u3", manifest.EncryptedManifestFileNameGZ), plain},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}, sealed: "u3"},
		{name: "the legacy layout refused, the other shows an encrypted manifest", key: "alias/aws/s3",
			f:      &prefix3001{keys: []string{sealed}, listErr: map[string]error{legacy: denied3001}},
			sealed: "u2", unlisted: []string{legacy}},
		{name: "the current layout refused, the legacy one shows the watch path's version", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{legacy + "u5/" + manifest.ManifestFileNameGZ},
				listErr:   map[string]error{manifest.UploadsPrefix("writers/w1"): denied3001},
				manifests: map[string]*manifest.Manifest{"u5": version3001("u5", src, "alias/aws/s3")}},
			own: "u5", unlisted: []string{manifest.UploadsPrefix("writers/w1")}},
		{name: "every layout refused", key: "alias/aws/s3", notHeadRead: true,
			f: &prefix3001{keys: []string{sealed}, listErr: map[string]error{legacy: denied3001,
				manifest.UploadsPrefix("writers/w1"): denied3001}},
			unlisted: []string{manifest.UploadsPrefix("writers/w1"), legacy}, blind: true},
		// #3062: a role that may list its prefix but read none of its
		// manifests, as one made before v0.51.0, sees nothing either.
		{name: "every manifest refused", key: "alias/aws/s3",
			f:      &prefix3001{keys: []string{plainOlder, plain}, readErr: map[string]error{"u1": denied3001, "u3": denied3001}},
			unread: 2, blind: true},
		{name: "every manifest refused, for no key",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": denied3001}}, unread: 1, blind: true},
		{name: "every manifest refused, and the legacy layout", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": denied3001},
				listErr: map[string]error{legacy: denied3001}},
			unread: 1, unlisted: []string{legacy}, blind: true},
		// #3081 review, item 1: a manifest of another watch path, which a
		// copy or a plant can store, shows nothing of this one's.
		{name: "one manifest refused, another watch path's read", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plainOlder, plain}, readErr: map[string]error{"u3": denied3001},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", other, "alias/aws/s3")}},
			unread: 1, blind: true},
		{name: "one manifest refused, another watch path's untrusted one read", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plainOlder, plain}, written: since3001, readErr: map[string]error{"u3": denied3001},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", other, customer3001)}},
			unread: 1, blind: true},
		// Item 2: a layout it may not list may hold the watch path's versions.
		{name: "the legacy layout refused, nothing in the other", key: "alias/aws/s3",
			f: &prefix3001{listErr: map[string]error{legacy: denied3001}}, unlisted: []string{legacy}, blind: true},
		{name: "the legacy layout refused, another watch path's version in the other", key: "alias/aws/s3",
			f: &prefix3001{keys: []string{plain}, listErr: map[string]error{legacy: denied3001},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", other, "alias/aws/s3")}},
			unlisted: []string{legacy}, blind: true},
		{name: "a manifest refused, for a customer managed key, and nothing else", key: customer3001,
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": denied3001}}},
		{name: "the listing failed", key: "alias/aws/s3",
			f:       &prefix3001{listErr: map[string]error{manifest.UploadsPrefix("writers/w1"): errors.New("throttled")}},
			wantErr: "list s3://b/writers/w1/uploads/: throttled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: dir}
			j, err := judgePrefix(context.Background(), tc.f, tc.f.read, p, tc.key)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Equal(t, tc.downgrade, errors.Is(err, manifest.ErrManifestDowngrade), "not trusted: %v", err)
				assert.NotContains(t, err.Error(), "store its objects again", "round 5, item 1: no advice that trusts it")
				return
			}
			require.NoError(t, err)
			var gotSealed, gotOwn string
			if j.sealed != nil {
				gotSealed = j.sealed.id
			}
			if j.own != nil {
				gotOwn = j.own.UploadID
				assert.Equal(t, gotOwn, j.ownAt.id)
			}
			assert.Equal(t, tc.sealed, gotSealed, "sealed")
			assert.Equal(t, tc.sealedKey, j.sealedKey)
			assert.Equal(t, tc.own, gotOwn, "own")
			assert.Equal(t, tc.unread, j.unread, "unread")
			assert.Equal(t, tc.unlisted, j.unlisted, "unlisted")
			assert.Equal(t, tc.blind, j.blind, "blind")
			if tc.notHeadRead {
				assert.Empty(t, tc.f.headed)
				assert.Empty(t, tc.f.reads)
			}
			assert.Zero(t, tc.f.defaultRead, "judging doesn't read the bucket's default")
		})
	}
}

// TestRefuseNewDatasetDowngrade pins when a cycle that starts a new dataset
// is refused, and what it says (#3001).
func TestRefuseNewDatasetDowngrade(t *testing.T) {
	dir, src := watchPath3001(t)
	sealed := upload3001("u2", manifest.EncryptedManifestFileNameGZ)
	plain := upload3001("u3", manifest.ManifestFileNameGZ)
	newDataset := previousManifestResolution{newDataset: "its manifest cache has no entry for this watch path"}
	params := func(key string, seals bool) syncRunParams {
		return syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: dir,
			enc: syncEncryption{kmsKeyID: key, encryptManifest: seals}}
	}
	ctx := context.Background()

	t.Run("not a new dataset, or the config's encryption is no weaker", func(t *testing.T) {
		for _, tc := range []struct {
			p    syncRunParams
			prev previousManifestResolution
		}{
			{params("", false), previousManifestResolution{}},
			{params("", false), previousManifestResolution{newDataset: "x", manifest: &manifest.Manifest{}}},
			{params("", false), previousManifestResolution{newDataset: "x", identity: &manifest.Manifest{}}},
			{params(customer3001, true), newDataset},
			{params(another3001, true), newDataset},
		} {
			f := &prefix3001{keys: []string{sealed}}
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, tc.p, tc.prev)
			require.NoError(t, err)
			assert.Empty(t, w)
			assert.Empty(t, f.headed, "nothing is looked at")
		}
		w, err := refuseNewDatasetDowngrade(ctx, params("", false), newDataset)
		require.NoError(t, err, "no S3 client, nothing to look at")
		assert.Empty(t, w)
	})

	for _, tc := range []struct {
		name, key string
		seals     bool
		says      []string
		notSays   []string
	}{
		{name: "encrypt_manifest dropped", key: customer3001,
			says:    []string{"write a plaintext manifest", "Set encrypt_manifest: true in the signed config again (--encrypt-manifest in flag mode), to keep"},
			notSays: []string{"s3_config.kms_key_id", "default encryption", "AWS managed key"}},
		{name: "the key dropped", says: []string{"write a plaintext manifest", "the bucket's default encryption",
			"Set encrypt_manifest: true and s3_config.kms_key_id in the signed config again (--encrypt-manifest and " +
				"--kms-key-id in flag mode), with the customer managed key the versions stored before are under (S3 reports " +
				customer3001 + ")"}},
		{name: "the AWS managed key", key: "alias/aws/s3", says: []string{"alias/aws/s3, the AWS managed key"}},
		{name: "the AWS managed key with encrypt_manifest", key: "alias/aws/s3", seals: true,
			says:    []string{"alias/aws/s3, the AWS managed key", "Set s3_config.kms_key_id in the signed config again"},
			notSays: []string{"plaintext manifest"}},
	} {
		t.Run("an encrypted manifest: "+tc.name, func(t *testing.T) {
			f := &prefix3001{keys: []string{sealed}, sse: map[string]string{sealed: customer3001}}
			_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params(tc.key, tc.seals), newDataset)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			for _, s := range append(tc.says, "its manifest cache has no entry for this watch path",
				"Its listing shows that upload u2 stored an encrypted manifest, s3://b/"+sealed+", which S3 reports "+
					"stored under KMS key "+customer3001+", and it can read no version of the watch path stored after it, "+
					"so that may be the watch path's newest version. This cycle would",
				"publish the current one", "drop_encryption: true") {
				assert.Contains(t, err.Error(), s)
			}
			for _, s := range tc.notSays {
				assert.NotContains(t, err.Error(), s)
			}

			p := params(tc.key, tc.seals)
			p.dropEncryption = true
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
			require.NoError(t, err, "drop_encryption says it is meant")
			assert.Equal(t, "drop_encryption is set on this watch path, so this cycle started a new dataset with a full "+
				"version, with weaker encryption than upload u2, stored under the prefix with an encrypted manifest. The "+
				"versions stored there stay as they are, and the new dataset doesn't build on them (#3001)", w)
		})
	}

	t.Run("an encrypted manifest after the watch path's version", func(t *testing.T) {
		older := upload3001("u1", manifest.ManifestFileNameGZ)
		f := &prefix3001{keys: []string{older, sealed},
			manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "alias/aws/s3")}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upload u2 stored an encrypted manifest, s3://b/"+sealed+", and it can read no "+
			"version of the watch path stored after it")
		assert.Equal(t, []string{sealed}, f.headed, "it reads nothing older than the encrypted manifest")
		assert.Empty(t, f.reads)
	})

	// The watch path's newest version, after every encrypted manifest, is
	// judged by the encryption it records, as refuseWeakerEncryption judges
	// the version a cycle builds on.
	for _, tc := range []struct {
		name     string
		recorded string // the key the version's manifest records
		head     string // the key S3 reports its manifest object under
		key      string // the config's
		refused  []string
	}{
		{name: "the AWS managed key, still", recorded: "alias/aws/s3", head: awsS3ARN3001, key: "alias/aws/s3"},
		{name: "no key, still", key: ""},
		{name: "no key, to the AWS managed key", key: "alias/aws/s3"},
		{name: "a customer key, to another", recorded: customer3001, head: customer3001, key: another3001},
		{name: "a customer key, to the AWS managed key", recorded: customer3001, head: customer3001, key: "alias/aws/s3",
			refused: []string{"stored its data under KMS key " + customer3001 + ", and this write would store it under " +
				"alias/aws/s3, the AWS managed key"}},
		{name: "a customer key S3 doesn't show, to the AWS managed key", recorded: "alias/backups", head: customer3001,
			key: "alias/aws/s3", refused: []string{"records that its data is under a KMS key other than the AWS managed key",
				"The key its manifest records isn't named"}},
		{name: "a key ARN, to the AWS managed key", recorded: awsS3ARN3001, head: awsS3ARN3001, key: "alias/aws/s3",
			refused: []string{"stored its data under KMS key " + awsS3ARN3001}},
	} {
		t.Run("the watch path's version: "+tc.name, func(t *testing.T) {
			f := &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: tc.head},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, tc.recorded)}}
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params(tc.key, false), newDataset)
			if tc.refused == nil {
				require.NoError(t, err, "a deliberate move, stored before, is what the watch path holds now")
				assert.Empty(t, w)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			for _, s := range append(tc.refused, "upload u3, the newest version of the watch path that this writer can "+
				"read under its prefix, s3://b/"+plain+", stored after every encrypted manifest there,",
				"its manifest cache has no entry for this watch path", "drop_encryption: true", "publish the current one") {
				assert.Contains(t, err.Error(), s)
			}
			p := params(tc.key, false)
			p.dropEncryption = true
			w, err = refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
			require.NoError(t, err)
			assert.Contains(t, w, "with weaker encryption than upload u3")
		})
	}

	// A config with no key over a version under one: the bucket's default
	// clears it only when the writer can show it is a customer managed key.
	for _, tc := range []struct {
		name    string
		f       func(*prefix3001)
		refused string
	}{
		{name: "the key itself, by its ARN", f: func(f *prefix3001) { f.defaultKMS, f.defaultKey = true, customer3001 }},
		{name: "the key itself, as S3 reports it", f: func(f *prefix3001) {
			f.defaultKMS, f.defaultKey = true, "1234abcd-12ab-34cd-56ef-1234567890ab"
		}},
		{name: "an alias outside alias/aws/", f: func(f *prefix3001) { f.defaultKMS, f.defaultKey = true, "alias/backups" }},
		{name: "an alias ARN outside alias/aws/", f: func(f *prefix3001) {
			f.defaultKMS, f.defaultKey = true, "arn:aws:kms:us-east-1:111122223333:alias/backups"
		}},
		{name: "the key ARN of aws/s3", f: func(f *prefix3001) { f.defaultKMS, f.defaultKey = true, awsS3ARN3001 },
			refused: "which S3 reports as SSE-KMS under " + awsS3ARN3001 + ", and this writer can't show that that is a " +
				"customer managed key"},
		{name: "the AWS managed key", f: func(f *prefix3001) { f.defaultKMS = true },
			refused: "which S3 reports as SSE-KMS under the AWS managed key alias/aws/s3"},
		{name: "SSE-S3", f: func(*prefix3001) {}, refused: "which S3 reports as SSE-S3"},
		{name: "unreadable", f: func(f *prefix3001) { f.defaultErr = denied3001 },
			refused: "this writer couldn't read the default encryption of bucket b, which takes " +
				"s3:GetEncryptionConfiguration"},
		// #3064: the writer policy grants that read since v0.57.0, so a
		// denial names the policy that grants it.
		{name: "denied to a policy from before v0.57.0", f: func(f *prefix3001) { f.defaultErr = denied3001 },
			refused: "A writer policy that ghostship init or iam-policy made before v0.57.0 doesn't grant " +
				"s3:GetEncryptionConfiguration: give this writer the one 'cargoship ghostship iam-policy' emits now " +
				"(with --write-only for one ghostship init made) (#3064)."},
	} {
		t.Run("a bucket default: "+tc.name, func(t *testing.T) {
			f := &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: customer3001},
				manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, customer3001)}}
			tc.f(f)
			_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("", false), newDataset)
			assert.Equal(t, 1, f.defaultRead)
			if tc.refused == "" {
				require.NoError(t, err, "the cycle's data goes under a customer managed key too")
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "stored its data under KMS key "+customer3001)
			assert.Contains(t, err.Error(), tc.refused)
			if tc.f != nil && f.defaultErr == nil {
				assert.NotContains(t, err.Error(), "#3064", "the writer read the default")
			}
		})
	}
	t.Run("a bucket default that couldn't be read for another reason (#3064)", func(t *testing.T) {
		f := &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: customer3001},
			defaultErr: errors.New("connection reset"),
			manifests:  map[string]*manifest.Manifest{"u3": version3001("u3", src, customer3001)}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("", false), newDataset)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "couldn't read the default encryption of bucket b")
		assert.NotContains(t, err.Error(), "#3064", "no policy is to blame")
	})
	t.Run("a bucket default under the AWS managed key, over a version under it", func(t *testing.T) {
		f := &prefix3001{keys: []string{plain}, defaultKMS: true,
			manifests: map[string]*manifest.Manifest{"u3": version3001("u3", src, "alias/aws/s3")}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("", false), newDataset)
		require.NoError(t, err, "the same key")
	})

	t.Run("what it couldn't look at is in the heartbeat", func(t *testing.T) {
		older := upload3001("u1", manifest.ManifestFileNameGZ)
		legacy := manifest.UploadsPrefixes("writers/w1")[1]
		f := &prefix3001{keys: []string{older, plain, upload3001("u4", manifest.ManifestFileNameGZ)},
			readErr: map[string]error{"u3": denied3001, "u4": denied3001}, listErr: map[string]error{legacy: denied3001},
			manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "")}}
		for _, drop := range []bool{false, true} {
			p := params("alias/aws/s3", false)
			p.dropEncryption = drop
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
			require.NoError(t, err, "it refuses only for what it can show")
			assert.Equal(t, "this cycle starts a new dataset of the watch path, and it couldn't check every version "+
				"stored under its prefix, s3://b/writers/w1, for stronger encryption than its config names: S3 refused "+
				"this writer the plaintext manifests of 2 uploads stored there, after upload u1, the newest version of the "+
				"watch path it could read, and S3 refused it the listing of s3://b/"+legacy+". It refuses only for what "+
				"it can show, so it went ahead (#3001, #3062). A version there under a customer managed key, or with an "+
				"encrypted manifest, when this cycle's version has neither, is one this cycle stored weaker encryption "+
				"beside: aws s3api head-object, as a principal that may, shows the key its manifest is under", w)
			assert.NotContains(t, w, "iam-policy", "#1939's warning names no command")
		}
		one := &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": denied3001}}
		w, err := refuseNewDatasetDowngradeOn(ctx, one, one.read, params("", false), newDataset)
		require.NoError(t, err)
		assert.Contains(t, w, "S3 refused this writer the plaintext manifest of 1 upload stored there. It refuses")
	})

	// #3001 review, round 4, item 2: a failure that stays, as a manifest that
	// can't be parsed does, refused every cycle with no way past it named.
	for _, tc := range []struct {
		name, says string
		f          *prefix3001
	}{
		{name: "a listing", says: "throttled",
			f: &prefix3001{listErr: map[string]error{manifest.UploadsPrefix("writers/w1"): errors.New("throttled")}}},
		{name: "a manifest that can't be parsed", says: "could not be parsed: unexpected EOF",
			f: &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": errors.New("manifest s3://b/" + plain +
				" exists but could not be parsed: unexpected EOF")}}},
	} {
		t.Run("a check that fails refuses the cycle, but for drop_encryption: "+tc.name, func(t *testing.T) {
			_, err := refuseNewDatasetDowngradeOn(ctx, tc.f, tc.f.read, params("", false), newDataset)
			require.Error(t, err)
			assert.False(t, errors.Is(err, ErrUsage), "not a config problem: %v", err)
			for _, s := range []string{"refusing to start a new dataset of the watch path under s3://b/writers/w1",
				tc.says, "The next cycle checks again", "publish the current one",
				"set drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag mode)"} {
				assert.Contains(t, err.Error(), s)
			}
			p := params("", false)
			p.dropEncryption = true
			w, err := refuseNewDatasetDowngradeOn(ctx, tc.f, tc.f.read, p, newDataset)
			require.NoError(t, err, "the way past it that the refusal names")
			assert.Empty(t, w)
		})
	}

	t.Run("a manifest under a key that may be readable again refuses, but for drop_encryption", func(t *testing.T) {
		f := &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": keyState3001(
			customer3001 + " is unavailable: its custom key store cks-1234567890abcdef0 is disconnected.")}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
		require.Error(t, err, "the next cycle may read it")
		for _, s := range []string{"is disconnected", "The next cycle checks again",
			"set drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag mode)"} {
			assert.Contains(t, err.Error(), s)
		}
		p := params("alias/aws/s3", false)
		p.dropEncryption = true
		_, err = refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
		require.NoError(t, err)
	})

	t.Run("a manifest under a key KMS refuses is counted", func(t *testing.T) {
		for _, refused := range []error{disabled3001, pending3001} {
			f := &prefix3001{keys: []string{plain}, readErr: map[string]error{"u3": refused}}
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
			require.NoError(t, err, "it refuses only for what it can show")
			assert.Contains(t, w, "S3 refused this writer the plaintext manifest of 1 upload stored there. It refuses")
		}
	})

	// Item 3: a manifest stored as CargoShip doesn't store one isn't judged
	// by what it records.
	// Round 6: removing a plant that replaced the upload's encrypted
	// manifest leaves the upload with no manifest, so the next cycle judges
	// an older, maybe weaker, version: the #3001 downgrade, reached by the
	// refusal's advice. What it replaced is put back first, or, with nothing
	// to put back, it stays.
	sealedU3 := upload3001("u3", manifest.EncryptedManifestFileNameGZ)
	restore := "`aws s3api delete-object --bucket b --key " + sealedU3 + " --version-id DELETE_MARKER_VERSION_ID`"
	remove := "`aws s3api delete-object --bucket b --key " + plain + " --version-id MANIFEST_VERSION_ID`"
	for _, tc := range []struct {
		name, says string
		m          *manifest.Manifest
	}{
		{name: "one that records a KMS key, stored outside KMS", m: version3001("u3", src, "alias/aws/s3"),
			says: "upload u3's plaintext manifest s3://b/" + plain + ", the newest version of the watch path that this " +
				"writer can read, records its data stored with SSE-KMS under alias/aws/s3"},
		{name: "one that records an encrypted manifest, with none stored", m: &manifest.Manifest{UploadID: "u3",
			SourcePath: src, Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: customer3001,
				ManifestEncrypted: true}},
			says: "upload u3 was written with an encrypted manifest, but s3://b holds only a plaintext one"},
	} {
		t.Run("a manifest it doesn't trust refuses the cycle, but for drop_encryption: "+tc.name, func(t *testing.T) {
			f := &prefix3001{keys: []string{sealed, plain}, written: since3001,
				manifests: map[string]*manifest.Manifest{"u3": tc.m}}
			_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
			require.Error(t, err, "a plaintext manifest CargoShip didn't store that way")
			assert.True(t, errors.Is(err, manifest.ErrManifestDowngrade), "not trusted: %v", err)
			assert.False(t, errors.Is(err, ErrUsage), "not a config problem: %v", err)
			msg := err.Error()
			for _, s := range []string{"refusing to start a new dataset of the watch path under s3://b/writers/w1",
				"its manifest cache has no entry for this watch path", "and it doesn't trust that manifest (#3001)",
				tc.says,
				"Before you trust a plaintext manifest that isn't stored the way CargoShip stores one, find out who " +
					"stored it and how: in a bucket that keeps object versions, aws s3api list-object-versions",
				"If it isn't genuine, don't remove it until you know what it replaced",
				"`aws s3api list-object-versions --bucket b --prefix writers/w1/uploads/u3/`",
				"If its encrypted manifest, s3://b/" + sealedU3 + ", shows a delete marker over an earlier version, put " +
					"that version back first, by removing the delete marker",
				restore, remove, "The order matters",
				"Otherwise, as in a bucket that keeps no object versions, there is nothing to put back: leave it in " +
					"place, and the cycle stays refused",
				"Set drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag mode) " +
					"only if it is genuine, or if you accept what it costs",
				"beside upload u3, which may have been stronger, and puts nothing back",
				"Don't store it again under a KMS key to get past this", "publish the current one"} {
				assert.Contains(t, msg, s)
			}
			for _, s := range []string{"store its objects again", "--sse-kms-key-id", "KEY)", "aws s3 rm"} {
				assert.NotContains(t, msg, s, "no advice that trusts it, nor a removal without putting back")
			}
			// What it replaced is put back before it is removed, and the
			// next cycle judges again only after that.
			assertBefore3001(t, msg, restore, remove)
			assertBefore3001(t, msg, "If it isn't genuine, don't remove it until you know", restore)
			assertBefore3001(t, msg, restore, "the next cycle then judges the prefix again")

			p := params("alias/aws/s3", false)
			p.dropEncryption = true
			w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
			require.NoError(t, err, "the way past it that the refusal names")
			assert.Contains(t, w, "drop_encryption is set on this watch path, so this cycle started a new dataset "+
				"without judging the versions stored under its prefix, s3://b/writers/w1, and it doesn't trust the "+
				"watch path's newest version there")
			for _, s := range []string{tc.says, "aws s3api list-object-versions", restore, remove,
				"there is nothing to put back: leave it in place"} {
				assert.Contains(t, w, s)
			}
			for _, s := range []string{"store its objects again", "aws s3 rm", "the cycle stays refused",
				"the next cycle then judges the prefix again"} {
				assert.NotContains(t, w, s)
			}
			assertBefore3001(t, w, restore, remove)
		})
	}

	// Round 5, item 2: another watch path's manifest it doesn't trust is
	// passed over, and named in the heartbeat.
	t.Run("another watch path's manifest it doesn't trust is in the heartbeat", func(t *testing.T) {
		older := upload3001("u1", manifest.ManifestFileNameGZ)
		f := &prefix3001{keys: []string{older, plain}, written: since3001, sse: map[string]string{older: awsS3ARN3001},
			manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src, "alias/aws/s3"),
				"u3": version3001("u3", src+"-other", customer3001)}}
		w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
		require.NoError(t, err, "the watch path's newest version is under the config's key")
		for _, s := range []string{"the plaintext manifest of 1 upload stored there, which names another watch path, " +
			"isn't stored the way CargoShip stores one, so this writer doesn't trust what it records: upload u3, s3://b/" +
			plain, "after upload u1, the newest version of the watch path it could read",
			"Before you trust a plaintext manifest that isn't stored the way CargoShip stores one"} {
			assert.Contains(t, w, s)
		}
		assert.NotContains(t, w, "store its objects again")
	})

	t.Run("nothing stronger is stored", func(t *testing.T) {
		f := &prefix3001{}
		w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params("alias/aws/s3", false), newDataset)
		require.NoError(t, err)
		assert.Empty(t, w)
	})

	// #3062: a writer that can see nothing of how the versions under its
	// prefix are stored, as a role may that lists none of it, or one made
	// before v0.51.0 that lists it but reads none of its manifests, went
	// ahead with a config that names the AWS managed key. An older config
	// served again stored the new dataset under it, beside a dataset under a
	// customer managed key. A config with no key, or no encrypt_manifest,
	// goes ahead, and the heartbeat says it couldn't check, and why.
	legacy := manifest.UploadsPrefixes("writers/w1")[1]
	for _, tc := range []struct {
		name               string
		f                  func() *prefix3001
		why, beat, grant   string
		customerSeesSealed bool // its listing shows an encrypted manifest, all a customer managed key is weaker than
	}{
		{name: "a role that may list none of its prefix", f: func() *prefix3001 {
			return &prefix3001{keys: []string{sealed}, listErr: map[string]error{
				manifest.UploadsPrefix("writers/w1"): denied3001, legacy: denied3001}}
		},
			why:  "S3 refused it the listing of s3://b/writers/w1/uploads/ and s3://b/" + legacy,
			beat: "S3 refused it the listing of s3://b/writers/w1/uploads/ and s3://b/" + legacy,
			grant: "Its role needs s3:ListBucket on its own prefix, which covers s3://b/writers/w1/uploads/ and s3://b/" +
				legacy + ": the policy `cargoship ghostship iam-policy --write-only` prints grants it, as the one " +
				"`ghostship init --mint` attaches does"},
		// #3081 review, item 2: a layout it may not list, the other empty.
		{name: "a role that may not list one layout, the other empty", f: func() *prefix3001 {
			return &prefix3001{listErr: map[string]error{legacy: denied3001}}
		},
			why:  "S3 refused it the listing of s3://b/" + legacy,
			beat: "S3 refused it the listing of s3://b/" + legacy,
			grant: "Its role needs s3:ListBucket on its own prefix, which covers s3://b/" + legacy + ": the policy " +
				"`cargoship ghostship iam-policy --write-only` prints grants it"},
		// Item 1: another watch path's manifest it may read.
		{name: "a role that may read only another watch path's manifest", f: func() *prefix3001 {
			return &prefix3001{keys: []string{upload3001("u1", manifest.ManifestFileNameGZ), plain},
				readErr:   map[string]error{"u3": denied3001},
				manifests: map[string]*manifest.Manifest{"u1": version3001("u1", src+"-other", "")}}
		},
			why:  "S3 refused it the plaintext manifest of 1 upload stored there, and no manifest it read is the watch path's",
			beat: "S3 refused this writer the plaintext manifest of 1 upload stored there",
			grant: "S3 refuses that read to a writer policy made before v0.51.0, which has no s3:GetObject on its " +
				"manifests (#1561)",
			customerSeesSealed: true},
		{name: "a role that may read none of its manifests", f: func() *prefix3001 {
			return &prefix3001{keys: []string{upload3001("u1", manifest.ManifestFileNameGZ), plain},
				readErr: map[string]error{"u1": denied3001, "u3": denied3001}}
		},
			why:  "S3 refused it the plaintext manifests of 2 uploads stored there",
			beat: "S3 refused this writer the plaintext manifests of 2 uploads stored there",
			grant: "S3 refuses that read to a writer policy made before v0.51.0, which has no s3:GetObject on its " +
				"manifests (#1561), and to one that doesn't name the KMS key a manifest is stored under: give its role " +
				"the policy `cargoship ghostship iam-policy --write-only` prints, with --kms-key-arn for the key its " +
				"versions are stored under",
			customerSeesSealed: true},
	} {
		t.Run("a writer that sees nothing of its prefix is refused the AWS managed key, but for drop_encryption: "+
			tc.name, func(t *testing.T) {
			for _, key := range []string{"alias/aws/s3", "arn:aws:kms:us-east-1:111122223333:alias/aws/s3"} {
				f := tc.f()
				_, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params(key, false), newDataset)
				require.Error(t, err, "it can't show that nothing stronger is stored")
				assert.False(t, errors.Is(err, ErrUsage), "its role is what keeps it from checking: %v", err)
				for _, s := range []string{
					"refusing to start a new dataset of the watch path under s3://b/writers/w1 with " + key +
						", the AWS managed key", newDataset.newDataset, "it can see no version of the watch path there: " +
						tc.why + " (#3062)", tc.grant,
					"That includes a first cycle of the watch path", "the next cycle checks again", "publish the current one",
					"set drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag mode): " +
						"the cycle stores its version under the config's encryption, even beside a version stored with stronger",
				} {
					assert.Contains(t, err.Error(), s)
				}
				p := params(key, false)
				p.dropEncryption = true
				f = tc.f()
				w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
				require.NoError(t, err, "the way past it that the refusal names")
				assert.Contains(t, w, "drop_encryption is set on this watch path, so this cycle started a new dataset under "+
					key+", the AWS managed key, though it couldn't check the encryption of any version of the watch path "+
					"under its prefix, s3://b/writers/w1: "+tc.why)
			}
		})
		t.Run("a writer that sees nothing of its prefix goes ahead with no key, and says why: "+tc.name,
			func(t *testing.T) {
				configs := []syncRunParams{params("", false)}
				if !tc.customerSeesSealed {
					configs = append(configs, params(customer3001, false))
				}
				for _, p := range configs {
					f := tc.f()
					w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, p, newDataset)
					require.NoError(t, err, "a config with no key, or no encrypt_manifest, isn't refused")
					for _, s := range []string{"this cycle starts a new dataset of the watch path, and it couldn't check " +
						"any version of the watch path stored under its prefix, s3://b/writers/w1, for stronger encryption " +
						"than its config " +
						"names: " + tc.beat + ". It refuses only for what it can show, so it went ahead (#3001, #3062)",
						tc.grant} {
						assert.Contains(t, w, s)
					}
				}
				if tc.customerSeesSealed {
					f := tc.f()
					w, err := refuseNewDatasetDowngradeOn(ctx, f, f.read, params(customer3001, false), newDataset)
					require.NoError(t, err)
					assert.Empty(t, w, "it lists its prefix, so it sees any encrypted manifest stored there")
				}
			})
	}
}

// assertBefore3001 checks that s says first before then.
func assertBefore3001(t *testing.T, s, first, then string) {
	t.Helper()
	i, j := strings.Index(s, first), strings.Index(s, then)
	require.True(t, i >= 0 && j >= 0, "%q and %q are both said: %s", first, then, s)
	assert.Less(t, i, j, "%q is said before %q", first, then)
}

// TestIsCustomerAlias: an alias outside alias/aws/, which AWS keeps for its
// managed keys, names a customer managed key; a key ARN or ID shows nothing.
func TestIsCustomerAlias(t *testing.T) {
	for k, want := range map[string]bool{
		"alias/backups": true, "arn:aws:kms:us-east-1:111122223333:alias/backups": true,
		"alias/aws/s3": false, "arn:aws:kms:us-east-1:111122223333:alias/aws/s3": false, "alias/aws/ebs": false,
		"alias/": false, customer3001: false, awsS3ARN3001: false, "1234abcd-12ab-34cd-56ef-1234567890ab": false, "": false,
	} {
		assert.Equal(t, want, isCustomerAlias(k), k)
	}
}
