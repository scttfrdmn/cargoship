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
	gets     []string
}

func newCheckStore() *checkStore {
	return &checkStore{objects: map[string][]byte{}, modified: map[string]time.Time{}, meta: map[string]map[string]string{},
		archived: map[string]bool{}, fail: map[string]error{}, failHead: map[string]error{}}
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
		Chunks: []ChunkEntry{{ID: 0, S3Key: v2Chunk, FilePaths: []string{"a.txt"}}},
		Files:  []FileEntry{{Path: "a.txt", Size: int64(len(aV2)), S3Key: v2Chunk}}}
	if withR {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 7, ShardID: 1, S3Key: v2Rebal, FilePaths: []string{"a.txt"}})
		m.Files[0].S3Key = v2Rebal
	}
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
		{
			name: "a member balanced while plain, then compacted and merged: before its backup",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV2(false), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(-time.Hour))
			},
			want: want{byOrder: 1, gets: []string{}},
		},
		{
			name: "a member compacted, then balanced, then merged: after its backup",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV2(false), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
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
			name: "within 15 minutes of the member's backup: order unknown",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV1, plainV2(false), compactedAt)
				return compacted(v1Rebal, compactedAt.Add(10*time.Minute))
			},
			want: want{unknown: []string{"a.txt"}},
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
			name: "a member compacted at its pre-#1012 key, then balanced, then merged: after its backup",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, legacyBackupV1, plainV2(false), compactedAt)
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
		// reading of the two decides.
		{
			name: "a member compacted at both keys, and balanced after the earlier backup: at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, legacyBackupV1, plainV2(false), compactedAt)
				storeBackup(t, s, backupV1, plainV2(false), compactedAt.Add(2*time.Hour))
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "a member compacted at both keys, the earlier at p/uploads/, and balanced between them: at risk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v1Rebal, aV1)
				storeBackup(t, s, backupV1, plainV2(false), compactedAt)
				storeBackup(t, s, legacyBackupV1, plainV2(false), compactedAt.Add(2*time.Hour))
				return compacted(v1Rebal, compactedAt.Add(time.Hour))
			},
			want: want{misbalanced: []string{"a.txt"}},
		},
		{
			name: "compacted at both keys: the plain backup at the pre-#1012 key names R, and the later one names other uploads",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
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
