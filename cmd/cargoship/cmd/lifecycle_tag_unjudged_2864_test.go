package cmd

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// slowDown2864 is the error the SDK returns when S3 answers op with 503
// SlowDown, as it does a caller it throttles: neither a denial nor a
// not-found.
func slowDown2864(op string) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: op, Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable,
				Header: http.Header{}}},
			Err: &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."},
		}}}
}

// throttledList2864 is a fakeTagging whose every LIST S3 throttles.
type throttledList2864 struct{ *fakeTagging }

func (throttledList2864) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return nil, slowDown2864("ListObjectsV2")
}

// TestTagExisting_AnObjectAReadFailedToJudgeFailsTheRun pins #2864. A read
// tag-existing needs to judge an object that fails with an error other than
// a denial or a not-found, a throttle or a 5xx, kept the object untagged and
// named it, but failed nothing: the judge took it as an object no flag tags
// (neverTag), and keptFails counts none of those, as no flag changes what is
// done with another upload's object. So a throttled run exited 0, and a job
// that checks only the exit code took it for done, with the object never
// transitioned. v0.54.0's tagDataObject returned such an error, and the run
// exited 1. It still keeps the object untagged, with or without
// --allow-outside-objects, naming the error, and fails the run again, at
// each place the judge reads: another key of the object (storedAt), a rooted
// root (judgeRootedRoot), a root of the prefix's own (judgeOwnRoot), and the
// naming upload's root under the prefix cleaned, for a direct file and for a
// resume's copy (judgeCleanedRoot). One another upload's manifest decides is
// still kept, and fails nothing.
func TestTagExisting_AnObjectAReadFailedToJudgeFailsTheRun(t *testing.T) {
	direct := func(prefix, id string, files ...string) *manifest.Manifest {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src"}
		for _, k := range files {
			m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + k[strings.LastIndex(k, "/files/")+len("/files/"):],
				S3Key: k, Size: 1})
		}
		return m
	}
	const own, prior = "p/uploads/u1/shard-0/chunk-0.tar.zst", "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name, prefix string
		ms           []*manifest.Manifest
		// objects are those judged, dataObjectKeys's of ms when nil.
		objects []dataObject
		stored  []string
		getErrs map[string]error
		// listed is whether S3 answers each LIST; it throttles them when not.
		listed bool
		// kept is the key kept, and why what its reason says of the error.
		kept, why string
		// decided is whether another upload's manifest decides it, which
		// fails nothing.
		decided bool
	}{
		{name: "another key of it (storedAt)", prefix: "p",
			ms:      []*manifest.Manifest{chunkedManifest2770("p", "u1", "uploads/u1/shard-0/chunk-0.tar.zst")},
			objects: []dataObject{{key: own, alts: []string{prior}, prior: prior, by: []string{"u1"}}},
			stored:  []string{own, "p/uploads/u1/manifest.json.gz"}, listed: true,
			getErrs: map[string]error{prior: slowDown2864("GetObjectTagging")}, kept: own,
			why: "can't tell whether it is also stored at " + strconv.Quote("s3://b/"+prior) + ": "},
		{name: "a rooted root (judgeRootedRoot)", prefix: "p",
			ms: []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p",
				Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}},
			stored: []string{"/p/uploads/u1/shard-0/chunk-0.tar.zst"}, kept: "/p/uploads/u1/shard-0/chunk-0.tar.zst",
			why: "it is in s3://b//p/uploads/u1/, a rooted root of upload u1, and whether a manifest is stored there " +
				"can't be told: "},
		{name: "a root of the prefix's own (judgeOwnRoot)", prefix: "p",
			ms:     []*manifest.Manifest{chunkedManifest2770("p", "u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: []string{own}, kept: own, why: "can't check whether another upload stores it: "},
		{name: "a direct file under the prefix cleaned (judgeCleanedRoot)", prefix: "x//y",
			ms:     []*manifest.Manifest{direct("x//y", "V", "x/y/uploads/V/files/a.txt")},
			stored: []string{"x/y/uploads/V/files/a.txt"}, kept: "x/y/uploads/V/files/a.txt",
			why: "can't check whether another upload stores it: "},
		{name: "a resume's copy under the prefix cleaned (judgeCleanedRoot)", prefix: "a//b",
			ms:     []*manifest.Manifest{direct("a//b", "u1", "uploads/u1/files/notes/x")},
			stored: []string{"a//b/uploads/u1/files/notes/x", "a/b/uploads/u1/files/notes/x"},
			kept:   "a/b/uploads/u1/files/notes/x", why: "can't check whether another upload stores it: "},
		{name: "another upload's root, which holds its manifest", prefix: "p",
			ms:     []*manifest.Manifest{chunkedManifest2770("p", "u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: []string{own, "p/uploads/u1/manifest.json.gz"}, listed: true, kept: own,
			why: "the object there may be another upload's", decided: true},
	} {
		for _, allow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, allow %v", tc.name, allow), func(t *testing.T) {
				f := &fakeTagging{tags: storedTags2770(tc.stored...), getErrs: tc.getErrs}
				var api objectTaggingAPI = throttledList2864{f}
				if tc.listed {
					api = f
				}
				objects := tc.objects
				if objects == nil {
					objects = dataObjectKeys(tc.ms, tc.prefix)
				}
				judged, outside := judgeTaggedOutside(context.Background(), api, "b", tc.prefix, tc.ms, nil, objects, allow)
				assert.Empty(t, outside, "no flag tags what a read failed to judge")
				kept := taggingKept(judged)
				require.Contains(t, kept, tc.kept, "%v", kept)
				k := kept[tc.kept]
				assert.False(t, k.AllowOutsideTags, "%s", k.Reason)
				assert.Contains(t, k.Reason, tc.why)

				report := &tagExistingReport{Bucket: "b", Prefix: tc.prefix}
				tagExistingObjects(context.Background(), api, "b", judged, false, report)
				assert.NotContains(t, f.puts, tc.kept, "tagged")
				err := tagExistingError(report, nil)
				if tc.decided {
					assert.NoError(t, err, "another upload's manifest decides it, and no flag changes what is done with it")
					return
				}
				assert.NotContains(t, report.KeptCleanedCopies, tc.kept, "said among the copies kept, which fail nothing")
				require.Error(t, err, "the run exited 0, and a job that checks its exit code took it for done")
				assert.ErrorContains(t, err, fmt.Sprintf("the first %q", "s3://b/"+tc.kept))
				assert.ErrorContains(t, err, tc.why)
				assert.ErrorContains(t, err, "SlowDown", "the error that stopped it")
				assert.ErrorContains(t, err, "couldn't be judged")
			})
		}
	}
}
