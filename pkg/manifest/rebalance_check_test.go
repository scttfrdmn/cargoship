package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkStore is an in-memory bucket for CheckRebalancedFiles: objects by
// key, with when each was stored and its user metadata.
type checkStore struct {
	objects  map[string][]byte
	modified map[string]time.Time
	meta     map[string]map[string]string
	archived map[string]bool
	fail     map[string]error // by key: what a HEAD or GET of it returns
	failHead map[string]error // by key: what a HEAD of it returns
	failGet  map[string]error // by key: what a GET of it returns
	gets     []string
	heads    []string
}

func newCheckStore() *checkStore {
	return &checkStore{objects: map[string][]byte{}, modified: map[string]time.Time{}, meta: map[string]map[string]string{},
		archived: map[string]bool{}, fail: map[string]error{}, failHead: map[string]error{}, failGet: map[string]error{}}
}

func (s *checkStore) put(key string, body []byte, at time.Time) {
	s.objects[key], s.modified[key] = body, at
}

// move stores the object at from at to instead, as a writer before #1012
// stored it.
func (s *checkStore) move(from, to string) {
	s.objects[to], s.modified[to] = s.objects[from], s.modified[from]
	delete(s.objects, from)
}

func checkNotFound() error {
	return &smithy.GenericAPIError{Code: "NoSuchKey", Message: "The specified key does not exist."}
}

func (s *checkStore) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.heads = append(s.heads, key)
	if err := s.failHead[key]; err != nil {
		return nil, err
	}
	if err := s.fail[key]; err != nil {
		return nil, err
	}
	body, ok := s.objects[key]
	if !ok {
		return nil, checkNotFound()
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(int64(len(body))), LastModified: aws.Time(s.modified[key]),
		Metadata: s.meta[key]}, nil
}

func (s *checkStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.gets = append(s.gets, key)
	if err := s.fail[key]; err != nil {
		return nil, err
	}
	if err := s.failGet[key]; err != nil {
		return nil, err
	}
	if s.archived[key] {
		return nil, &types.InvalidObjectState{StorageClass: types.StorageClassGlacier}
	}
	body, ok := s.objects[key]
	if !ok {
		return nil, checkNotFound()
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), LastModified: aws.Time(s.modified[key])}, nil
}

// member is a tar member of a fixture chunk.
type member struct {
	body  string
	mtime time.Time
}

func chunkTar(t *testing.T, members map[string]member) []byte {
	t.Helper()
	names := make([]string, 0, len(members))
	for n := range members {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, n := range names {
		m := members[n]
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(m.body)), ModTime: m.mtime,
			Typeflag: tar.TypeReg}))
		_, err := io.WriteString(tw, m.body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// The fixture: dataset prefix "p", a version v2 that a prune compacted over
// v1, so it names v1's chunk 0 (E1). a.txt changed in v2 (same size, a
// later mtime); c.txt is v1's. R is the chunk a balance of v2, before
// v0.52.0, moved a.txt into, with no origin recorded. compactedAt is when
// the compaction's backup was stored.
var (
	compactedAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	v1Time      = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	v2Time      = time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
)

const (
	aV1      = "cargoship-test 1940 a as v1 stored it\n"
	aV2      = "cargoship-test 1940 a as v2 stored it\n"
	cBody    = "cargoship-test 1940 c\n"
	v1Chunk  = "uploads/v1/shard-0/chunk-0.tar"
	v2Chunk  = "uploads/v2/shard-0/chunk-0.tar"
	v2Rebal  = "uploads/v2/shard-1/chunk-rebalance-7.tar"
	v1Rebal  = "uploads/v1/shard-1/chunk-rebalance-3.tar"
	backupV2 = "p/uploads/v2/manifest.json.gz" + CompactionBackupSuffix
	backupV1 = "p/uploads/v1/manifest.json.gz" + CompactionBackupSuffix

	// Where a prune before v0.52.0 left the backup of a version a release
	// before v0.44.0 stored at "p//uploads/" (#1012).
	legacyBackupV2 = "p//uploads/v2/manifest.json.gz" + CompactionBackupSuffix
	legacyBackupV1 = "p//uploads/v1/manifest.json.gz" + CompactionBackupSuffix
)

// compacted is v2's compacted manifest after the old balance: a.txt names
// rebalanceKey, holding body, uploaded at at.
func compacted(rebalanceKey string, at time.Time) *Manifest {
	return &Manifest{
		Version: ManifestVersion, UploadID: "v2", Bucket: "b", Prefix: "p", ShardCount: 2,
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{
			{ID: 0, ShardID: 0, S3Key: v1Chunk, FilePaths: []string{"a.txt", "c.txt"}},
			{ID: 0, ShardID: 0, S3Key: v2Chunk, FilePaths: []string{"a.txt"}},
			{ID: 7, ShardID: 1, S3Key: rebalanceKey, FilePaths: []string{"a.txt"}, UploadedAt: at},
		},
		Files: []FileEntry{
			{Path: "a.txt", Size: int64(len(aV2)), ModTime: v2Time, S3Key: rebalanceKey, ShardID: 1, ChunkID: 7},
			{Path: "c.txt", Size: int64(len(cBody)), ModTime: v1Time, S3Key: v1Chunk},
		},
	}
}

// storeChunks stores v1's and v2's chunks, and R holding a.txt as body.
func storeChunks(t *testing.T, s *checkStore, rebalanceKey, body string) {
	t.Helper()
	s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v1Time}, "c.txt": {cBody, v1Time}}), v1Time)
	s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), v2Time)
	s.put("p/"+rebalanceKey, chunkTar(t, map[string]member{"a.txt": {body, v2Time}}), compactedAt)
}

// storeBackup stores a compaction's backup of m at key, at at.
func storeBackup(t *testing.T, s *checkStore, key string, m *Manifest, at time.Time) {
	t.Helper()
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	s.put(key, data, at)
}

// plainV2 is v2's manifest before the compaction: its own chunk, and R
// when it was balanced before.
func plainV2(withR bool) *Manifest {
	m := &Manifest{Version: ManifestVersion, UploadID: "v2", Bucket: "b", Prefix: "p",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks:            []ChunkEntry{{ID: 0, S3Key: v2Chunk, FilePaths: []string{"a.txt"}}},
		Files:             []FileEntry{{Path: "a.txt", Size: int64(len(aV2)), S3Key: v2Chunk}}}
	if withR {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 7, ShardID: 1, S3Key: v2Rebal, FilePaths: []string{"a.txt"}})
		m.Files[0].S3Key = v2Rebal
	}
	return m
}

// plainV1 is v1's manifest before a prune compacted it, as a member's
// backup holds it: its own chunk, and v1Rebal when it was balanced before.
func plainV1(withR bool) *Manifest {
	m := &Manifest{Version: ManifestVersion, UploadID: "v1", Bucket: "b", Prefix: "p",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks:            []ChunkEntry{{ID: 0, S3Key: v1Chunk, FilePaths: []string{"a.txt", "c.txt"}}},
		Files: []FileEntry{{Path: "a.txt", Size: int64(len(aV1)), ModTime: v1Time, S3Key: v1Chunk},
			{Path: "c.txt", Size: int64(len(cBody)), ModTime: v1Time, S3Key: v1Chunk}}}
	if withR {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 3, ShardID: 1, S3Key: v1Rebal, FilePaths: []string{"a.txt"}})
		m.Files[0].S3Key = v1Rebal
	}
	return m
}

// compactedV1 is v1's manifest after a prune compacted it over v0, as the
// backup of a later compaction holds it: it names v0's chunk, and v1Rebal.
func compactedV1() *Manifest {
	m := plainV1(true)
	m.Chunks = append(m.Chunks, ChunkEntry{ID: 0, S3Key: "uploads/v0/shard-0/chunk-0.tar", FilePaths: []string{"b.txt"}})
	m.Files = append(m.Files, FileEntry{Path: "b.txt", Size: 1, S3Key: "uploads/v0/shard-0/chunk-0.tar"})
	return m
}

// TestCheckRebalancedFiles pins #1940's detection, rule 3 of its design: an
// entry a balance before v0.52.0 moved (a rebalance chunk, no origin) is
// judged by when it was balanced against the compaction, then by the
// chunk's mark, then by its content. Every case is one the design lists.
func TestCheckRebalancedFiles(t *testing.T) {
	type want struct {
		byOrder, byMark, byContent       int
		misbalanced, unresolved, unknown []string
		gets                             []string // nil: any
		why                              string   // in the one file reported, when set
	}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, s *checkStore) *Manifest
		want  want
	}{
		{
			name: "a plain balanced version, or a forced full one, names only its own chunks",
			build: func(t *testing.T, s *checkStore) *Manifest {
				m := plainV2(true)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), v2Time)
				return m
			},
			want: want{byOrder: 1, gets: []string{}},
		},
		{
			name: "balanced while plain, then compacted: the backup names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, backupV2, plainV2(true), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-24*time.Hour))
			},
			want: want{byOrder: 1},
		},
		{
			name: "compacted, then balanced: the backup doesn't name R, and the bytes are v1's",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "compacted, then balanced, with the right bytes: vouched by the original chunk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byContent: 1},
		},
		{
			name: "compacted, then balanced, and the original chunk is gone: unresolved",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}},
		},
		{
			// #2032 review, M3: a candidate with the entry's mtime but not
			// its size isn't its original, as its bytes aren't read.
			name: "compacted, then balanced, and the original chunk's copy has another size: unresolved",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2 + "x", v2Time}}), v2Time)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}, why: "holds it with its size and mtime"},
		},
		{
			name: "compacted, then balanced by v0.52.0, then merged by an older prune: the mark",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.meta["p/"+v2Rebal] = map[string]string{RebalanceChunkMetaKey: RebalanceChunkByKey}
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byMark: 1, gets: []string{"p/uploads/v2/manifest.json.gz" + CompactionBackupSuffix}},
		},
		{
			name: "a relocated copy's backup names other uploads: at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				b := compacted(v2Rebal, time.Time{})
				storeBackup(t, s, backupV2, b, compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member balanced while plain, then merged, with no backup",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byOrder: 1, gets: []string{}},
		},
		// #2032 review round 2, F2: a member's order is read in its backup,
		// as a version's own is, not in the backup's LastModified, which a
		// copy of the archive rewrites.
		{
			name: "a member balanced while plain, then compacted and merged: its backup names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV1(true), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1, gets: []string{backupV1}},
		},
		{
			name: "a member compacted, then balanced, then merged: its backup doesn't name R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV1(false), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member compacted, then balanced, then merged, its backup stored after R: at risk all the same",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV1(false), compactedAt.Add(30*24*time.Hour))
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member's backup names R in a manifest of other uploads' chunks: at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, compactedV1(), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member's backup that isn't a manifest: order unknown, never clean",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				s.put(backupV1, []byte("cargoship-test 2032 not a manifest"), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}},
		},
		{
			name: "a member's backup gone at its GET: order unknown, never clean",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV1, plainV1(true), compactedAt)
				s.failGet[backupV1] = checkNotFound()
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}},
		},
		{
			name: "a version's own backup that isn't a manifest: order unknown, never clean",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				s.put(backupV2, []byte("cargoship-test 2032 not a manifest"), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}},
		},
		{
			name: "of two backups, one that can't be read: a plain one naming R doesn't clear it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, legacyBackupV2, plainV2(true), compactedAt)
				s.put(backupV2, []byte("cargoship-test 2032 not a manifest"), compactedAt.Add(time.Hour))
				return compacted(v2Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}},
		},
		{
			name: "of two backups, one that can't be read: a plain one not naming R says at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, legacyBackupV2, plainV2(false), compactedAt)
				s.put(backupV2, []byte("cargoship-test 2032 not a manifest"), compactedAt.Add(time.Hour))
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}},
		},
		// #2032 review round 3, M1: a backup is a copy of the manifest as
		// stored, so a version written under another prefix and moved here
		// (#1032) has a backup that records that prefix. A key it names is
		// compared with R relative to the prefix each records.
		{
			name: "a member balanced while plain under another prefix, then moved here and merged: its backup names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				delete(s.objects, "p/"+v1Chunk)
				b := plainV1(true)
				b.Prefix = "staging"
				storeBackup(t, s, backupV1, b, compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1},
		},
		{
			name: "balanced while plain under another prefix, then moved here and compacted: its backup names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				delete(s.objects, "p/"+v1Chunk)
				b := plainV2(true)
				b.Prefix = "staging"
				storeBackup(t, s, backupV2, b, compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1},
		},
		// Each of a backup's lists is compared relative to its prefix: one
		// that names R only in its files, or only in its chunks, names it.
		{
			name: "a member's backup under another prefix that names R only in its files",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				delete(s.objects, "p/"+v1Chunk)
				b := plainV1(true)
				b.Prefix = "staging"
				b.Chunks = nil
				storeBackup(t, s, backupV1, b, compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1},
		},
		{
			name: "a member's backup under another prefix that names R only in its chunks",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				delete(s.objects, "p/"+v1Chunk)
				b := plainV1(true)
				b.Prefix = "staging"
				b.Files = nil
				storeBackup(t, s, backupV1, b, compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1},
		},
		// #2032 review round 3, L1: a backup a lifecycle rule archived can't
		// be read until it is restored: order unknown, and the check says to
		// restore it, as it says of an archived chunk.
		{
			name: "a member's backup archived: order unknown, and the check says to restore it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV1, plainV1(true), compactedAt)
				s.archived[backupV1] = true
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}, why: backupV1 + " is in the GLACIER storage class and can't be read until it is restored"},
		},
		{
			name: "a version's own backup archived: order unknown, and the check says to restore it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(true), compactedAt)
				s.archived[backupV2] = true
				return compacted(v2Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{unknown: []string{"a.txt"}, why: "restore it (S3 RestoreObject), then run verify --deep again"},
		},
		// #2032 review round 2, F1: a balance from v0.31.0 to v0.51.1 of a
		// compacted version read each chunk ID's files from the first chunk
		// with that ID, an older member's, and dropped the chunks it read and
		// vacated: the manifest names only its own chunks again, with v1's
		// bytes in R. Its backup, stored, says it was compacted first.
		{
			name: "compacted, then balanced by a release that vacated each other upload's chunk: its backup says at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), v2Time)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v1Time}, "c.txt": {cBody, v1Time}}),
					compactedAt.Add(time.Hour))
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return &Manifest{
					Version: ManifestVersion, UploadID: "v2", Bucket: "b", Prefix: "p", ShardCount: 2,
					Chunks: []ChunkEntry{
						{ID: 0, ShardID: 0, S3Key: v2Chunk, FilePaths: []string{"a.txt"}},
						{ID: 7, ShardID: 1, S3Key: v2Rebal, FilePaths: []string{"a.txt", "c.txt"}, UploadedAt: compactedAt.Add(time.Hour)},
					},
					Files: []FileEntry{
						{Path: "a.txt", Size: int64(len(aV2)), ModTime: v2Time, S3Key: v2Rebal, ShardID: 1, ChunkID: 7},
						{Path: "c.txt", Size: int64(len(cBody)), ModTime: v1Time, S3Key: v2Rebal, ShardID: 1, ChunkID: 7},
					},
				}
			},
			want: want{misbalanced: []string{"a.txt"}, unresolved: []string{"c.txt"}},
		},
		{
			name: "the backup of a compacted version is gone: order unknown, and nothing vouches",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unknown: []string{"a.txt"}},
		},
		{
			name: "the backup of a compacted version is gone: the content is checked first",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member's balance within minutes of its backup: decided by the backup's content, not the times",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV1, plainV1(true), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(10*time.Minute))
			},
			want: want{byOrder: 1, gets: []string{backupV1}},
		},
		{
			name: "a per-file checksum vouches without the original chunk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := compacted(v2Rebal, compactedAt.Add(time.Hour))
				m.ChecksumAlgorithm, m.Files[0].Checksum = ChecksumAlgorithmSHA256, sha(aV2)
				return m
			},
			want: want{byContent: 1},
		},
		{
			name: "a per-file checksum the bytes don't match: misbalanced",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := compacted(v2Rebal, compactedAt.Add(time.Hour))
				m.ChecksumAlgorithm, m.Files[0].Checksum = ChecksumAlgorithmSHA256, sha(aV2)
				return m
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a duplicate is vouched by its original's hash (N-c)",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := compacted(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].IsDuplicate, m.Files[0].DuplicateOfHash = true, sha(aV2)
				return m
			},
			want: want{byContent: 1},
		},
		{
			name: "R's member is another size than the entry records: misbalanced on its own evidence",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2+"longer")
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}, why: "holds 44 bytes of it, and its entry records 38"},
		},
		{
			name: "an mtime the original's header rounded up to the next second: vouched",
			build: func(t *testing.T, s *checkStore) *Manifest {
				late := v2Time.Add(700 * time.Millisecond) // the header holds v2Time + 1s
				storeChunks(t, s, v2Rebal, aV2)
				s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, late}}), v2Time)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := compacted(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].ModTime = late
				return m
			},
			want: want{byContent: 1},
		},
		{
			name: "two original chunks with its size and mtime and different bytes: ambiguous, unresolved",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}, "c.txt": {cBody, v1Time}}), v1Time)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}, why: "2 stored chunks hold it"},
		},
		{
			name: "two original chunks with its size, mtime and bytes: vouched",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}, "c.txt": {cBody, v1Time}}), v1Time)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byContent: 1},
		},
		{
			name: "its chunk is archived: unresolved, and the check says to restore it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				s.archived["p/"+v2Rebal] = true
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}, why: "GLACIER storage class and can't be read until it is restored"},
		},
		{
			name: "its original chunk is archived: unresolved, and the check names it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				s.archived["p/"+v2Chunk] = true
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}, why: "archived, and not restored: " + v2Chunk},
		},
		{
			name: "zstd chunks are decoded: the bytes are v1's",
			build: func(t *testing.T, s *checkStore) *Manifest {
				zst := func(b []byte) []byte {
					enc, err := zstd.NewWriter(nil)
					require.NoError(t, err)
					return enc.EncodeAll(b, nil)
				}
				const rz, oz = v2Rebal + ".zst", v2Chunk + ".zst"
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v1Time}, "c.txt": {cBody, v1Time}}), v1Time)
				s.put("p/"+oz, zst(chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}})), v2Time)
				s.put("p/"+rz, zst(chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}})), compactedAt)
				b := plainV2(false)
				b.Chunks[0].S3Key, b.Files[0].S3Key = oz, oz
				storeBackup(t, s, backupV2, b, compactedAt)
				m := compacted(rz, compactedAt.Add(time.Hour))
				m.Chunks[1].S3Key = oz
				return m
			},
			want: want{misbalanced: []string{"a.txt"}, why: "differ from those of its original chunk"},
		},
		{
			name: "the dedup index naming another upload's chunk isn't evidence (N-c)",
			build: func(t *testing.T, s *checkStore) *Manifest {
				m := plainV2(true)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), v2Time)
				m.Deduplication = &ManifestDeduplication{FileReferences: map[string]FileReference{
					sha(aV1): {Hash: sha(aV1), S3Key: v1Rebal}}}
				return m
			},
			want: want{byOrder: 1, gets: []string{}},
		},
		{
			name: "the same key in Files[] is (N-c)",
			build: func(t *testing.T, s *checkStore) *Manifest {
				m := plainV2(true)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), v2Time)
				m.Files = append(m.Files, FileEntry{Path: "c.txt", Size: int64(len(cBody)), S3Key: v1Rebal})
				return m
			},
			want: want{byOrder: 1, unknown: []string{"a.txt"}}, // c.txt: v1 shows no compaction
		},

		// #2032 review round 2: a version a release before v0.44.0 stored at
		// "p//uploads/" (#1012). Its chunks are read where restore reads
		// them (ObjectKeys), and its backup, which a prune before v0.52.0
		// left beside that manifest, is looked for there too.
		{
			name: "a member compacted at its pre-#1012 key, then balanced, then merged: its backup there doesn't name R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, legacyBackupV1, plainV1(false), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "compacted, then balanced, with the right bytes: vouched by the original chunk at its pre-#1012 key",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.move("p/"+v2Chunk, "p//"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byContent: 1},
		},
		{
			name: "compacted, then balanced, with v1's bytes: misbalanced against the original chunk at its pre-#1012 key",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				s.move("p/"+v2Chunk, "p//"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}, why: "differ from those of its original chunk"},
		},
		{
			name: "the balance's chunk at its pre-#1012 key: its bytes are read there",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				s.move("p/"+v2Rebal, "p//"+v2Rebal)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}, why: "differ from those of its original chunk"},
		},
		{
			name: "a marked chunk at its pre-#1012 key: the mark is read there",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.move("p/"+v2Rebal, "p//"+v2Rebal)
				s.meta["p//"+v2Rebal] = map[string]string{RebalanceChunkMetaKey: RebalanceChunkByKey}
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byMark: 1, gets: []string{backupV2}},
		},
		{
			name: "compacted at its pre-#1012 key, then balanced, with v1's bytes: misbalanced",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeBackup(t, s, legacyBackupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "compacted at its pre-#1012 key, then balanced, and the original chunk is gone: at risk, unresolved",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, legacyBackupV2, plainV2(false), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unresolved: []string{"a.txt"}},
		},
		{
			name: "balanced while plain, then compacted at its pre-#1012 key: that backup names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, legacyBackupV2, plainV2(true), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-24*time.Hour))
			},
			want: want{byOrder: 1, gets: []string{legacyBackupV2}},
		},

		// Both keys hold a backup: a prune before v0.52.0 compacted the
		// version read at "p//uploads/" and left its backup there, and a
		// later prune compacted it again at "p/uploads/". The stricter
		// reading of the two decides: a balance is clean only if a backup of
		// the plain manifest names its chunk (#2032 review round 2, F2: a
		// member's as a version's own).
		{
			name: "a member compacted at both keys, and balanced between them: the plain backup doesn't name R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, legacyBackupV1, plainV1(false), compactedAt)
				storeBackup(t, s, backupV1, compactedV1(), compactedAt.Add(2*time.Hour))
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member compacted at both keys, the plain one at p/uploads/, and balanced between them: at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV1(false), compactedAt)
				storeBackup(t, s, legacyBackupV1, compactedV1(), compactedAt.Add(2*time.Hour))
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member compacted at both keys: the plain backup at the pre-#1012 key names R",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				storeBackup(t, s, legacyBackupV1, plainV1(true), compactedAt.Add(-48*time.Hour))
				storeBackup(t, s, backupV1, compactedV1(), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{byOrder: 1, gets: []string{backupV1, legacyBackupV1}},
		},
		{
			name: "compacted at both keys: the plain backup at p/uploads/ names R, and the one at the pre-#1012 key names other uploads",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, backupV2, plainV2(true), compactedAt.Add(-48*time.Hour))
				storeBackup(t, s, legacyBackupV2, compacted(v2Rebal, time.Time{}), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-72*time.Hour))
			},
			want: want{byOrder: 1, gets: []string{backupV2, legacyBackupV2}},
		},
		{
			// #2032 review round 2, N1: R holds v2's own bytes, so a check
			// that read the wrong backup, and cleared nothing by order, would
			// clear it by its content instead.
			name: "compacted at both keys: the plain backup at the pre-#1012 key names R, and the later one names other uploads",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, legacyBackupV2, plainV2(true), compactedAt.Add(-48*time.Hour))
				storeBackup(t, s, backupV2, compacted(v2Rebal, time.Time{}), compactedAt)
				return compacted(v2Rebal, compactedAt.Add(-72*time.Hour))
			},
			want: want{byOrder: 1, gets: []string{backupV2, legacyBackupV2}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			m := tc.build(t, s)
			r, err := CheckRebalancedFiles(context.Background(), s, m, "b", "p")
			require.NoError(t, err)
			assert.Equal(t, tc.want.byOrder, r.ByOrder, "by order")
			assert.Equal(t, tc.want.byMark, r.ByMark, "by mark")
			assert.Equal(t, tc.want.byContent, r.ByContent, "by content")
			paths := func(fs []MovedFile) []string {
				var out []string
				for _, f := range fs {
					out = append(out, f.Path)
				}
				return out
			}
			assert.Equal(t, tc.want.misbalanced, paths(r.Misbalanced), "misbalanced: %+v", r.Misbalanced)
			assert.Equal(t, tc.want.unresolved, paths(r.Unresolved), "unresolved: %+v", r.Unresolved)
			assert.Equal(t, tc.want.unknown, paths(r.OrderUnknown), "order unknown: %+v", r.OrderUnknown)
			assert.Equal(t, len(tc.want.misbalanced) > 0 || len(tc.want.unresolved) > 0, r.Failed())
			if tc.want.gets != nil {
				assert.ElementsMatch(t, tc.want.gets, s.gets, "what the check read")
			}
			if tc.want.why != "" {
				reported := append(append(append([]MovedFile{}, r.Misbalanced...), r.Unresolved...), r.OrderUnknown...)
				require.Len(t, reported, 1)
				assert.Contains(t, reported[0].Why, tc.want.why)
			}
		})
	}
}

// TestCheckRebalancedFiles_SkipsWhatIsntAnOldBalancesMove: an entry that
// records its origin, one in a chunk that isn't a balance's, and a manifest
// a check marked are not checked, and nothing is read.
func TestCheckRebalancedFiles_SkipsWhatIsntAnOldBalancesMove(t *testing.T) {
	s := newCheckStore()
	m := compacted(v2Rebal, compactedAt)
	m.Files[0].RebalancedFrom = v2Chunk
	r, err := CheckRebalancedFiles(context.Background(), s, m, "b", "p")
	require.NoError(t, err)
	assert.Zero(t, r.Unrecorded)
	assert.Empty(t, s.gets)

	m.Files[0].RebalancedFrom = ""
	m.RebalanceCheck = &RebalanceCheck{CheckedAt: compactedAt, CargoshipVersion: "0.52.0"}
	r, err = CheckRebalancedFiles(context.Background(), s, m, "b", "p")
	require.NoError(t, err)
	assert.Equal(t, "0.52.0", r.CheckedBy)
	assert.Zero(t, r.Unrecorded)
	assert.Empty(t, s.gets)
}

// TestCheckRebalancedFiles_ACopysTimesDecideNothing pins the #2032 review
// round 2's F2, its probe P2. A member's balance was ordered against its
// compaction by the backup's LastModified, but a copy of the archive (aws s3
// sync or cp, rclone, s5cmd, S3 Batch Operations, an in-place change of
// storage class) stores each object anew, so every backup read as later than
// every balance, and a member compacted, then balanced, read as clean. The
// backup's content decides.
func TestCheckRebalancedFiles_ACopysTimesDecideNothing(t *testing.T) {
	copyAt := compactedAt.Add(30 * 24 * time.Hour)
	for _, tc := range []struct {
		name        string
		backup      *Manifest
		byOrder     int
		misbalanced []string
	}{
		{name: "the member's backup doesn't name R: misbalanced", backup: plainV1(false), misbalanced: []string{"a.txt"}},
		{name: "the member's backup names R: clean", backup: plainV1(true), byOrder: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			s.put("q/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v1Time}, "c.txt": {cBody, v1Time}}), copyAt)
			s.put("q/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), copyAt)
			s.put("q/"+v1Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), copyAt)
			storeBackup(t, s, "q/uploads/v1/manifest.json.gz"+CompactionBackupSuffix, tc.backup, copyAt)
			r, err := CheckRebalancedFiles(context.Background(), s, compacted(v1Rebal, compactedAt.Add(time.Hour)), "b", "q")
			require.NoError(t, err)
			assert.Equal(t, tc.byOrder, r.ByOrder, "by order")
			var got []string
			for _, f := range r.Misbalanced {
				got = append(got, f.Path)
			}
			assert.Equal(t, tc.misbalanced, got)
		})
	}
}

// TestCheckRebalancedFiles_AKeyEitherFormNames pins the #2032 review round
// 4's Lows. A backup names R when the two keys are equal relative to the
// prefix each manifest records, or when they resolve to the same object. Two
// keys of different objects never match: a balance before v0.42.0 could reuse
// a chunk's name, and "p//uploads/" is another object than "p/uploads/".
func TestCheckRebalancedFiles_AKeyEitherFormNames(t *testing.T) {
	type outcome struct {
		byOrder                 int
		misbalanced, unresolved []string
	}
	for _, tc := range []struct {
		name       string
		readPrefix string
		build      func(t *testing.T, s *checkStore) *Manifest
		want       outcome
	}{
		{
			// Low A: a plain balance made R under "p/", and the backup names
			// it. A balance before v0.42.0 of the compacted version reused its
			// name at the twin "p//uploads/", with v1's bytes.
			name:       "a name a later balance reused at the p//uploads/ twin: misbalanced",
			readPrefix: "p/",
			build: func(t *testing.T, s *checkStore) *Manifest {
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v1Time}, "c.txt": {cBody, v1Time}}), v1Time)
				s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), v2Time)
				s.put("p//"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), compactedAt.Add(time.Hour))
				b := plainV2(true)
				b.Prefix = "p/"
				storeBackup(t, s, backupV2, b, compactedAt)
				m := compacted("p//"+v2Rebal, compactedAt.Add(time.Hour))
				m.Prefix = "p/"
				return m
			},
			want: outcome{misbalanced: []string{"a.txt"}},
		},
		{
			// Low B: v1, written at x and moved to x/y, was balanced there
			// while plain by a release before v0.42.0, which recorded R's full
			// key under the prefix x. A compaction at x/y merged it, and both
			// manifests name the one object x/y/uploads/v1/....
			name:       "a member balanced while plain after a move into x/y, recording R's full key: its backup names R",
			readPrefix: "x/y",
			build: func(t *testing.T, s *checkStore) *Manifest {
				s.put("x/y/"+v1Rebal, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), compactedAt)
				b := plainV1(true)
				b.Prefix = "x"
				b.Chunks[1].S3Key, b.Files[0].S3Key = "x/y/"+v1Rebal, "x/y/"+v1Rebal
				storeBackup(t, s, "x/y/uploads/v1/manifest.json.gz"+CompactionBackupSuffix, b, compactedAt)
				m := compacted("x/y/"+v1Rebal, compactedAt.Add(-time.Hour))
				m.Prefix = "x/y"
				return m
			},
			want: outcome{byOrder: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			m := tc.build(t, s)
			r, err := CheckRebalancedFiles(context.Background(), s, m, "b", tc.readPrefix)
			require.NoError(t, err)
			paths := func(fs []MovedFile) []string {
				var out []string
				for _, f := range fs {
					out = append(out, f.Path)
				}
				return out
			}
			got := outcome{byOrder: r.ByOrder, misbalanced: paths(r.Misbalanced), unresolved: paths(r.Unresolved)}
			assert.Equal(t, tc.want, got, "misbalanced: %+v; unresolved: %+v; order unknown: %+v",
				r.Misbalanced, r.Unresolved, r.OrderUnknown)
			assert.Empty(t, r.OrderUnknown, "order unknown")
		})
	}
}

// TestCheckRebalancedFiles_WhatTheOrderCosts pins the #2032 review round 2's
// F1 and its cost. A version that names only its own chunks was cleared
// without a request, but a balance from v0.31.0 to v0.51.1 of a compacted
// version could leave it naming only its own chunks. So a full version's
// backups are HEADed, and read when stored: two HEADs, with none stored. An
// incremental version was never a compaction's output, and costs none.
func TestCheckRebalancedFiles_WhatTheOrderCosts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		previous    string
		backup      bool
		byOrder     int
		heads, gets []string
		unresolved  []string
	}{
		{name: "an incremental version: no request", previous: "v1", byOrder: 1, heads: []string{}, gets: []string{}},
		{name: "a full version, never compacted: a HEAD of each backup key", byOrder: 1,
			heads: []string{backupV2, legacyBackupV2}, gets: []string{}},
		{name: "a full version, compacted, then balanced: its backup is read, and says at risk", backup: true,
			heads:      []string{backupV2, legacyBackupV2, "p/" + v2Rebal},
			gets:       []string{backupV2, "p/" + v2Rebal, "p/" + v2Chunk, "p//" + v2Chunk}, // its original, gone, at each key
			unresolved: []string{"a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), compactedAt.Add(time.Hour))
			if tc.backup {
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
			}
			m := plainV2(true)
			m.PreviousManifestID = tc.previous
			r, err := CheckRebalancedFiles(context.Background(), s, m, "b", "p")
			require.NoError(t, err)
			assert.Equal(t, tc.byOrder, r.ByOrder, "by order")
			var got []string
			for _, f := range r.Unresolved {
				got = append(got, f.Path)
			}
			assert.Equal(t, tc.unresolved, got)
			assert.ElementsMatch(t, tc.heads, s.heads, "what is HEADed")
			assert.ElementsMatch(t, tc.gets, s.gets, "what is read")
		})
	}
}

// TestCheckRebalancedFiles_AFailedGetOfAStoredBackupIsAnError pins the #2032
// review round 2's L1: a backup a HEAD finds, at either key, whose GET fails
// but as a missing object's does, fails the check, a version's own and a
// member's alike.
func TestCheckRebalancedFiles_AFailedGetOfAStoredBackupIsAnError(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	for _, tc := range []struct {
		backup, rebalance string
	}{{backupV2, v2Rebal}, {legacyBackupV2, v2Rebal}, {backupV1, v1Rebal}, {legacyBackupV1, v1Rebal}} {
		t.Run(tc.backup, func(t *testing.T) {
			s := newCheckStore()
			storeChunks(t, s, tc.rebalance, aV2)
			storeBackup(t, s, tc.backup, plainV2(false), compactedAt)
			s.failGet[tc.backup] = denied
			_, err := CheckRebalancedFiles(context.Background(), s, compacted(tc.rebalance, compactedAt.Add(time.Hour)), "b", "p")
			require.Error(t, err)
			assert.ErrorIs(t, err, denied)
			assert.Contains(t, err.Error(), tc.backup)
		})
	}
}

// TestCheckRebalancedFiles_AReadThatFailsIsAnError: a HEAD or GET that fails
// with anything but NotFound fails the check; it is never read as clean.
func TestCheckRebalancedFiles_AReadThatFailsIsAnError(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	for _, tc := range []struct {
		key      string
		headOnly bool
	}{{backupV2, true}, {backupV2, false}, {legacyBackupV2, true}, {"p/" + v2Rebal, true}, {"p/" + v2Rebal, false},
		{"p/" + v2Chunk, false}} {
		key := tc.key
		t.Run(fmt.Sprintf("%s head only %v", key, tc.headOnly), func(t *testing.T) {
			s := newCheckStore()
			storeChunks(t, s, v2Rebal, aV2)
			storeBackup(t, s, backupV2, plainV2(false), compactedAt)
			if tc.headOnly {
				s.failHead[key] = denied
			} else {
				s.fail[key] = denied
			}
			_, err := CheckRebalancedFiles(context.Background(), s, compacted(v2Rebal, compactedAt.Add(time.Hour)), "b", "p")
			require.Error(t, err)
			assert.ErrorIs(t, err, denied)
			assert.Contains(t, err.Error(), key)
		})
	}
}
