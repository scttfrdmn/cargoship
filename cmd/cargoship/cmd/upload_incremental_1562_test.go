package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVersionFromHead pins #1562's numbering: an `upload --incremental`
// version is numbered after its dataset's HEAD, whichever version
// --prev-manifest names, and says so when that isn't HEAD. Another dataset's
// versions don't count. When the destination can't be listed, the number after
// --prev-manifest's stands, with a warning.
func TestVersionFromHead(t *testing.T) {
	v1 := &manifest.Manifest{UploadID: "u1", DatasetID: "D", VersionOrdinal: 1}
	v2 := &manifest.Manifest{UploadID: "u2", DatasetID: "D", VersionOrdinal: 2, PreviousManifestID: "u1"}
	other := &manifest.Manifest{UploadID: "e9", DatasetID: "E", VersionOrdinal: 9}
	all := []*manifest.Manifest{v1, v2, other}
	listed := func(ms []*manifest.Manifest, err error) func(context.Context) ([]*manifest.Manifest, error) {
		return func(context.Context) ([]*manifest.Manifest, error) { return ms, err }
	}
	unreadable := &manifest.UnreadableManifestsError{Bucket: "b", Manifests: []manifest.UnreadableManifest{{UploadID: "u3", Err: errors.New("cargoship-test corrupt")}}}
	// #1652 review: a fork of v2, another version 2 built on v1.
	sibling := &manifest.Manifest{UploadID: "u2b", DatasetID: "D", VersionOrdinal: 2, PreviousManifestID: "u1"}
	prevUnreadable := &manifest.UnreadableManifestsError{Bucket: "b", Manifests: []manifest.UnreadableManifest{
		{UploadID: "u2", Err: errors.New("cargoship-test corrupt")}, {UploadID: "u3", Err: errors.New("cargoship-test corrupt")}}}

	tests := []struct {
		name     string
		prev     *manifest.Manifest
		list     func(context.Context) ([]*manifest.Manifest, error)
		want     int
		warnings []string
		heads    datasetHeads // #1652 review: what it is held to besides --prev-manifest
	}{
		// other, version 9 of dataset E, is in all: it doesn't count.
		{"on HEAD", v2, listed(all, nil), 3, nil, datasetHeads{}},
		{"on an older version", v1, listed(all, nil), 3, []string{"--prev-manifest is version 1 of dataset D, whose newest version is 2", "builds on version 1"},
			datasetHeads{versions: []*manifest.Manifest{v2}}},
		{"the destination can't be listed", v1, listed(nil, errors.New("cargoship-test AccessDenied")), 2,
			[]string{"can't be listed", "numbered 2, after --prev-manifest's"}, datasetHeads{}},
		{"some manifests can't be read", v1, listed(all, unreadable), 3,
			[]string{"1 manifest(s) under the destination can't be read", "--prev-manifest is version 1"},
			datasetHeads{versions: []*manifest.Manifest{v2}, unread: unreadable.Manifests}},
		{"on HEAD, with a sibling", v2, listed([]*manifest.Manifest{v1, v2, sibling, other}, nil), 3, nil,
			datasetHeads{versions: []*manifest.Manifest{sibling}}},
		{"its own manifest can't be read", v2, listed([]*manifest.Manifest{v1}, prevUnreadable), 3,
			[]string{"2 manifest(s) under the destination can't be read"},
			datasetHeads{unread: prevUnreadable.Manifests[1:]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := &incrementalPlan{prev: tt.prev, prevUploadID: tt.prev.UploadID, datasetID: "D", versionOrdinal: tt.prev.VersionOrdinal + 1}
			var warn bytes.Buffer
			id, ord, heads := versionFromHead(context.Background(), &warn, plan, tt.list)
			assert.Equal(t, "D", id)
			assert.Equal(t, tt.want, ord)
			assert.Equal(t, tt.heads, heads)
			if len(tt.warnings) == 0 {
				assert.Empty(t, warn.String())
			}
			for _, w := range tt.warnings {
				assert.Contains(t, warn.String(), w)
			}
		})
	}
}

// deniedS3 is a client every request of which S3 refuses with code, before it
// leaves the process.
func deniedS3(code string) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("cargoshipTestDeny", func(context.Context, middleware.InitializeInput,
		middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: code, Message: "cargoship-test " + code}
	})
	return s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}}, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(deny, middleware.After) })
	})
}

// TestIncrementalParent_WriteOnlyRoleWarns: a role that may write but not
// list (a fleet writer, #1024) can't record the parent, so it isn't checked
// again; the upload goes ahead, with a warning, as --prev-manifest's
// location check does (#1087). Any other failure to list fails the upload.
func TestIncrementalParent_WriteOnlyRoleWarns(t *testing.T) {
	var warn bytes.Buffer
	p, err := incrementalParent(context.Background(), &warn, deniedS3("AccessDenied"), "b", "p", "u1")
	require.NoError(t, err)
	assert.Nil(t, p)
	assert.Contains(t, warn.String(), "can't be listed")
	assert.Nil(t, incrementalGuard(p, nil), "no parent, no guard")

	warn.Reset()
	_, err = incrementalParent(context.Background(), &warn, deniedS3("InternalError"), "b", "p", "u1")
	require.Error(t, err)
	assert.Empty(t, warn.String())
}

// TestIncrementalParentError_SaysUpload: the refusal names the parent and
// --prev-manifest, not sync, and still unwraps to the shared check's error.
func TestIncrementalParentError_SaysUpload(t *testing.T) {
	changed := &parentChangedError{uploadID: "u1", what: "was deleted"}
	err := incrementalParentError(changed)
	assert.Contains(t, err.Error(), "upload u1, --prev-manifest")
	assert.NotContains(t, err.Error(), "sync")
	var got *parentChangedError
	assert.True(t, errors.As(err, &got))
	assert.Same(t, changed, got)
}
