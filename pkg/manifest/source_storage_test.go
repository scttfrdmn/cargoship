package manifest

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedObject is one object in storageFakeS3.
type storedObject struct {
	enc     ObjectEncryption
	written time.Time
}

// storageFakeS3 is an S3ObjectReader over a map of objects, counting HEADs.
type storageFakeS3 struct {
	mu      sync.Mutex
	objects map[string]storedObject
	headErr map[string]error
	heads   int
	closed  int
}

func (f *storageFakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	o, ok := f.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	out := &s3.GetObjectOutput{Body: &storageBody{Reader: strings.NewReader("data"), f: f},
		ServerSideEncryption: types.ServerSideEncryption(o.enc.Algorithm), LastModified: aws.Time(o.written)}
	if o.enc.KMSKeyID != "" {
		out.SSEKMSKeyId = aws.String(o.enc.KMSKeyID)
	}
	return out, nil
}

func (f *storageFakeS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.mu.Lock()
	f.heads++
	f.mu.Unlock()
	key := aws.ToString(in.Key)
	if err := f.headErr[key]; err != nil {
		return nil, err
	}
	o, ok := f.objects[key]
	if !ok {
		return nil, &types.NotFound{}
	}
	out := &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryption(o.enc.Algorithm), LastModified: aws.Time(o.written)}
	if o.enc.KMSKeyID != "" {
		out.SSEKMSKeyId = aws.String(o.enc.KMSKeyID)
	}
	return out, nil
}

// storageBody counts the bodies closed.
type storageBody struct {
	io.Reader
	f *storageFakeS3
}

func (c *storageBody) Close() error {
	c.f.mu.Lock()
	c.f.closed++
	c.f.mu.Unlock()
	return nil
}

// TestManifestStorageGuard pins #1560: data under a KMS key read through a
// plaintext manifest is accepted only when that manifest object is stored
// under the same key, as CargoShip stores it since v0.44.0.
func TestManifestStorageGuard(t *testing.T) {
	const (
		prefix = "p"
		id     = "20261204-aaaa"
		key    = "arn:aws:kms:us-west-2:111122223333:key/data"
	)
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: key}
	otherKMS := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:444455556666:key/other"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	chunk := UploadKey(prefix, id, "shard-0/chunk-0.tar.zst")
	plain := UploadKey(prefix, id, ManifestFileNameGZ)

	tests := []struct {
		name      string
		objects   map[string]storedObject
		headErr   map[string]error
		read      string
		trust     bool
		wantRefus bool
		wantNote  string
		wantHeads int
	}{
		{name: "manifest stored under the data key",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {kms, recent}}, read: chunk, wantHeads: 3},
		{name: "manifest stored without the key, written since v0.44.0",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, read: chunk, wantRefus: true, wantHeads: 3},
		{name: "manifest stored under another key",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {otherKMS, recent}}, read: chunk, wantRefus: true, wantHeads: 3},
		{name: "manifest written before v0.44.0 is noted, not refused",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, old}}, read: chunk,
			wantNote: "before v0.44.0", wantHeads: 3},
		{name: "trusted on request",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, read: chunk, trust: true,
			wantNote: "trusted on request", wantHeads: 3},
		{name: "an encrypted manifest is not checked",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent},
				UploadKey(prefix, id, EncryptedManifestFileNameGZ): {sses3, recent}}, read: chunk, wantHeads: 1},
		{name: "data not under a KMS key reads nothing more",
			objects: map[string]storedObject{chunk: {sses3, recent}, plain: {sses3, recent}}, read: chunk, wantHeads: 0},
		{name: "a manifest at the pre-#1012 location isn't read (#3167)",
			objects: map[string]storedObject{chunk: {kms, recent}, "p//uploads/" + id + "/" + ManifestFileNameGZ: {sses3, recent}},
			read:    chunk, wantRefus: true, wantHeads: 4},
		{name: "a manifest whose storage can't be read is refused",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {kms, recent}},
			headErr: map[string]error{plain: errors.New("throttled")}, read: chunk, wantRefus: true, wantHeads: 3},
		{name: "data under no manifest is checked against the upload read",
			objects: map[string]storedObject{"p/shard-0/legacy-chunk.tar.zst": {kms, recent}, plain: {sses3, recent}},
			read:    "p/shard-0/legacy-chunk.tar.zst", wantRefus: true, wantHeads: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, failReads := range []bool{false, true} {
				f := &storageFakeS3{objects: tc.objects, headErr: tc.headErr}
				g := NewManifestStorageGuard(f, "b", prefix, id).Trust(tc.trust)
				if failReads {
					g.FailReads()
				}
				ctx := context.Background()
				var out *s3.GetObjectOutput
				var err error
				for range 2 { // the second read of the version is answered from what the first found
					out, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
				}
				assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
				if !tc.wantRefus {
					require.NoError(t, err)
					require.NotNil(t, out)
					require.NoError(t, g.Err())
					if tc.wantNote == "" {
						assert.Empty(t, g.Notes())
					} else {
						require.Len(t, g.Notes(), 1)
						assert.Contains(t, g.Notes()[0], tc.wantNote)
					}
					continue
				}
				refusal := g.Err()
				require.Error(t, refusal)
				assert.ErrorIs(t, refusal, ErrManifestDowngrade)
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, refusal, &ue)
				assert.Equal(t, id, ue.UploadID)
				if failReads {
					require.Error(t, err, "a refused read fails")
					assert.ErrorIs(t, err, ErrManifestDowngrade)
					assert.Nil(t, out)
					assert.Equal(t, 2, f.closed, "the body of a refused read is closed")
				} else {
					require.NoError(t, err, "without FailReads the read goes ahead")
					require.NotNil(t, out)
				}
			}
		})
	}
}

// TestManifestStorageGuard_EachVersionAgainstItsOwnManifest pins #1560 for a
// chain: data under uploads/<v1>/ is checked against v1's manifest, so an
// older version's planted manifest is found though the newest is encrypted.
func TestManifestStorageGuard_EachVersionAgainstItsOwnManifest(t *testing.T) {
	const prefix = "p"
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k"}
	recent := kmsManifestsSince.Add(time.Hour)
	f := &storageFakeS3{objects: map[string]storedObject{
		UploadKey(prefix, "v2", EncryptedManifestFileNameGZ): {kms, recent},
		UploadKey(prefix, "v2", "shard-0/chunk-0.tar.zst"):   {kms, recent},
		UploadKey(prefix, "v1", ManifestFileNameGZ):          {ObjectEncryption{Algorithm: "AES256"}, recent},
		UploadKey(prefix, "v1", "shard-0/chunk-0.tar.zst"):   {kms, recent},
	}}
	g := NewManifestStorageGuard(f, "b", prefix, "v2")
	ctx := context.Background()
	_, err := g.GetObject(ctx, &s3.GetObjectInput{Key: aws.String(UploadKey(prefix, "v2", "shard-0/chunk-0.tar.zst"))})
	require.NoError(t, err)
	require.NoError(t, g.Err(), "v2's manifest is encrypted")
	_, err = g.GetObject(ctx, &s3.GetObjectInput{Key: aws.String(UploadKey(prefix, "v1", "shard-0/chunk-0.tar.zst"))})
	require.NoError(t, err)
	var ue *UnauthenticatedManifestError
	require.ErrorAs(t, g.Err(), &ue)
	assert.Equal(t, "v1", ue.UploadID)
}

// TestManifestStorageGuard_CheckHead pins the check verify makes without
// --deep (#1581): it reads no data, so one HEAD of a data object shows how the
// data is stored, and a second, of the manifest object read, only when that
// data is under a KMS key.
func TestManifestStorageGuard_CheckHead(t *testing.T) {
	const (
		prefix = "p"
		id     = "20261204-bbbb"
	)
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/data"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	chunk := UploadKey(prefix, id, "shard-0/chunk-0.tar.zst")
	plain := UploadKey(prefix, id, ManifestFileNameGZ)
	plainSrc := ManifestSource{Bucket: "b", Key: plain}

	tests := []struct {
		name      string
		objects   map[string]storedObject
		headErr   map[string]error
		src       ManifestSource
		trust     bool
		wantRefus bool
		wantErr   bool
		wantNote  string
		wantHeads int
	}{
		{name: "manifest stored under the data key",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {kms, recent}}, src: plainSrc, wantHeads: 2},
		{name: "manifest stored without the key",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, src: plainSrc,
			wantRefus: true, wantHeads: 2},
		// #2562: its data stored before it, as genuine data is. Dated after
		// it, under a key it neither records nor is stored under, the data
		// was stored over, and shows nothing (storedOver).
		{name: "written before v0.44.0 is noted",
			objects: map[string]storedObject{chunk: {kms, old.Add(-time.Hour)}, plain: {sses3, old}}, src: plainSrc,
			wantNote: "before v0.44.0", wantHeads: 2},
		// #2585 review, N3: one that records no key, its data stored again
		// in place since, under a KMS key (copied without --sse once the
		// bucket's default encryption became SSE-KMS), its manifest left
		// outside KMS. It was noted. Its data is stored over now (#2562),
		// so it is refused unless --trust-plaintext-manifest is passed.
		{name: "written before v0.44.0, its data stored again since under a KMS key, is refused",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, old}}, src: plainSrc,
			wantRefus: true, wantHeads: 2},
		{name: "written before v0.44.0, its data stored again since under a KMS key, trusted on request",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, old}}, src: plainSrc, trust: true,
			wantNote: "trusted on request", wantHeads: 2},
		{name: "trusted on request",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, src: plainSrc, trust: true,
			wantNote: "trusted on request", wantHeads: 2},
		// #2397: a read dates the manifest it reads, so judging its data
		// outside KMS for being stored over since takes no HEAD of it.
		{name: "data not under a KMS key takes one HEAD",
			objects: map[string]storedObject{chunk: {sses3, recent}, plain: {sses3, recent}},
			src:     ManifestSource{Bucket: "b", Key: plain, Stored: recent}, wantHeads: 1},
		// #2300: one HEAD of its data, for the key it is sealed under, and
		// none of the manifest object.
		{name: "an encrypted manifest takes no HEAD of itself",
			objects: map[string]storedObject{chunk: {kms, recent}},
			src: ManifestSource{Bucket: "b", Key: UploadKey(prefix, id, EncryptedManifestFileNameGZ), Encrypted: true,
				KeyID: kms.KMSKeyID}, wantHeads: 1},
		{name: "a manifest whose storage can't be read is refused",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {kms, recent}},
			headErr: map[string]error{plain: errors.New("throttled")}, src: plainSrc, wantRefus: true, wantHeads: 2},
		{name: "a data object that isn't there is an error, not a refusal",
			objects: map[string]storedObject{plain: {sses3, recent}}, src: plainSrc, wantErr: true,
			wantHeads: 1}, // its one key (#3167)
		{name: "a data object that can't be read is an error, not a refusal",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}},
			headErr: map[string]error{chunk: errors.New("throttled")}, src: plainSrc, wantErr: true, wantHeads: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &storageFakeS3{objects: tc.objects, headErr: tc.headErr}
			m := &Manifest{UploadID: id, Prefix: prefix, Chunks: []ChunkEntry{{S3Key: chunk}}}
			chain := NewReadChain(prefix, []*Manifest{m}, map[string]ManifestSource{id: tc.src})
			g := NewManifestStorageGuard(f, "b", prefix, id).Chain(chain).Trust(tc.trust)
			err := g.CheckHead(context.Background())
			assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
			switch {
			case tc.wantRefus:
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.ErrorIs(t, g.Err(), ErrManifestDowngrade)
			case tc.wantErr:
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
				assert.NoError(t, g.Err())
			default:
				require.NoError(t, err)
				require.NoError(t, g.Err())
			}
			if tc.wantNote == "" {
				assert.Empty(t, g.Notes())
				return
			}
			require.Len(t, g.Notes(), 1)
			assert.Contains(t, g.Notes()[0], tc.wantNote)
		})
	}
}

// TestObjectEncryption_String says how an object is stored.
func TestObjectEncryption_String(t *testing.T) {
	for enc, want := range map[ObjectEncryption]string{
		{Algorithm: "aws:kms", KMSKeyID: "k"}: "with SSE-KMS under k",
		{Algorithm: "aws:kms:dsse"}:           "with SSE-KMS under the AWS managed key",
		{Algorithm: "AES256"}:                 "with SSE-S3 (AES256), not under a KMS key",
		{}:                                    "with no server-side encryption reported",
		{Algorithm: "aws:fsx"}:                "with aws:fsx, not under a KMS key",
	} {
		assert.Equal(t, want, enc.String())
	}
	assert.True(t, ObjectEncryption{Algorithm: "aws:kms:dsse"}.KMS())
	assert.False(t, ObjectEncryption{Algorithm: "AES256"}.KMS())
}
