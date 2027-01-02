package pipeline

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// spellingsLister3251 answers each LIST of a prefix under which it holds a
// key with that key, one it denies with AccessDenied, and one it fails with
// err; it records each prefix listed.
type spellingsLister3251 struct {
	held   map[string]string // listed prefix -> the key it holds
	denied map[string]bool
	err    error
	listed []string
}

func (l *spellingsLister3251) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p := aws.ToString(in.Prefix)
	l.listed = append(l.listed, p)
	switch {
	case l.err != nil:
		return nil, l.err
	case l.denied[p]:
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	case l.held[p] != "":
		return &s3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String(l.held[p])}}}, nil
	}
	return &s3.ListObjectsV2Output{}, nil
}

// TestRefuseUnprovenResume pins the #3251 review's findings 1 and 2, and
// the delta review's. A resume whose upload ID no post-floor record proves
// came from this release, a typed --upload-id with no local state of this
// destination and no saved progress, looks in the upload's roots where a
// release before v0.58.0 may have stored it, under each other spelling of
// the prefix and in each pre-floor tree (manifest.CheckOldLayouts, the look
// delete, scuttle and purge make), before it stores or deletes anything, and
// refuses an object there, a look S3 denies, naming the grant, and one that
// fails. A local state this release saved of the destination proves the ID
// came from a run of this release there, which writes only there: that
// resume isn't looked for, so a role whose listing is scoped to the prefix
// resumes it. A ghostship cycle is judged as any other resume.
func TestRefuseUnprovenResume(t *testing.T) {
	const id = "20261201-3251000000000001"
	spelled := "x//y/uploads/" + id + "/"
	tree := "x/y//uploads/" + id + "/"
	for _, tc := range []struct {
		name   string
		lister *spellingsLister3251
		state  string // the prefix of the local state saved of the upload in bucket b; "" for none
		cycle  string
		want   []string // "" for no refusal
		looked bool
	}{
		{name: "nothing where an older release stored it", lister: &spellingsLister3251{}, looked: true},
		{name: "a manifest under x//y", lister: &spellingsLister3251{held: map[string]string{
			spelled: spelled + "manifest.json.gz"}},
			want: []string{"refusing to resume upload " + id + " under s3://b/x/y", "s3://b/" + spelled + "manifest.json.gz",
				"another spelling of"}, looked: true},
		{name: "a manifest in the pre-floor tree x/y//uploads/", lister: &spellingsLister3251{held: map[string]string{
			tree: tree + "manifest.json.gz"}},
			want: []string{"refusing to resume upload " + id + " under s3://b/x/y", "s3://b/" + tree + "manifest.json.gz",
				"where a release before v0.58.0 stored the uploads of"}, looked: true},
		{name: "a look S3 denies", lister: &spellingsLister3251{denied: map[string]bool{spelled: true}},
			want: []string{"refusing to resume upload " + id, spelled, "s3:ListBucket"}, looked: true},
		{name: "a look that fails", lister: &spellingsLister3251{err: errors.New("throttled")},
			want: []string{"refusing to resume upload " + id, "throttled"}, looked: true},
		{name: "a local state of this destination", state: "x/y", lister: &spellingsLister3251{
			held: map[string]string{spelled: spelled + "manifest.json.gz"}, denied: map[string]bool{tree: true}}},
		{name: "a local state of another destination", state: "x/z", lister: &spellingsLister3251{
			denied: map[string]bool{tree: true}},
			want: []string{"refusing to resume upload " + id, tree, "s3:ListBucket"}, looked: true},
		{name: "a ghostship cycle with no local state", cycle: resume.CycleGhostship, lister: &spellingsLister3251{
			held: map[string]string{spelled: spelled + "manifest.json.gz"}},
			want: []string{"refusing to resume upload " + id, "another spelling of"}, looked: true},
		{name: "a ghostship cycle's local state", cycle: resume.CycleGhostship, state: "x/y",
			lister: &spellingsLister3251{denied: map[string]bool{spelled: true, tree: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.state != "" {
				require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: tc.state,
					SourceDir: t.TempDir(), Settings: &resume.UploadSettings{Cycle: tc.cycle}}))
				t.Cleanup(func() { _ = resume.DeleteState(id) })
			}
			config := &PipelineConfig{S3Client: tc.lister, S3Bucket: "b", S3Prefix: "x/y", ResumeUploadID: id,
				SyncCycle: tc.cycle}
			err := refuseUnprovenResume(context.Background(), config)
			assert.Equal(t, tc.looked, len(tc.lister.listed) > 0, "listed %q", tc.lister.listed)
			if len(tc.want) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
			}
			if strings.Contains(tc.name, "manifest") {
				assert.True(t, floor.Refused(err), "refused as the floor refuses: %v", err)
			}
		})
	}
	t.Run("the roots it looks in", func(t *testing.T) {
		l := &spellingsLister3251{}
		require.NoError(t, refuseUnprovenResume(context.Background(),
			&PipelineConfig{S3Client: l, S3Bucket: "b", S3Prefix: "x/y", ResumeUploadID: id}))
		for _, root := range []string{tree, "/x/y/uploads/" + id + "/", "/x/y//uploads/" + id + "/", spelled,
			"x/./y/uploads/" + id + "/", "./x/y/uploads/" + id + "/", "x/y/./uploads/" + id + "/"} {
			assert.True(t, slices.Contains(l.listed, root), "%s is looked in; listed %q", root, l.listed)
		}
	})
	t.Run("no client", func(t *testing.T) {
		require.NoError(t, refuseUnprovenResume(context.Background(), &PipelineConfig{ResumeUploadID: id}))
	})
}
