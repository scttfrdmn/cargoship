package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestLegacyChunksError_SaysARestoreReadsTheChunks pins #1757's round-1
// review, N9: the full version a chain with pre-#1012 "//" chunks gets said
// a restore can't reach them. A restore reads them there since #1113.
func TestLegacyChunksError_SaysARestoreReadsTheChunks(t *testing.T) {
	msg := (&legacyChunksError{uploadID: "20200101-legacy01", prefix: "p/"}).Error()
	t.Log(msg)
	assert.NotContains(t, msg, "can't reach")
	assert.Contains(t, msg, "a restore reads them")
	assert.Contains(t, msg, "full version")
}

// TestLegacyChunksError_SaysWhereTheChunksAre pins what the full version of
// #1012 says of the version it doesn't build on (#2139 review). A chunked
// version that records the prefix "p/" stored its chunks at "//" keys. One
// that records "/p" didn't: a release before v0.44.0 stored them under
// /p/uploads/<id>/, or they were moved, or this is a copy read from another
// prefix, and the warning said they "sit at "//" keys" all the same.
func TestLegacyChunksError_SaysWhereTheChunksAre(t *testing.T) {
	const id = "20200101-legacy01"
	for _, tc := range []struct {
		name         string
		e            legacyChunksError
		want, clause string
	}{
		{name: `"//" keys`, e: legacyChunksError{prefix: "p/"},
			want: `written under the prefix "p/", before #1012, so its chunks sit at "//" keys; a restore reads ` +
				`them there (#1113)`,
			clause: legacyChunksClause},
		{name: "held rooted", e: legacyChunksError{prefix: "/p", bucket: "b", readPrefix: "p", held: true},
			want: `records the prefix "/p", which a release before v0.44.0 saved for an upload to s3://b//p, and ` +
				"`create upload` before v0.45.0 for --prefix /p (#2132), and objects of it are under " +
				"s3://b//p/uploads/" + id + "/, where a restore reads its chunks; a sync doesn't build on a chunked " +
				"version that records that prefix, so this uploads a full version",
			clause: `has a chunked version, upload ` + id + `, that records the prefix "/p", which a release before ` +
				"v0.44.0 saved for an upload to s3://b//p, and `create upload` before v0.45.0 for --prefix /p (#2132)"},
		{name: "listing failed", e: legacyChunksError{prefix: "/p", bucket: "b", readPrefix: "p", held: true,
			listErr: errors.New("list s3://b//p/uploads/" + id + "/: AccessDenied")},
			want: "and the listing of where that release stored its objects failed (list s3://b//p/uploads/" + id +
				"/: AccessDenied), so they may be there, where a restore looks for its chunks first",
			clause: `has a chunked version, upload ` + id + `, that records the prefix "/p"`},
		{name: "moved", e: legacyChunksError{prefix: "/p", bucket: "b", readPrefix: "p"},
			want:   "(#2132), and a restore reads its chunks under s3://b/p/uploads/" + id + "/, with its manifest",
			clause: `has a chunked version, upload ` + id + `, that records the prefix "/p"`},
		{name: "a copy", e: legacyChunksError{prefix: "/p", bucket: "b", readPrefix: "y"},
			want:   "(#2132), and a restore reads its chunks under s3://b/y/uploads/" + id + "/, with its manifest",
			clause: `has a chunked version, upload ` + id + `, that records the prefix "/p"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.e.uploadID = id
			msg := tc.e.Error()
			t.Log(msg)
			assert.Contains(t, msg, "previous version "+id+" ")
			assert.Contains(t, msg, tc.want)
			assert.Contains(t, msg, "which stores every file at the keys cargoship writes now")
			clause := tc.e.chainClause()
			assert.Contains(t, clause, tc.clause)
			if tc.e.prefix != "p/" {
				assert.NotContains(t, msg, `"//" keys`)
				assert.NotContains(t, clause, `"//" keys`)
			}
		})
	}
}

// TestRefuseEmptyForce_SaysWhatOfTheChainASyncDoesntBuildOn pins the
// refusal of a full version of an empty source on a legacy chain (#1642):
// it names the chain's "//" chunks, or, on a chain with a chunked version
// that records "/p", that version (#2139 review).
func TestRefuseEmptyForce_SaysWhatOfTheChainASyncDoesntBuildOn(t *testing.T) {
	replaced := &manifest.Manifest{UploadID: "u-1642", Files: []manifest.FileEntry{{Path: "/src/a.txt"}}}
	rooted := (&legacyChunksError{uploadID: "u-2132", prefix: "/p", bucket: "b", readPrefix: "p", held: true}).chainClause()
	for _, tc := range []struct {
		name, clause, want string
	}{
		{name: `"//" keys`, want: `The dataset's chain has chunks at the "//" keys cargoship wrote before #1012, ` +
			"which a sync doesn't build on, so a sync can't record the files deleted either"},
		{name: "rooted", clause: rooted, want: `The dataset's chain has a chunked version, upload u-2132, that ` +
			`records the prefix "/p", which a release before v0.44.0 saved for an upload to s3://b//p, and ` +
			"`create upload` before v0.45.0 for --prefix /p (#2132), which a sync doesn't build on, so a sync " +
			"can't record the files deleted either"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseEmptyForce(context.Background(), false, "/src", nil, replaced, []*manifest.Manifest{replaced},
				replaced, tc.clause)
			assert.ErrorContains(t, err, "refusing to upload a full version of /src in place of upload u-1642")
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "delete the dataset's versions with `cargoship delete`")
			if tc.clause != "" {
				assert.NotContains(t, err.Error(), `"//" keys`)
			}
		})
	}
}
