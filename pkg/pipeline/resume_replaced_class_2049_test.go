package pipeline

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// replacedStore is an S3 endpoint for deleteReplaced. A listing lists the
// keys of listed under its Prefix, each in its class, or is refused with
// AccessDenied when listDenied is set. A DeleteObjects refuses the keys of
// refused, and deletes the rest. lists counts the listings.
type replacedStore struct {
	listed     map[string]types.ObjectStorageClass
	listDenied bool
	refused    []string

	mu    sync.Mutex
	lists int
}

func (s *replacedStore) client(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		var b strings.Builder
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			s.mu.Lock()
			s.lists++
			s.mu.Unlock()
			if s.listDenied {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>cargoship-test 2049 denied</Message></Error>`)
				return
			}
			b.WriteString(`<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
			for _, k := range slices.Sorted(maps.Keys(s.listed)) {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>1</Size><StorageClass>%s</StorageClass></Contents>`,
						k, s.listed[k])
				}
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
			return
		}
		b.WriteString(`<DeleteResult>`)
		for _, k := range s.refused {
			fmt.Fprintf(&b, `<Error><Key>%s</Key><Code>AccessDenied</Code><Message>refused</Message></Error>`, k)
		}
		b.WriteString(`</DeleteResult>`)
		_, _ = io.WriteString(w, b.String())
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestDeleteReplaced_BooksTheClassS3Lists pins #2049 review M1. A replaced
// chunk's early deletion was booked in resumedClass's class, which without
// --auto-tier is the class configured, with nothing listed. So a chunk a
// lifecycle rule moved since it was stored, to GLACIER at 90 days under the
// archive-optimization template, was booked STANDARD, and the rest of its
// minimum was dropped. Under --auto-tier, a state whose prefix stores its
// chunks under the legacy root p//uploads/<id>/ listed only p/uploads/<id>/,
// and fell back to the class configured too. deleteReplaced books the class
// S3 lists now, from a listing of each of the upload's roots, as the sweep
// and `cargoship delete` do. A key no listing shows, or a listing that
// fails, which it warns of, falls back to the class configured.
func TestDeleteReplaced_BooksTheClassS3Lists(t *testing.T) {
	const chunk = "uploads/u/shard-1/chunk-3.tar.zst"
	for _, tc := range []struct {
		name, prefix, configured string
		autoTier, listDenied     bool
		listed                   map[string]types.ObjectStorageClass
		want                     types.StorageClass
		lists                    int
		warns                    bool
	}{
		{name: "moved to DEEP_ARCHIVE, without --auto-tier", prefix: "p", configured: "STANDARD",
			listed: map[string]types.ObjectStorageClass{"p/" + chunk: types.ObjectStorageClassDeepArchive},
			want:   types.StorageClassDeepArchive, lists: 1},
		{name: "a p/ state's chunk under the legacy root, under --auto-tier", prefix: "p/", configured: "STANDARD",
			autoTier: true, listed: map[string]types.ObjectStorageClass{"p//" + chunk: types.ObjectStorageClassDeepArchive},
			want: types.StorageClassDeepArchive, lists: 2},
		{name: "a key no listing shows", prefix: "p", configured: "GLACIER_IR",
			listed: map[string]types.ObjectStorageClass{}, want: types.StorageClassGlacierIr, lists: 1},
		{name: "a listing that fails", prefix: "p", configured: "GLACIER_IR", listDenied: true,
			want: types.StorageClassGlacierIr, lists: 1, warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &replacedStore{listed: tc.listed, listDenied: tc.listDenied}
			p := sweepPipeline(time.Now())
			p.config.S3Client, p.config.S3Prefix, p.config.S3StorageClass = store.client(t), tc.prefix, tc.configured
			if tc.autoTier {
				p.config.TierSelector = &StorageTierSelector{Enabled: true}
			}
			p.replacedChunks = []manifest.ChunkEntry{{S3Key: chunk}}
			p.resumeIdx = &resumeIndex{perChunkBytes: map[string]int64{chunk: 4096}}
			stderr := captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
			assert.Equal(t, map[types.StorageClass]ClassTotal{tc.want: {Bytes: 4096, Objects: 1}}, p.replacedDeleted)
			assert.Equal(t, tc.lists, store.lists, "a listing of each of the upload's roots")
			if !tc.warns {
				assert.NotContains(t, stderr, "Could not list")
				return
			}
			assert.Contains(t, stderr, "⚠️  Could not list the storage classes of the stored objects this resume deletes (")
			assert.Contains(t, stderr, "cargoship-test 2049 denied")
			assert.Contains(t, stderr, "); the budget books the early deletion of one it doesn't list in GLACIER_IR, the "+
				"class configured\n")
		})
	}
}

// TestSweepWith_ALeftoverOfOneNameUnderEachRoot pins #2049 review L2. The
// sweep took an object listed under both of a p/ state's roots once, by its
// collapsed key. On S3 p/uploads/<id>/x and p//uploads/<id>/x are two
// objects, so of a stopped run's two leftovers of one name, the second
// stayed, billed and named nowhere. Both are taken now, and nothing the
// manifest names or this run sent.
func TestSweepWith_ALeftoverOfOneNameUnderEachRoot(t *testing.T) {
	started := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}}
	leftovers := []string{"p/uploads/u/shard-9/chunk-999.tar.zst", "p//uploads/u/shard-9/chunk-999.tar.zst"}
	for _, cycle := range []string{"", resume.CycleGhostship} {
		t.Run("cycle "+cycle, func(t *testing.T) {
			f := &fakeSweep{objects: []types.Object{
				object("p//uploads/u/shard-0/chunk-0.tar.zst", 10, before), // the manifest's
				object("p//uploads/u/shard-1/chunk-1.tar.zst", 11, before), // this run's
				object(leftovers[0], 12, before),                           // a stopped run's, at the upload's root
				object(leftovers[1], 13, before),                           // a stopped run's, at the legacy root
			}}
			p := sweepPipeline(started)
			p.config.S3Prefix, p.config.SyncCycle = "p/", cycle
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			p.multiPrefixUploader.noteSent("uploads/u/shard-1/chunk-1.tar.zst")
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			if cycle == "" {
				assert.ElementsMatch(t, leftovers, f.deleted)
				return
			}
			assert.Empty(t, f.deleted)
			assert.Contains(t, stderr, "2 objects (25 B) a stopped cycle stored that no manifest names, which the "+
				"budget counts")
			for _, k := range leftovers {
				assert.Contains(t, stderr, "s3://b/"+k)
			}
			for _, k := range []string{"chunk-0", "chunk-1."} {
				assert.NotContains(t, stderr, k)
			}
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 25, Objects: 2}},
				p.undeleted, "both leftovers are counted")
		})
	}
}
