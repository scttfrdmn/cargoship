//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// scopedListing3251 has S3 refuse each listing whose prefix isn't under
// prefix/, as a role whose s3:ListBucket is scoped to the prefix (a
// condition of s3:prefix "prefix/*") is refused. It returns the prefixes of
// the listings it refused.
func scopedListing3251(t *testing.T, prefix string) func() []string {
	t.Helper()
	var mu sync.Mutex
	var refused []string
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		if r.Method != http.MethodGet || !q.Has("list-type") || strings.HasPrefix(q.Get("prefix"), prefix+"/") {
			return false
		}
		mu.Lock()
		refused = append(refused, q.Get("prefix"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(refused)
	}
}

// TestResumes_AnUploadThisReleaseStartedIsntLookedFor pins the #3251 delta
// review's second finding. A resume looked, whatever it resumed, where a
// release before v0.58.0 may have stored its upload, under the other
// spellings of its prefix, and refused when S3 denied the look: a role whose
// listing is scoped to the prefix, which resumed with v0.57.0, could resume
// nothing. An upload ID a record of this release proves, the local resume
// state it saved of the destination or the partial manifest it saved there,
// came from a run of this release there, which writes under the canonical
// prefix alone: no older release stored anything under it. Every entry
// point resumes such an upload with no look, under that role.
func TestResumes_AnUploadThisReleaseStartedIsntLookedFor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keep   string // what of the interrupted run the resume finds: "state", "partial" or "both"
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", "state", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", "state", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--project", "originproj")
		}},
		{"create upload --resume of a local state", "state",
			func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
				return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id,
					"--project", "originproj")
			}},
		{"create upload --resume of a partial manifest", "partial",
			func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
				return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id,
					"--project", "originproj")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("origin-3251-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261203-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "originproj")
			runBudgetCmd(t, "set", "originproj", "--volume", "1")
			partial := manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)
			require.Contains(t, e.keys(t, prefix), partial, "the interrupted run saved its partial manifest")
			switch tc.keep {
			case "state":
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(partial)})
				require.NoError(t, err)
			case "partial":
				require.NoError(t, resume.DeleteState(id))
			}
			refused := scopedListing3251(t, prefix)

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, "the resume of an upload this release started needs no look outside its prefix:\n%s", out)
			for _, p := range refused() {
				assert.NotContains(t, p, id, "the resume looked for the upload outside its prefix")
			}
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			assert.Equal(t, id, ms[0].UploadID)
		})
	}
}

// TestCreateUploadResume_AnUnprovenIDIsLookedFor pins the other half of the
// #3251 delta review's second finding: `create upload --resume --upload-id`
// of an ID nothing of this release records, no local state and no saved
// progress, may be an older release's upload, so under a role whose listing
// is scoped to the prefix, which S3 denies the look, it is refused, naming
// the grant, with nothing stored.
func TestCreateUploadResume_AnUnprovenIDIsLookedFor(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("origin-3251u-%d", time.Now().UnixNano())
	id := "20261203-3251000000000002"
	refused := scopedListing3251(t, prefix)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3251 ours a\n"})

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "refusing to resume upload "+id)
	assert.ErrorContains(t, err, "s3:ListBucket")
	assert.ErrorContains(t, err, "./"+prefix+"/uploads/"+id+"/")
	assert.Contains(t, refused(), "/"+prefix+"/uploads/"+id+"/", "the pre-floor trees are looked in too")
	assert.Empty(t, e.keys(t, prefix), "nothing is stored")
}
