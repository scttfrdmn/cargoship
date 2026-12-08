package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answeringDeleter answers each DeleteObjects with the keys of the request
// it lists deleted and those it lists refused, and records whether the
// request was quiet.
type answeringDeleter struct {
	deleted, refused map[string]bool
	quiet            []bool
}

func (d *answeringDeleter) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	d.quiet = append(d.quiet, aws.ToBool(in.Delete.Quiet))
	out := &s3.DeleteObjectsOutput{}
	for _, o := range in.Delete.Objects {
		k := aws.ToString(o.Key)
		switch {
		case d.refused[k]:
			out.Errors = append(out.Errors, types.Error{Key: o.Key, Code: aws.String("AccessDenied"), Message: aws.String("Access Denied")})
		case d.deleted[k]:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: o.Key})
		}
	}
	return out, nil
}

// TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted pins #2015. In
// Quiet mode a DeleteObjects answer lists only the keys it couldn't delete,
// and deleteKeyBatches counted every other key deleted: an answer that
// listed nothing, from an endpoint that deleted nothing, read as every key
// deleted, and its keys as confirmed. It asks for each key's result, counts
// a key deleted only when the answer lists it so, and reports a key the
// answer doesn't list as a per-key error, which confirmedKeys leaves out.
func TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted(t *testing.T) {
	keys := []string{"p/uploads/u/a", "p/uploads/u/b", "p/uploads/u/c"}
	for _, tc := range []struct {
		name             string
		deleted, refused []string
		wantDeleted      []string
		wantFailed       map[string]string // key: code
	}{
		{name: "each key listed deleted", deleted: keys, wantDeleted: keys, wantFailed: map[string]string{}},
		{name: "an answer that lists nothing confirms nothing", wantFailed: map[string]string{
			keys[0]: "NotConfirmed", keys[1]: "NotConfirmed", keys[2]: "NotConfirmed"}},
		{name: "one deleted, one refused, one not listed", deleted: keys[:1], refused: keys[1:2],
			wantDeleted: keys[:1], wantFailed: map[string]string{keys[1]: "AccessDenied", keys[2]: "NotConfirmed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := func(ks []string) map[string]bool {
				m := map[string]bool{}
				for _, k := range ks {
					m[k] = true
				}
				return m
			}
			d := &answeringDeleter{deleted: set(tc.deleted), refused: set(tc.refused)}
			n, failed, err := deleteKeyBatches(context.Background(), d, "b", keys, 0, nil)
			require.NoError(t, err)
			assert.Equal(t, []bool{false}, d.quiet, "each key's result is asked for")
			assert.Equal(t, len(tc.wantDeleted), n)
			got := map[string]string{}
			for _, e := range failed {
				got[aws.ToString(e.Key)] = aws.ToString(e.Code)
			}
			assert.Equal(t, tc.wantFailed, got)
			want := tc.wantDeleted
			if want == nil {
				want = []string{}
			}
			assert.Equal(t, want, confirmedKeys(keys, n, failed), "what is confirmed deleted")
		})
	}
}
