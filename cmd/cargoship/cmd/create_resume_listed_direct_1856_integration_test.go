//go:build integration

package cmd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// failModeListings answers the first n listings of upload id's keys under
// prefix with status and an S3 error of code, as a policy that denies
// s3:ListBucket does (403 AccessDenied, every one), or a burst of 503
// SlowDown that ends; n < 0 is every one. It returns how many listings of
// those keys were made before the upload's final manifest was written: those
// that judge how it stores its files. The resume's sweep (#2004) lists them
// once more after that write, for what a stopped run left, and judges no mode.
//
// #2270: the resume's check of the stored objects it skips lists them too,
// for their keys and sizes, and judges no mode either, so it isn't counted.
// It asks for the keys URL-encoded, and so does create upload --resume's
// check of the upload's class and key (listedUpload, #2403 review round 4),
// which judges no mode either. It is refused only where every
// listing is (n < 0), as a policy that denies s3:ListBucket refuses it, and
// then checks each object with a HEAD. The mode listing asks for them
// URL-encoded too since #2403 review round 5, for one page of 1000 keys,
// named (ListedTransferMode), which those two leave to S3's default. That
// MaxKeys is all that tells them apart here (#2403 review round 6, nit 3),
// so a change to the MaxKeys of either, such as dropping the mode listing's,
// which S3 takes as its default anyway, must change this filter too: with
// none, the stored-object checks' listings are counted and failed as the
// mode listing's. Since #2610 every listing asks for its keys URL-encoded,
// so any other listing of the root at S3's default, such as the sweep's,
// is taken for one of theirs too.
func failModeListings(t *testing.T, prefix, id string, n int, status int, code string) *atomic.Int64 {
	t.Helper()
	var listed, all atomic.Int64
	var written atomic.Bool
	base := manifest.UploadKey(prefix, id, "")
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+base+manifest.ManifestFileNameGZ) {
			written.Store(true)
		}
		if r.Method != http.MethodGet || q.Get("list-type") != "2" || q.Get("prefix") != base {
			return false
		}
		switch {
		case q.Get("encoding-type") == "url" && q.Get("max-keys") != "1000": // the stored-object checks
			if n >= 0 {
				return false
			}
		default:
			if !written.Load() {
				listed.Add(1)
			}
			if i := all.Add(1); n >= 0 && i > int64(n) {
				return false
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code>` +
			`<Message>cargoship-test 1856</Message></Error>`))
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return &listed
}

// TestCreateUploadResume_AFailedListingRefusesChunkFlags pins #1856 review
// round 1. With chunk flags and nothing that records how the upload stores
// its files, `create upload --resume` lists its objects to judge the flags,
// and a listing that failed refused nothing:
//   - denied, the pipeline's own listing failed too, and it resumed chunked
//     a direct upload, so the object the interrupted run stored was named by
//     no manifest, and billed;
//   - a burst of 503s that used up the first listing's retries ended before
//     the pipeline listed again, and it resumed direct, as #1856 did.
//
// The flags are now refused, exit 1, naming the cause and saying to resume
// without them, and the pipeline keeps what the one listing found. Without
// chunk flags nothing is judged, and the resume goes ahead as before.
func TestCreateUploadResume_AFailedListingRefusesChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	t.Setenv("AWS_MAX_ATTEMPTS", "3") // the SDK's default, which the burst uses up
	for i, tc := range []struct {
		name   string
		args   []string
		n      int // listings answered with the error; -1 for all
		status int
		code   string
		refuse bool
	}{
		{"denied, --shards", []string{"--shards", "4"}, -1, http.StatusForbidden, "AccessDenied", true},
		{"denied, --chunk-size-mb", []string{"--chunk-size-mb", "5"}, -1, http.StatusForbidden, "AccessDenied", true},
		{"a 503 burst, --shards", []string{"--shards", "4"}, 3, http.StatusServiceUnavailable, "SlowDown", true},
		// #2403 review round 2: nothing records the upload's key either, so
		// a listing that fails refuses it unless --kms-key-id says the key.
		{`denied, no chunk flags, --kms-key-id ""`, []string{"--kms-key-id", ""}, -1, http.StatusForbidden, "AccessDenied", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "create-resume-unlisted-1856-" + string(rune('a'+i))
			id := "20261207-unlisted1856" + string(rune('a'+i))
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, id, "files/a.txt")), Body: strings.NewReader(string(data))})
			require.NoError(t, err)
			before := e.keys(t, prefix)
			listed := failModeListings(t, prefix, id, tc.n, tc.status, tc.code)

			out, err := e.createUploadLoud(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, tc.args...)...)
			if !tc.refuse {
				require.NoError(t, err, out)
				// #2403 review round 2: the key check lists it, then the
				// pipeline, as before, and both warn. Round 4: the key check
				// asks for the keys URL-encoded, so isn't counted.
				assert.Equal(t, int64(1), listed.Load(), "the pipeline lists it, as before, and warns")
				assert.Contains(t, out, "the rest is stored as --kms-key-id says")
				assert.Len(t, e.manifestsUnder(t, prefix), 1, "the upload completes")
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, 1, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "resume refused: nothing here records how upload "+id+" stores its files, "+
				"and its objects can't be listed to tell: ")
			assert.ErrorContains(t, err, tc.code, "the cause")
			assert.ErrorContains(t, err, "Resume it without it, or fix the listing and run the same command again")
			assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded or deleted")
			if tc.n > 0 {
				assert.Equal(t, int64(tc.n), listed.Load(), "listed once, with its retries; not again")
			}
		})
	}
}

// TestCreateUploadResume_AListedDirectUploadRefusesChunkFlags pins #1856, a
// gap in #1798's refusal. A direct upload stored its first object and was
// interrupted before its first partial-manifest save, and is resumed where
// it has no local resume state (another host, or after `resume clean`). Only
// the object under files/ shows how it stores its files. `create upload
// --resume` with --shards or --chunk-size-mb said it packed every file into
// chunks, and the pipeline, finding the object, resumed it direct, so the
// flag was ignored. It exits 2 now, as with a state or a partial manifest
// that records the mode, and says nothing of chunks. An upload whose objects
// are chunks, or that stored none, still takes the flags.
func TestCreateUploadResume_AListedDirectUploadRefusesChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	for i, tc := range []struct {
		name   string
		args   []string
		stored string // the key, under the upload, of the object the interrupted run stored; "" for none
		refuse bool
	}{
		{"direct, --shards", []string{"--shards", "4"}, "files/a.txt", true},
		{"direct, --chunk-size-mb", []string{"--chunk-size-mb", "5"}, "files/a.txt", true},
		{"chunked, --shards", []string{"--shards", "4"}, "shard-0/chunk-0.tar", false},
		{"nothing stored, --shards", []string{"--shards", "4"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "create-resume-listed-1856-" + string(rune('a'+i))
			id := "20261207-listed1856" + string(rune('a'+i))
			if tc.stored != "" {
				_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, id, tc.stored)), Body: strings.NewReader(string(data))})
				require.NoError(t, err)
			}
			before := e.keys(t, prefix)
			listed := failModeListings(t, prefix, id, 0, 0, "") // counts them

			out, err := e.createUploadLoud(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, tc.args...)...)
			if !tc.refuse {
				require.NoError(t, err, out)
				assert.Contains(t, out, tc.args[0]+" shapes "+chunkFlagNotice, "it says the flag packs into chunks")
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				assert.Positive(t, ms[0].TotalChunks, "the upload is in chunks")
				// #1856 review round 1: the pipeline keeps what that listing
				// found, and doesn't list again.
				assert.Equal(t, int64(1), listed.Load(), "the upload's objects are listed once for its mode")
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.EqualError(t, err, "usage error: upload "+id+" stores each file as its own object, in no chunk, and "+
				tc.args[0]+" shapes chunks; resume it without them, or run without --resume to start a new upload")
			assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded or deleted")
		})
	}
}
