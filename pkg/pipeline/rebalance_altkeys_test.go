package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deniedS3 returns an S3 client for bucket "b" that holds objects (key →
// body) and answers a GET or HEAD of any other key 403 AccessDenied, as S3
// answers a missing key to a caller without s3:ListBucket. asked gets each
// key requested, in order.
func deniedS3(t *testing.T, objects map[string]string, asked *[]string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		*asked = append(*asked, key)
		body, ok := objects[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			}
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
}

// rootLister answers ListObjectsV2 from keys, or with err.
type rootLister struct {
	keys []string
	err  error
}

func (l rootLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestObsoleteAt: a vacated source chunk read at its prior key is deleted
// there when no upload is stored in that key's root (#1637). In the root of a
// stored upload, such as the same upload copied to the bucket root, it stays,
// and a root that can't be listed is an error.
func TestObsoleteAt(t *testing.T) {
	ctx := context.Background()
	copied := manifest.NewStoredUploads(rootLister{keys: []string{"uploads/u/" + manifest.ManifestFileNameGZ, "uploads/u/shard-0/chunk-0.tar"}}, "b")
	vacant := manifest.NewStoredUploads(rootLister{keys: []string{"uploads/u/shard-0/chunk-0.tar"}}, "b")
	unlisted := manifest.NewStoredUploads(rootLister{err: errors.New("AccessDenied")}, "b")

	ok, err := obsoleteAt(ctx, vacant, "uploads/u/shard-0/chunk-0.tar")
	require.NoError(t, err)
	assert.True(t, ok, "a prior key no upload is stored at")
	ok, err = obsoleteAt(ctx, copied, "uploads/u/shard-0/chunk-0.tar")
	require.NoError(t, err)
	assert.False(t, ok, "the bucket root's copy")
	_, err = obsoleteAt(ctx, unlisted, "uploads/u/shard-0/chunk-0.tar")
	assert.ErrorContains(t, err, "AccessDenied", "a root that can't be listed")
}

// TestChunkObject_AlternatesPastAccessDenied: balance reads a source chunk at
// its other keys when its key is NotFound or, for a caller without
// s3:ListBucket, AccessDenied (#1637): a chunk an earlier balance stored at
// its prior key was found by v0.51 for that caller, and must still be.
func TestChunkObject_AlternatesPastAccessDenied(t *testing.T) {
	const key, slashed, prior = "uploads/uploads/u/shard-0/chunk-rebalance-1.tar", "uploads//uploads/u/shard-0/chunk-rebalance-1.tar",
		"uploads/u/shard-0/chunk-rebalance-1.tar"
	alts := []string{slashed, prior}

	var asked []string
	c := deniedS3(t, map[string]string{prior: "chunk"}, &asked)
	head, found, err := headChunkObject(context.Background(), c, "b", key, alts)
	require.NoError(t, err)
	assert.Equal(t, prior, found)
	assert.EqualValues(t, 5, aws.ToInt64(head.ContentLength))
	assert.Equal(t, []string{key, slashed, prior}, asked)

	asked = nil
	out, found, err := getChunkObject(context.Background(), c, "b", key, alts)
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	assert.Equal(t, prior, found)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	assert.Equal(t, "chunk", string(body))
	assert.Equal(t, []string{key, slashed, prior}, asked)

	// At no key: the error is the 403 the chunk's key got.
	asked = nil
	_, _, err = headChunkObject(context.Background(), deniedS3(t, nil, &asked), "b", key, alts)
	require.Error(t, err)
	assert.Equal(t, []string{key, slashed, prior}, asked)
	assert.True(t, strings.HasPrefix(err.Error(), key+": "), "the error names the key: %v", err)
	assert.Contains(t, err.Error(), "StatusCode: 403")
	assert.NotContains(t, err.Error(), "not at", "the 403 is the key's, as it is")
}

// TestExecuteRebalancing_UnlistableRootStopsTheBalance: a source chunk read
// at its prior key is deleted there only when no upload is stored in that
// key's root (#1637), which takes a LIST. When the LIST fails the balance
// can't tell, so it stops before it writes anything. It used to go on and
// leave the chunk there without saying why.
func TestExecuteRebalancing_UnlistableRootStopsTheBalance(t *testing.T) {
	// The chunk's key under the prefix "uploads" is "uploads/" + rel, and rel
	// is its prior key, the only one that holds it.
	const rel = "uploads/u/shard-0/chunk-rebalance-0.tar"
	body := []byte("cargoship-test 1637 balance\n")
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(body))}))
	_, err := tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		switch {
		case r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>We encountered an internal error.</Message></Error>`)
		case r.Method == http.MethodPut:
			puts = append(puts, key)
			w.WriteHeader(http.StatusOK)
		case key == rel:
			w.Header().Set("Content-Length", strconv.Itoa(tarBuf.Len()))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(tarBuf.Bytes())
			}
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			}
		}
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})

	file := manifest.FileEntry{Path: "a.txt", Size: int64(len(body)), S3Key: rel}
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "uploads", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: rel, FileCount: 1, FilePaths: []string{"a.txt"}}},
		Files:  []manifest.FileEntry{file}, TotalChunks: 1, TotalFiles: 1,
	}
	plan := &RebalancePlan{Moves: []FileMove{{File: file, SourceShard: 0, TargetShard: 1, SourceChunk: 0}}}
	config := &RebalanceConfig{S3Client: client, Bucket: "b", Prefix: "uploads", UploadID: "u", CompressionType: "none"}

	err = executeRebalancing(context.Background(), m, plan, &RebalanceResult{}, config, "")
	require.Error(t, err, "a root that can't be listed stops the balance")
	assert.Contains(t, err.Error(), rel)
	assert.Contains(t, err.Error(), "InternalError")
	assert.Empty(t, puts, "nothing is written")
}

// TestReadElsewhere pins the #3010 review, round 3, 3: a caller that
// checked the key a chunk's manifest records before it planned learns of
// each source chunk S3 held at another key, from the HEAD that inspects it
// (InspectSourceChunks, SourceChunk.Resolved) and from the GET that reads it
// (executeRebalancing), before anything is written; its refusal stops the
// rebalance there.
func TestReadElsewhere(t *testing.T) {
	const key, prior = "uploads/uploads/u/shard-0/chunk-rebalance-0.tar", "uploads/u/shard-0/chunk-rebalance-0.tar"
	file := manifest.FileEntry{Path: "a.txt", Size: 1, S3Key: prior}
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "uploads", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: prior, FileCount: 1, FilePaths: []string{"a.txt"}}},
		Files:  []manifest.FileEntry{file}, TotalChunks: 1, TotalFiles: 1,
	}
	plan := &RebalancePlan{Moves: []FileMove{{File: file, SourceShard: 0, TargetShard: 1, SourceChunk: 0}}}

	var asked []string
	sources, err := InspectSourceChunks(context.Background(), deniedS3(t, map[string]string{prior: "chunk"}, &asked),
		"b", m, plan)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, prior, sources[0].Key, "found at its key before #1637")
	assert.Equal(t, key, sources[0].Resolved, "the key its manifest records, resolved")

	refusal := errors.New("cargoship-test 3010: another upload's")
	var calls [][2]string
	config := &RebalanceConfig{ReadElsewhere: func(_ context.Context, key, found string) error {
		calls = append(calls, [2]string{key, found})
		return refusal
	}}
	assert.ErrorIs(t, readElsewhere(context.Background(), config, sources), refusal)
	assert.Equal(t, [][2]string{{key, prior}}, calls)
	calls = nil
	assert.NoError(t, readElsewhere(context.Background(), config, []SourceChunk{{Key: key, Resolved: key}, {Key: key}}),
		"one at its key, or one not inspected, is no other key")
	assert.Empty(t, calls)
	assert.NoError(t, readElsewhere(context.Background(), &RebalanceConfig{}, sources), "unset, nothing is asked")

	// As read: S3 answers the GET at the other key, and the refusal stops
	// the rebalance before it writes anything.
	body := []byte("cargoship-test 3010 balance\n")
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(body))}))
	_, err = tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := strings.TrimPrefix(r.URL.Path, "/b/")
		switch {
		case r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>b</Name>`+
				`<KeyCount>0</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`)
		case r.Method == http.MethodPut || r.Method == http.MethodPost:
			puts = append(puts, k)
			w.WriteHeader(http.StatusOK)
		case k == prior:
			w.Header().Set("Content-Length", strconv.Itoa(tarBuf.Len()))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(tarBuf.Bytes())
			}
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code>`+
					`<Message>The specified key does not exist.</Message></Error>`)
			}
		}
	}))
	t.Cleanup(srv.Close)
	config.S3Client = s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	config.Bucket, config.Prefix, config.UploadID, config.CompressionType = "b", "uploads", "u", "none"
	m.Files[0].Size = int64(len(body))
	plan.Moves[0].File = m.Files[0]
	calls = nil
	err = executeRebalancing(context.Background(), m, plan, &RebalanceResult{}, config, "")
	assert.ErrorIs(t, err, refusal)
	assert.Equal(t, [][2]string{{key, prior}}, calls)
	assert.Empty(t, puts, "nothing is written")
}
