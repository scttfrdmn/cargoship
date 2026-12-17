package cmd

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOrphanState_Refusal pins #1563's guard: an upload with no manifest is
// deleted only once nothing under it has been written, and no multipart
// upload under it has received a part, for orphanQuietPeriod, by S3's clock.
func TestOrphanState_Refusal(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	quiet := now.Add(-2 * orphanQuietPeriod)
	tests := []struct {
		name string
		st   *orphanState
		want string
	}{
		{"no orphan", nil, ""},
		{"quiet", &orphanState{objects: 3, written: quiet, now: now}, ""},
		{"quiet, with stale multipart uploads", &orphanState{objects: 3, written: quiet, open: openUploads{stale: make([]types.MultipartUpload, 2)}, now: now}, ""},
		{"only stale multipart uploads", &orphanState{open: openUploads{stale: make([]types.MultipartUpload, 1)}, now: now}, ""},
		{"an object written recently", &orphanState{objects: 3, written: now.Add(-time.Minute), now: now}, "an object under it was written 1m0s ago"},
		{"a manifest stored meanwhile", &orphanState{objects: 3, written: quiet, manifest: true, now: now}, "a manifest of it is stored now"},
		{"a clock ahead of S3's can't hide a write", &orphanState{objects: 1, written: now.Add(time.Minute), now: now}, "written 0s ago"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.st.refusal("20261204-orphan")
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestOpenUploads_Refusal pins #1616's guard: delete aborts the multipart
// uploads under an upload that received no part for orphanQuietPeriod, by
// S3's clock, and refuses while one is still receiving parts, whatever kind
// of upload it is.
func TestOpenUploads_Refusal(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		o    *openUploads
		want string
	}{
		{"none listed", nil, ""},
		{"none open", &openUploads{now: now}, ""},
		{"only stale ones", &openUploads{stale: make([]types.MultipartUpload, 2), now: now}, ""},
		{"a part received recently", &openUploads{active: now.Add(-30 * time.Second), now: now}, "received a part 30s ago"},
		{"a clock ahead of S3's can't hide a part", &openUploads{active: now.Add(time.Minute), now: now}, "received a part 0s ago"},
		{"it names the one receiving parts (#2511 review, N1)", &openUploads{active: now.Add(-30 * time.Second),
			activeKey: "/x/uploads/20261204-open/shard-0/c.tar.zst", now: now},
			"a multipart upload at s3://b//x/uploads/20261204-open/shard-0/c.tar.zst received a part 30s ago"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.o.refusal("b", "20261204-open")
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "may still be running")
		})
	}
}

// TestIncompleteDeleteError: an upload whose objects S3 refused to delete,
// or whose multipart uploads it refused to abort, says which (#1029, #1616).
func TestIncompleteDeleteError(t *testing.T) {
	assert.EqualError(t, incompleteDeleteError("u1", 2, 5), "deletion incomplete: 2 of 5 object(s) of upload u1 could not be deleted")
	assert.EqualError(t, abortRefusedError("uploads/u1/", 1),
		"deletion stopped, nothing was deleted: 1 multipart upload(s) under uploads/u1/ could not be aborted, so S3 still bills their parts")
}

// TestMPUPlaces pins N1 and I3 of the #2511 review: delete's messages about
// an upload's multipart uploads named its own uploads/<id>/ for one under
// its rooted root /p/uploads/<id>/ (#2484), and the remedy for a refused
// abort named s3:AbortMultipartUpload "under uploads/<id>/", which a role
// whose object actions are granted on b/p/* has. That action is granted per
// object key, and b/p/* doesn't cover b//p/.
func TestMPUPlaces(t *testing.T) {
	p := mpuPlaces{bucket: "b", prefix: "x", uploadID: "u1", rooted: []string{"/x/uploads/u1/"}}
	own, rooted := "x/uploads/u1/shard-0/c.tar.zst", "/x/uploads/u1/shard-3/c.tar.zst"
	for _, tc := range []struct {
		name          string
		keys          []string
		where, grants string
	}{
		{"its own root", []string{own}, "uploads/u1/", "arn:aws:s3:::b/x/uploads/u1/*"},
		{"the rooted root", []string{rooted}, "s3://b//x/uploads/u1/",
			"arn:aws:s3:::b//x/uploads/u1/* (a grant on arn:aws:s3:::b/x/* doesn't cover a key under s3://b//x/)"},
		{"both", []string{rooted, own}, "uploads/u1/ and s3://b//x/uploads/u1/",
			"arn:aws:s3:::b/x/uploads/u1/* and arn:aws:s3:::b//x/uploads/u1/* (a grant on arn:aws:s3:::b/x/* doesn't " +
				"cover a key under s3://b//x/)"},
		{"a sibling is under none", []string{"/x/uploads/u1X/shard-0/c.tar.zst"}, "uploads/u1/", "arn:aws:s3:::b/x/uploads/u1/*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.where, p.where(tc.keys))
			assert.Equal(t, tc.grants, p.grants(tc.keys))
		})
	}
}
