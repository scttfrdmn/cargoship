package pipeline

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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

// replacedStore is an S3 endpoint for deleteReplaced, holding held, each
// object in its class. A HEAD of a key it holds answers its class, with no
// header for STANDARD, as S3 does, and its size where sizes gives one; of any
// other key, 404; and headStatus
// instead when that is set. A listing lists what it holds under its Prefix.
// A HEAD or a listing waits slow first, or until the request goes. A
// DeleteObjects refuses the keys of refused and deletes the rest, and lists
// each it deleted unless the request is quiet, as S3 does; with empty, it
// answers 200 with an empty body and deletes nothing (#2015's shape). It
// counts the HEADs, listings and DeleteObjects sent.
type replacedStore struct {
	held       map[string]types.ObjectStorageClass
	sizes      map[string]int64 // the Content-Length a HEAD of a key answers; none is sent for one not here
	headStatus int
	slow       time.Duration
	refused    []string
	empty      bool

	mu                    sync.Mutex
	heads, lists, deletes int
}

// class is the class s holds key in, and whether it holds key.
func (s *replacedStore) class(key string) (types.ObjectStorageClass, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	class, ok := s.held[key]
	return class, ok
}

// deleteObjects answers a DeleteObjects request r.
func (s *replacedStore) deleteObjects(w io.Writer, r *http.Request) {
	var req struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	_ = xml.NewDecoder(r.Body).Decode(&req)
	var b strings.Builder
	b.WriteString(`<DeleteResult>`)
	s.mu.Lock()
	for _, o := range req.Objects {
		switch {
		case s.empty:
		case slices.Contains(s.refused, o.Key):
			fmt.Fprintf(&b, `<Error><Key>%s</Key><Code>AccessDenied</Code><Message>refused</Message></Error>`, o.Key)
		default:
			delete(s.held, o.Key)
			if !req.Quiet {
				fmt.Fprintf(&b, `<Deleted><Key>%s</Key></Deleted>`, o.Key)
			}
		}
	}
	s.mu.Unlock()
	b.WriteString(`</DeleteResult>`)
	_, _ = io.WriteString(w, b.String())
}

func (s *replacedStore) count(n *int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*n++
}

func (s *replacedStore) client(t *testing.T) *s3.Client {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2"
		switch {
		case r.Method == http.MethodHead:
			s.count(&s.heads)
		case list:
			s.count(&s.lists)
		default:
			s.count(&s.deletes)
		}
		if (list || r.Method == http.MethodHead) && s.slow > 0 {
			select {
			case <-time.After(s.slow):
			case <-r.Context().Done():
				return
			case <-done:
				return
			}
		}
		if r.Method == http.MethodHead {
			class, ok := s.class(strings.TrimPrefix(r.URL.Path, "/b/"))
			switch {
			case s.headStatus != 0:
				w.WriteHeader(s.headStatus)
			case !ok:
				w.WriteHeader(http.StatusNotFound)
			default:
				if class != types.ObjectStorageClassStandard {
					w.Header().Set("x-amz-storage-class", string(class))
				}
				if n, ok := s.sizes[strings.TrimPrefix(r.URL.Path, "/b/")]; ok {
					w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
				}
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		var b strings.Builder
		if list {
			b.WriteString(`<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
			s.mu.Lock()
			for _, k := range slices.Sorted(maps.Keys(s.held)) {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>1</Size><StorageClass>%s</StorageClass></Contents>`,
						k, s.held[k])
				}
			}
			s.mu.Unlock()
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
			return
		}
		s.deleteObjects(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) }) // runs first: a held request ends, and Close doesn't wait on it
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// replacedPipeline is a resume under prefix, configured to store in
// configured, that replaced chunks, each of bytes of files.
func replacedPipeline(t *testing.T, store *replacedStore, prefix, configured string, chunks map[string]int64) *Pipeline {
	t.Helper()
	p := sweepPipeline(time.Now())
	p.config.S3Client, p.config.S3Prefix, p.config.S3StorageClass = store.client(t), prefix, configured
	p.resumeIdx = &resumeIndex{perChunkBytes: chunks}
	for _, key := range slices.Sorted(maps.Keys(chunks)) {
		p.replacedChunks = append(p.replacedChunks, manifest.ChunkEntry{S3Key: key})
	}
	return p
}

const (
	replacedChunk3 = "uploads/u/shard-1/chunk-3.tar.zst"
	replacedChunk4 = "uploads/u/shard-1/chunk-4.tar.zst"
)

// TestDeleteReplaced_BooksTheClassS3Holds pins #2049 review M1, as round 2
// reads it. A replaced chunk's early deletion was booked in resumedClass's
// class, which without --auto-tier is the class configured, with nothing
// read. So a chunk a lifecycle rule moved since it was stored, to GLACIER at
// 90 days under the archive-optimization template, was booked STANDARD, and
// the rest of its minimum was dropped. Under --auto-tier, a state whose
// prefix stores its chunks under the legacy root p//uploads/<id>/ listed only
// p/uploads/<id>/, and fell back to the class configured too. Since round 2
// deleteReplaced reads the class S3 holds each in with a HEAD of its key, and
// lists nothing.
func TestDeleteReplaced_BooksTheClassS3Holds(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, configured string
		autoTier                 bool
		held                     map[string]types.ObjectStorageClass
		want                     types.StorageClass
	}{
		{name: "moved to DEEP_ARCHIVE, without --auto-tier", prefix: "p", configured: "STANDARD",
			held: map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassDeepArchive},
			want: types.StorageClassDeepArchive},
		{name: "a p/ state's chunk under the legacy root, under --auto-tier", prefix: "p/", configured: "STANDARD",
			autoTier: true, held: map[string]types.ObjectStorageClass{"p//" + replacedChunk3: types.ObjectStorageClassDeepArchive},
			want: types.StorageClassDeepArchive},
		{name: "moved to STANDARD, which a HEAD names no class for", prefix: "p", configured: "GLACIER_IR",
			held: map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassStandard},
			want: types.StorageClassStandard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &replacedStore{held: tc.held}
			p := replacedPipeline(t, store, tc.prefix, tc.configured, map[string]int64{replacedChunk3: 4096})
			if tc.autoTier {
				p.config.TierSelector = &StorageTierSelector{Enabled: true}
			}
			stderr := captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
			assert.Equal(t, map[types.StorageClass]ClassTotal{tc.want: {Bytes: 4096, Stored: 4096, Objects: 1, Estimated: true}}, p.replacedDeleted)
			assert.Equal(t, []int{1, 0, 1}, []int{store.heads, store.lists, store.deletes},
				"one HEAD per replaced key, no listing, and the delete")
			assert.NotContains(t, stderr, "Could not")
		})
	}
}

// TestDeleteReplaced_WhatAHeadCantRead pins #2056 review round 2. N1: a key
// S3 doesn't hold (a 404) was booked deleted, in the class configured, which
// erred high; nothing is booked for it now, and the delete is still sent. A
// HEAD S3 denies, as for a role without s3:GetObject on chunks, falls back to
// the class configured, and one warning says so for every key, and that S3
// may bill more than is booked if a lifecycle rule moved one.
func TestDeleteReplaced_WhatAHeadCantRead(t *testing.T) {
	chunks := map[string]int64{replacedChunk3: 4096, replacedChunk4: 512}
	t.Run("a key S3 doesn't hold", func(t *testing.T) {
		store := &replacedStore{held: map[string]types.ObjectStorageClass{}}
		p := replacedPipeline(t, store, "p", "GLACIER_IR", chunks)
		stderr := captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
		assert.Empty(t, p.replacedDeleted, "nothing is booked deleted")
		assert.Empty(t, p.undeleted, "nor left")
		assert.Equal(t, 1, store.deletes, "the delete is still sent")
		assert.NotContains(t, stderr, "Could not")
	})
	t.Run("a HEAD S3 denies", func(t *testing.T) {
		store := &replacedStore{headStatus: http.StatusForbidden, held: map[string]types.ObjectStorageClass{
			"p/" + replacedChunk3: types.ObjectStorageClassDeepArchive, "p/" + replacedChunk4: types.ObjectStorageClassDeepArchive}}
		p := replacedPipeline(t, store, "p", "GLACIER_IR", chunks)
		stderr := captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
		t.Log(stderr)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 4608, Stored: 4608, Objects: 2, Estimated: true}},
			p.replacedDeleted)
		assert.Equal(t, 1, strings.Count(stderr, "Could not read the storage class"), "one warning")
		assert.Contains(t, stderr, "⚠️  Could not read the storage class of 2 stored objects this resume deletes (")
		assert.Contains(t, stderr, "StatusCode: 403")
		assert.Contains(t, stderr, "), so the budget books the early deletion of them in GLACIER_IR, the class "+
			"configured. If a lifecycle rule moved one to another class since it was stored, S3 may bill more than is "+
			"booked\n")
	})
}

// TestDeleteReplaced_ASlowClassReadStillDeletes pins #2056 review round 2
// (R1-M1). Round 1 listed each of the upload's roots for the classes, on the
// bound the deletes have, so a listing that took it all, as a large upload's
// can, left every delete to fail on an expired context: each replaced object
// stayed, billed and counted undeleted. The classes are read on a bound of
// their own now, at most half of what is left, and one that runs out falls
// back to the class configured: the deletes still go out.
func TestDeleteReplaced_ASlowClassReadStillDeletes(t *testing.T) {
	store := &replacedStore{slow: time.Minute, held: map[string]types.ObjectStorageClass{
		"p/" + replacedChunk3: types.ObjectStorageClassDeepArchive, "p/" + replacedChunk4: types.ObjectStorageClassDeepArchive}}
	p := replacedPipeline(t, store, "p", "GLACIER_IR", map[string]int64{replacedChunk3: 4096, replacedChunk4: 512})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second) // finishManifestWrite's 30 s, shortened
	defer cancel()
	stderr := captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(ctx) }) })
	t.Log(stderr)
	assert.Equal(t, 1, store.deletes, "the delete is sent")
	assert.NotContains(t, stderr, "Could not delete")
	assert.Empty(t, p.undeleted)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 4608, Stored: 4608, Objects: 2, Estimated: true}},
		p.replacedDeleted)
	assert.Contains(t, stderr, "⚠️  Could not read the storage class of 2 stored objects this resume deletes (")
	assert.Contains(t, stderr, "context deadline exceeded")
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
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 25, Stored: 25, Objects: 2}},
				p.undeleted, "both leftovers are counted, at the sizes S3 lists them at")
		})
	}
}
