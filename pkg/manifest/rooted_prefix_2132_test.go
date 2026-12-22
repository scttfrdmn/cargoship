package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsRootedPrefix pins which prefixes a release before v0.44.0 recorded
// for s3://b//p and stored under (#2132): "/p", with one slash before it and
// none after. Its upload trimmed one trailing slash, so "s3://b//" left the
// bucket root. #2545: its sync trimmed none, so "s3://b//p/" left "/p/",
// whose keys are "/p//uploads/…", and so did "s3://b//p//" for upload. Each
// is stored under the prefix as recorded (TestRootedSlashUploadsPrefixes).
func TestIsRootedPrefix(t *testing.T) {
	for prefix, want := range map[string]bool{
		"/x": true, "/x/y": true, "/x//y": true, "/x/": true, "/x/y/": true, "/x//y/": true,
		"": false, "/": false, "//": false, "x": false, "x/": false, "//x": false, "x//y": false, "/x//": false,
		"//x/": false,
	} {
		assert.Equal(t, want, IsRootedPrefix(prefix), "%q", prefix)
	}
	assert.Equal(t, "/x/uploads/", rootedUploadsPrefix("x"))
	assert.Equal(t, "/x/uploads/", rootedUploadsPrefix("/x"))
	assert.Equal(t, "/x/y/uploads/", rootedUploadsPrefix("x/y/"))
	assert.Equal(t, "", rootedUploadsPrefix(""), "no release stored a bucket root that way")
	assert.Equal(t, "", rootedUploadsPrefix("/"))
}

// TestObjectKeys_ARootedPrefix pins the readers' keys for #2132. A release
// before v0.44.0 recorded the prefix "/x" for s3://b//x and stored each object
// where it joined that prefix: a chunk at "/x/" + the relative key it records,
// a direct file at the full key it records, "/x/uploads/<id>/<path>".
// ResolveObjectKey drops the leading slash, so the readers named "x/…", which
// was never written. A rooted manifest read from x is read as stored, and the
// other spelling of each key is its alternate. Read from elsewhere, a copy, it
// is re-rooted as any other manifest is.
func TestObjectKeys_ARootedPrefix(t *testing.T) {
	const chunk = "uploads/u/shard-0/chunk-0.tar.zst"
	const rebalanced = "uploads/u/shard-1/chunk-rebalance-3.tar.zst"
	for _, tc := range []struct {
		name, recorded, read, s3Key, want string
		alts                              []string
		direct                            bool
	}{
		{name: "a chunk", recorded: "/x", read: "x", s3Key: chunk, want: "/x/" + chunk, alts: []string{"x/" + chunk}},
		{name: "a chunk, read as typed", recorded: "/x", read: "/x", s3Key: chunk, want: "/x/" + chunk, alts: []string{"x/" + chunk}},
		{name: "a chunk under a nested prefix", recorded: "/x/y", read: "x/y", s3Key: chunk, want: "/x/y/" + chunk,
			alts: []string{"x/y/" + chunk}},
		{name: "a chunk balance made, which has no prior key", recorded: "/x", read: "x", s3Key: rebalanced,
			want: "/x/" + rebalanced, alts: []string{"x/" + rebalanced}},
		{name: "a direct file", recorded: "/x", read: "x", s3Key: "/x/uploads/u/a.txt", want: "/x/uploads/u/a.txt",
			alts: []string{"x/uploads/u/a.txt"}, direct: true},
		{name: "a direct file a release since v0.44.0 stored", recorded: "/x", read: "x", s3Key: "x/uploads/u/files/a.txt",
			want: "x/uploads/u/files/a.txt", alts: []string{"x//uploads/u/files/a.txt", "/x/uploads/u/files/a.txt"}, direct: true},
		{name: "a chunk read where it was copied", recorded: "/x", read: "y", s3Key: chunk, want: "y/" + chunk,
			alts: []string{"y//" + chunk}},
		{name: "a direct file read where it was copied", recorded: "/x", read: "y", s3Key: "/x/uploads/u/a.txt",
			want: "y/uploads/u/a.txt", alts: []string{"y//uploads/u/a.txt"}, direct: true},
		// As before: no other prefix is rooted.
		{name: "a normalized prefix", recorded: "x", read: "x", s3Key: chunk, want: "x/" + chunk, alts: []string{"x//" + chunk}},
		// #2545: a sync before v0.44.0 recorded "/x/" for s3://b//x/, and
		// joined the key to it, at "/x//uploads/<id>/…".
		{name: "a prefix with a trailing slash", recorded: "/x/", read: "x", s3Key: chunk, want: "/x//" + chunk,
			alts: []string{"x/" + chunk}},
		{name: "a prefix with a trailing slash, read as typed", recorded: "/x/", read: "/x/", s3Key: chunk,
			want: "/x//" + chunk, alts: []string{"x/" + chunk}},
		{name: "a chunk with a trailing slash under a nested prefix", recorded: "/x/y/", read: "x/y", s3Key: chunk,
			want: "/x/y//" + chunk, alts: []string{"x/y/" + chunk}},
		{name: "a chunk with a trailing slash a release since v0.44.0 stored", recorded: "/x/", read: "x",
			s3Key: "x/" + chunk, want: "x/" + chunk, alts: []string{"x//" + chunk, "/x//" + chunk}},
		{name: "a chunk with a trailing slash read where it was copied", recorded: "/x/", read: "y", s3Key: chunk,
			want: "y/" + chunk, alts: []string{"y//" + chunk}},
		{name: "a bucket root", recorded: "/", read: "", s3Key: chunk, want: chunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{Version: "2.2", UploadID: "u", Bucket: "b", Prefix: tc.recorded, SourcePath: "/src"}
			if tc.direct {
				m.Files = []FileEntry{{Path: "/src/a.txt", S3Key: tc.s3Key}}
			} else {
				m.TotalChunks, m.Chunks = 1, []ChunkEntry{{ID: 0, S3Key: tc.s3Key}}
				m.Files = []FileEntry{{Path: "/src/a.txt", S3Key: tc.s3Key}}
			}
			k := NewObjectKeys(m, tc.read)
			key := k.Key(tc.s3Key)
			assert.Equal(t, tc.want, key)
			assert.Equal(t, tc.alts, k.Alternates(key))
			_, prior := k.PriorObjectKey(key)
			assert.False(t, prior, "no key here is where the resolution before #1637 named it")
			assert.False(t, k.InCleanedPrefix(key))
		})
	}
}

// TestUploadOf_ARootedRoot: the read chain finds the upload whose root holds
// a rooted key (#2132), so a rooted chain's versions name their own data.
func TestUploadOf_ARootedRoot(t *testing.T) {
	for _, tc := range []struct {
		prefix, key, id string
	}{
		{"x", "x/uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "x//uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "/x/uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "/y/uploads/u/shard-0/chunk-0.tar.zst", ""},
		{"", "uploads/u/a.txt", "u"},
		{"", "/uploads/u/a.txt", "u"},
	} {
		id, ok := uploadOf(tc.prefix, tc.key)
		assert.Equal(t, tc.id, id, "%q under %q", tc.key, tc.prefix)
		assert.Equal(t, tc.id != "", ok)
	}
}

// memoryS3 is an *s3.Client that answers each GetObject from objects, by the
// exact key, and NoSuchKey for a key it doesn't hold, without a request. It
// records each key it is asked for in asked. The emulator held one body for
// two spellings of a key, such as "/x/k" and "x/k", even in a versioned
// bucket, before v0.136.0 (#2142), so a test that stores a different object
// at each reads them from here.
func memoryS3(objects map[string][]byte, asked *[]string) *s3.Client {
	serve := middleware.InitializeMiddlewareFunc("memory-s3-2132", func(_ context.Context, in middleware.InitializeInput,
		_ middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		get, ok := in.Parameters.(*s3.GetObjectInput)
		if !ok {
			return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("memoryS3 answers GetObject only, not %T", in.Parameters)
		}
		key := aws.ToString(get.Key)
		*asked = append(*asked, key)
		body, ok := objects[key]
		if !ok {
			return middleware.InitializeOutput{}, middleware.Metadata{}, &s3types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
		}
		return middleware.InitializeOutput{Result: &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)),
			ContentLength: aws.Int64(int64(len(body)))}}, middleware.Metadata{}, nil
	})
	return s3.New(s3.Options{Region: "us-east-1"}, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(serve, middleware.Before) })
	})
}

// TestDownloadFromS3WithOptions_TheCurrentLocationFirst pins the order of the
// manifest read of #2132: with a manifest at the current location and
// another at the rooted one, /x/uploads/<id>/, the current one is read, and
// the rooted location isn't asked for. The two are different objects under
// two spellings of one key, which the emulator couldn't hold before v0.136.0
// (#2142), so this reads them from memory.
func TestDownloadFromS3WithOptions_TheCurrentLocationFirst(t *testing.T) {
	const id = "20261209-2132"
	gz := func(prefix, source string) []byte {
		t.Helper()
		m := &Manifest{Version: "2.2", UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: source}
		data, err := m.ToJSON()
		require.NoError(t, err)
		out, err := gzipBytes(data)
		require.NoError(t, err)
		return out
	}
	current := UploadKey("x", id, ManifestFileNameGZ)
	rooted := "/x/uploads/" + id + "/" + ManifestFileNameGZ
	var asked []string
	client := memoryS3(map[string][]byte{current: gz("x", "/current"), rooted: gz("/x", "/rooted")}, &asked)

	m, src, err := DownloadFromS3WithOptions(context.Background(), client, nil, "b", "x", id, DownloadOptions{RootedLocation: true})
	require.NoError(t, err)
	assert.Equal(t, "/current", m.SourcePath)
	assert.Equal(t, ManifestSource{Bucket: "b", Key: current}, src)
	assert.NotContains(t, asked, rooted, "the rooted location is read only when the others hold none: %v", asked)

	// The rooted one alone is read there.
	asked = nil
	client = memoryS3(map[string][]byte{rooted: gz("/x", "/rooted")}, &asked)
	m, src, err = DownloadFromS3WithOptions(context.Background(), client, nil, "b", "x", id, DownloadOptions{RootedLocation: true})
	require.NoError(t, err)
	assert.Equal(t, "/rooted", m.SourcePath)
	assert.Equal(t, ManifestSource{Bucket: "b", Key: rooted, Rooted: true}, src)
}
