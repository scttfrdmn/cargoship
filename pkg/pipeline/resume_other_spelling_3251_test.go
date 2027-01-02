package pipeline

import (
	"context"
	"errors"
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

// TestRefuseResumeUnderOtherSpelling pins the #3251 review, finding 1: a
// resume looks in its upload's root under each other spelling of its
// prefix before it loads, stores or deletes anything, and refuses an object
// there, a look S3 denies, naming the grant, and one that fails. A
// ghostship cycle, whose prefix is its signed config's, isn't looked for.
func TestRefuseResumeUnderOtherSpelling(t *testing.T) {
	const id = "20261201-3251000000000001"
	root := "x//y/uploads/" + id + "/"
	for _, tc := range []struct {
		name   string
		lister *spellingsLister3251
		cycle  string
		want   []string // "" for no refusal
		looked bool
	}{
		{name: "nothing under another spelling", lister: &spellingsLister3251{}, looked: true},
		{name: "a manifest under x//y", lister: &spellingsLister3251{held: map[string]string{root: root + "manifest.json.gz"}},
			want: []string{"refusing to resume upload " + id + " under s3://b/x/y", "s3://b/" + root + "manifest.json.gz",
				"another spelling of"}, looked: true},
		{name: "a look S3 denies", lister: &spellingsLister3251{denied: map[string]bool{root: true}},
			want: []string{"refusing to resume upload " + id, root, "s3:ListBucket"}, looked: true},
		{name: "a look that fails", lister: &spellingsLister3251{err: errors.New("throttled")},
			want: []string{"refusing to resume upload " + id, "throttled"}, looked: true},
		{name: "a ghostship cycle", lister: &spellingsLister3251{held: map[string]string{root: root + "manifest.json.gz"}},
			cycle: resume.CycleGhostship},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &PipelineConfig{S3Client: tc.lister, S3Bucket: "b", S3Prefix: "x/y", ResumeUploadID: id,
				SyncCycle: tc.cycle}
			err := refuseResumeUnderOtherSpelling(context.Background(), config)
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
	t.Run("no client", func(t *testing.T) {
		require.NoError(t, refuseResumeUnderOtherSpelling(context.Background(), &PipelineConfig{ResumeUploadID: id}))
	})
}
