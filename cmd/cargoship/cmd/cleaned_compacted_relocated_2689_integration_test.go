//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listsOnlyUnder2689 fronts the emulator, denying a ListObjectsV2 of bucket
// whose prefix isn't under prefix, as S3 does for a role whose
// s3:ListBucket is conditioned on it, and counts the denials.
func listsOnlyUnder2689(t *testing.T, bucket, prefix string) *atomic.Int64 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodGet && strings.Trim(r.URL.Path, "/") == bucket && q.Get("list-type") == "2" &&
			!strings.HasPrefix(q.Get("prefix"), prefix) {
			denied.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>Access Denied</Message><RequestId>cargoship-test-2689</RequestId></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return &denied
}

// TestRestore_ARelocatedCopyOfACompactedVersionWithListBucketOnItsPrefix
// pins #2689 review round 9, 2 through restore. The v0.51.1 fixture's
// chain, copied whole under another prefix, its manifests and the files a
// prune merged into its compacted version alike, is read there: every key
// of it is re-rooted under the prefix read. Its read listed the uploads/
// trees of archives/dataset anyway, the prefix its manifests record as
// path.Join cleaned it, so with s3:ListBucket on the copy's prefix alone the
// restore was refused, "Allow s3:ListBucket …". It restores every file now,
// the root's data.bin among them, and lists nothing outside the copy.
func TestRestore_ARelocatedCopyOfACompactedVersionWithListBucketOnItsPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	moved := fmt.Sprintf("moved-2689-%d//copy", time.Now().UnixNano())
	ids := e.copyCleanedFixture2689(t, cleanedCompacted2689, moved)

	denied := listsOnlyUnder2689(t, e.bucket, moved+"/")
	head := ids[len(ids)-1]
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+moved+"/uploads/"+head, dest, "--all", "--region",
		testRegion)
	require.NoError(t, err, "the restore of the copy was refused:\n%s", out)
	body, err := os.ReadFile(filepath.Join(dest, "data.bin"))
	require.NoError(t, err, "the root's file wasn't restored:\n%s", out)
	assert.Len(t, body, 4096)
	assert.Zero(t, denied.Load(), "the restore listed outside the copy")
}

// copyCleanedFixture2689 stores the objects of the v0.51.1 fixture in dir
// under prefix to, its manifests and the files its uploads stored under
// the prefix as path.Join cleaned it alike, as a copy of the dataset to to
// re-roots each, and returns its versions' upload IDs, oldest first.
func (e *uploadEmulator) copyCleanedFixture2689(t *testing.T, dir, to string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	require.NoError(t, err)
	var fx struct {
		UploadIDs []string `json:"upload_ids"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	for _, sub := range []string{"objects", "objects-cleaned"} {
		root := filepath.Join(dir, sub)
		require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			e.putObject(t, to+"/"+filepath.ToSlash(rel), string(body))
			return nil
		}))
	}
	return fx.UploadIDs
}

// TestRestore_ACopyOfACompactedVersionAtTheCleanedPrefix pins #2689 review
// round 11. Each v0.51.1 dataset at archives//dataset, the chain built on
// the version its prune compacted and the compacted head alone, is copied
// whole to archives/dataset, the prefix path.Join cleans the one its
// manifests record to, and read there. Since review round 10, 3, a read
// from a prefix that cleans to the one recorded lists the uploads/ trees
// of archives/dataset, which found the copy's own manifests, the version
// read's or one of its chain's, as another dataset's: restore and verify
// --deep refused every merged file, "an upload's manifest is stored at …",
// where v0.54.0 read data.bin at archives/dataset/uploads/<root>/files/,
// where the copy stores it. They read it now.
func TestRestore_ACopyOfACompactedVersionAtTheCleanedPrefix(t *testing.T) {
	for _, dir := range []string{cleanedCompacted2689, cleanedCompactedHead2689} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			e := newUploadEmulator(t)
			ids := e.copyCleanedFixture2689(t, dir, "archives/dataset")
			url := "s3://" + e.bucket + "/archives/dataset/uploads/" + ids[len(ids)-1]

			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			require.NoError(t, err, "the restore of the copy was refused:\n%s", out)
			body, err := os.ReadFile(filepath.Join(dest, "data.bin"))
			require.NoError(t, err, "the root's file wasn't restored:\n%s", out)
			assert.Len(t, body, 4096)

			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, "verify --deep of the copy was refused:\n%s", out)
		})
	}
}
