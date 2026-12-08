package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// parentData1746 is a version, parent, whose manifest names two files under
// its own uploads/<id>/, and its snapshot, which holds only a.txt's.
func parentData1746() (parent string, m *manifest.Manifest, p *syncParent) {
	parent = "20261206-00000000000000b2"
	own := "uploads/" + parent + "/"
	m = &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: parent, Bucket: "b", Prefix: "p",
		Files: []manifest.FileEntry{{Path: "a.txt", S3Key: own + "files/a.txt"}, {Path: "b.txt", S3Key: own + "files/b.txt"}}}
	p = &syncParent{bucket: "b", prefix: "p", uploadID: parent, objects: map[string]string{"p/" + own + "files/a.txt": `"etag"`}}
	return parent, m, p
}

// readAs returns a read of the stored manifest that returns m and err.
func readAs(m *manifest.Manifest, err error) func(context.Context) (*manifest.Manifest, manifest.ManifestSource, error) {
	return func(context.Context) (*manifest.Manifest, manifest.ManifestSource, error) {
		return m, manifest.ManifestSource{}, err
	}
}

// TestIncrementalParentDataError: an `upload --incremental` refuses a version
// missing data objects of its own as sync does (#1638), said of the upload
// (#1746), or of the resume (#1761 review round 2).
func TestIncrementalParentDataError(t *testing.T) {
	parent, m, p := parentData1746()
	require.Error(t, p.checkData(m))
	var lost *parentDataLostError
	require.True(t, errors.As(p.checkData(m), &lost))
	assert.Equal(t, []string{"p/uploads/" + parent + "/files/b.txt"}, lost.lost)
	del := "cargoship delete s3://b/" + manifest.UploadsPrefix("p") + parent + "`"

	t.Run("an upload", func(t *testing.T) {
		err := error(&incrementalParentDataError{lost: lost})
		require.ErrorAs(t, err, &lost)
		assert.Contains(t, err.Error(), "upload "+parent+", the version this upload builds on (--prev-manifest)")
		assert.Contains(t, err.Error(), "missing 1 of the 2 data objects")
		assert.Contains(t, err.Error(), "nothing was uploaded")
		assert.Contains(t, err.Error(), del)
		assert.Contains(t, err.Error(), "without --incremental")
		assert.NotContains(t, err.Error(), "sync", "it is said of the upload")
		assert.Equal(t, ExitError, ExitCode(err))
	})
	for _, tc := range []struct {
		name, cycle, remedy string
	}{
		{"a resume", "", "Upload the source again with `cargoship upload --incremental`"},
		{"a resume of a sync cycle", resume.CycleSync, "Run the same `cargoship sync` again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "20261206-00000000000000c3"
			// #1761 review round 3: as resumeParentRefusal says it, what
			// the resumed upload stored first, then the version.
			err := resumeParentRefusal(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p"},
				&incrementalParentDataError{role: parentRole{resumed: id, cycle: tc.cycle}, lost: lost})
			assert.Contains(t, err.Error(), "upload "+parent+", the version upload "+id+" builds on, is missing 1 of the 2")
			assert.Contains(t, err.Error(), "the resume uploaded nothing")
			assert.Contains(t, err.Error(), del)
			own := "cargoship delete s3://b/" + manifest.UploadsPrefix("p") + id + "` first"
			assert.Contains(t, err.Error(), own)
			assert.Less(t, strings.Index(err.Error(), own), strings.Index(err.Error(), del), "the resumed upload's first")
			assert.Contains(t, err.Error(), tc.remedy)
			assert.NotContains(t, err.Error(), "--prev-manifest)", "it is said of the resume")
			assert.Equal(t, ExitError, ExitCode(err))
		})
	}
}

// TestCheckIncrementalParentData_JudgesTheStoredManifest pins #1761's review
// round 2, item 1: the version an `upload --incremental` builds on is judged
// by the manifest the destination holds, not by the --prev-manifest file,
// which may predate a `cargoship balance --execute` that moved its chunks.
// One S3 or KMS refuses to read is judged by the file, and a refusal then
// doesn't say to delete the version: it can't tell a rebalance from a delete.
// #1802: it names the delete only to finish one the user ran.
func TestCheckIncrementalParentData_JudgesTheStoredManifest(t *testing.T) {
	ctx := context.Background()
	parent, local, p := parentData1746()
	// The stored manifest names only the object the snapshot holds, as a
	// rebalance leaves it.
	stored := *local
	stored.Files = local.Files[:1]
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 1761"}

	t.Run("the stored manifest decides", func(t *testing.T) {
		var warn bytes.Buffer
		assert.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local, readAs(&stored, nil)))
		assert.Empty(t, warn.String())
	})

	t.Run("one that can't be read: the file decides, and the refusal says why it can't tell", func(t *testing.T) {
		var warn bytes.Buffer
		err := checkIncrementalParentData(ctx, &warn, p, parentRole{}, local, readAs(nil, denied))
		var lost *parentDataLostError
		require.ErrorAs(t, err, &lost)
		t.Log(err)
		assert.Contains(t, err.Error(), "upload "+parent+", the version this upload builds on (--prev-manifest), doesn't "+
			"hold 1 of the 2 data objects the --prev-manifest file names")
		assert.Contains(t, err.Error(), "can't be read (api error AccessDenied: cargoship-test 1761)")
		assert.Contains(t, err.Error(), "`cargoship balance --execute`", "it names the other explanation")
		assert.Contains(t, err.Error(), "download its manifest again")
		assert.Contains(t, err.Error(), "without --incremental")
		// #1802: no unconditional delete of a version that may be healthy:
		// only one to finish a delete the user ran, and not otherwise.
		msg := err.Error()
		ran := strings.Index(msg, "If you ran `cargoship delete` of upload "+parent+" and it was interrupted, finish it "+
			"with `cargoship delete s3://b/p/uploads/"+parent+"`.")
		require.GreaterOrEqual(t, ran, 0, "the delete is one the user ran")
		assert.Equal(t, 1, strings.Count(msg, "cargoship delete s3://"), "no other delete")
		assert.Contains(t, msg[ran:], "Don't run it otherwise: the version may be healthy, and only rebalanced since "+
			"this file was saved")
		assert.Equal(t, ExitError, ExitCode(err))
	})

	t.Run("one that can't be read, with the file's objects stored", func(t *testing.T) {
		var warn bytes.Buffer
		require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, &stored, readAs(nil, denied)))
		assert.Contains(t, warn.String(), "can't be read (api error AccessDenied: cargoship-test 1761), so its data "+
			"objects were checked against the --prev-manifest file")
	})

	t.Run("a resume's that can't be read", func(t *testing.T) {
		var warn bytes.Buffer
		role := parentRole{resumed: "20261206-00000000000000c3"}
		require.NoError(t, checkIncrementalParentData(ctx, &warn, p, role, nil, readAs(nil, denied)))
		assert.Contains(t, warn.String(), "the manifest of the version upload 20261206-00000000000000c3 builds on (upload "+
			parent+") can't be read (api error AccessDenied: cargoship-test 1761), so it isn't checked")
	})

	t.Run("a read that fails otherwise", func(t *testing.T) {
		slow := &smithy.GenericAPIError{Code: "SlowDown", Message: "cargoship-test 1761"}
		err := checkIncrementalParentData(ctx, io.Discard, p, parentRole{}, local, readAs(nil, slow))
		require.ErrorIs(t, err, slow)
		var lost *parentDataLostError
		assert.False(t, errors.As(err, &lost), "it shows nothing missing: %v", err)
		assert.Contains(t, err.Error(), "to check that its data objects are stored")
	})

	t.Run("a role that can't list", func(t *testing.T) {
		assert.NoError(t, checkIncrementalParentData(ctx, io.Discard, nil, parentRole{}, local, readAs(nil, denied)),
			"it has no snapshot to check against")
	})
}
