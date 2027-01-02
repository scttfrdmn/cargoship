//go:build integration && unix

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_NoSnapshotParentWithLostDataNamesTheResumedUploadsDeleteFirst
// pins #1761's review round 3, nit 1: the resume's refusal of a version
// missing data objects of its own said to finish the version's delete first,
// and only then to delete what the resumed upload stored. That delete of the
// version is refused while the resumed upload's partial manifest names it as
// the version it builds on, which tempts --allow-dependents. The resumed
// upload's delete is named first now, and the version's is said only as what
// to run if a delete of it was interrupted (nit 3).
func TestResume_NoSnapshotParentWithLostDataNamesTheResumedUploadsDeleteFirst(t *testing.T) {
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1761-r3-order-%d", i))
			require.NoError(t, resume.DeleteParentSnapshotNoting(u.id, io.Discard))
			t.Logf("dropped %v", dropUploadData(t, e, u.prefix, u.parent))

			_, err := c.run(t, e, u, prev)
			require.Error(t, err)
			t.Log(err)
			msg := err.Error()
			own := "`cargoship delete s3://" + e.bucket + "/" + u.prefix + "/uploads/" + u.id + "` first"
			parent := "if a delete of upload " + u.parent + " was interrupted, finish it with `cargoship delete s3://" +
				e.bucket + "/" + u.prefix + "/uploads/" + u.parent + "`"
			require.Contains(t, msg, own)
			require.Contains(t, msg, parent)
			assert.Less(t, strings.Index(msg, own), strings.Index(msg, parent), "the resumed upload's delete comes first")
			assert.NotContains(t, msg, "Finish the delete", "a delete isn't said to have happened")
			assert.True(t, resume.StateExists(u.id), "#1795 review round 2: a refusal before anything is written keeps the state")
			assert.Contains(t, msg, "`cargoship resume clean "+u.id+"`")
		})
	}
}

// deniedParentManifest is a proxy in front of the emulator that answers a
// GET of upload id's final manifest with S3's 403 AccessDenied, as a
// write-only role gets it, and counts them.
func deniedParentManifest(t *testing.T, e *uploadEmulator, prefix, id string) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	key := "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
	var denied atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == key {
			denied.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 1761 r3</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &denied
}

// TestUploadResume_AnUnreadableParentManifestIsJudgedByTheFile pins #1761's
// review round 3, nits 5 and 6(c): `upload --resume` of an upload with no
// snapshot of the version it builds on checks that version's data objects
// against its stored manifest, and when S3 refuses to read that (a
// write-only role), against the --prev-manifest file it was given, as
// `upload --incremental` does. The file was never passed, so the resume got
// a warning, no check, and recorded a version on one whose data was gone.
// The file can't tell a rebalance from a delete, so nothing is deleted, and
// the local state is kept.
func TestUploadResume_AnUnreadableParentManifestIsJudgedByTheFile(t *testing.T) {
	e := newUploadEmulator(t)
	u, prev := interruptedIncrementalCmd(t, e, "resume-1761-r3-unread")
	require.NoError(t, resume.DeleteParentSnapshotNoting(u.id, io.Discard))
	t.Logf("dropped %v", dropUploadData(t, e, u.prefix, u.parent))
	proxyURL, denied := deniedParentManifest(t, e, u.prefix, u.parent)
	endpointFor1625(t, proxyURL)

	out, err := e.upload(t, u.src, u.prefix, "--resume", "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	require.Positive(t, denied.Load(), "the version's manifest was never read: %v\n%s", err, out)
	require.Error(t, err, "a resume must not build on a version the file shows without its data:\n%s", out)
	t.Log(err)
	assert.ErrorContains(t, err, "data objects the --prev-manifest file names")
	assert.ErrorContains(t, err, "the version upload "+u.id+" builds on")
	assert.ErrorContains(t, err, "Nothing was deleted, and upload "+u.id+"'s local resume state is kept")
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	assert.True(t, resume.StateExists(u.id), "a rebalance isn't ruled out, so the state is kept")
	assert.NotEmpty(t, e.keys(t, u.prefix+"/uploads/"+u.id), "and what the upload stored")
}

// encryptedManifestFile saves upload id's encrypted manifest, decrypted, as a
// --prev-manifest file.
func (e *uploadEmulator) encryptedManifestFile(t *testing.T, prefix, id string) string {
	t.Helper()
	m, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	data, err := m.ToJSON()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), id+".json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// TestResume_NoSnapshotOntoAnEncryptedParent pins #1761's review round 3,
// nit 6(b): a resume with no snapshot of the version it builds on reads that
// version's stored manifest with the resume's KMS client, to check its data
// objects. With none, an encrypted manifest can't be read, and the resume is
// refused; no test had such a version.
func TestResume_NoSnapshotOntoAnEncryptedParent(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t) // KMS: skips without the emulator
	v := newTwoVersions(t, e, "resume-1761-r3-encrypted")
	key := e.newKey(t)
	rewriteVersion(t, v.src, "v3")
	_, err := e.upload(t, v.src, v.prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, v.prefix, v.parent),
		"--direct-upload=false", "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	enc := e.newUploadID(t, v.prefix, v.root, v.parent)
	rewriteVersion(t, v.src, "v4")
	id := e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest",
		e.encryptedManifestFile(t, v.prefix, enc), "--direct-upload=false", "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, resume.DeleteParentSnapshotNoting(id, io.Discard))

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "the version's encrypted manifest is read with KMS:\n%s", out)
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, v.prefix, id)
	require.NoError(t, err)
	assert.Equal(t, enc, m.PreviousManifestID, "the version is recorded on the encrypted one")
}
