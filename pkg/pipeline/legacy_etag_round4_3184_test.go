package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// bareHeadStore is a foldingStore whose HEAD of bare gives the ETag with
// the quotes around it dropped, as a proxy in front of a store may for
// one key's answer and not another's.
type bareHeadStore struct {
	*foldingStore
	bare string
}

func (b *bareHeadStore) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	out, err := b.foldingStore.HeadObject(ctx, in, opts...)
	if err == nil && aws.ToString(in.Key) == b.bare {
		out.ETag = aws.String(strings.Trim(aws.ToString(out.ETag), `"`))
	}
	return out, err
}

// TestRemoveLegacyManifests_AQuotedAndABareETagOfOneObjectAreOne pins the
// #3184 review, round 4, 1. On a store that keeps the pre-#1012 key and
// current as one object, a HEAD of one gave its ETag quoted and of the
// other bare. The raw strings differed, so the key was taken for a copy and
// deleted, which deleted current. They are one ETag, so the key is current,
// and nothing is deleted.
func TestRemoveLegacyManifests_AQuotedAndABareETagOfOneObjectAreOne(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	for _, bare := range []string{legacy, current} {
		t.Run("bare at "+bare, func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: true}
			f.put(current, `"0123abcd"`, []byte("the rebalanced manifest"))
			s := &bareHeadStore{foldingStore: f, bare: bare}
			restored := false
			removed, err := RemoveLegacyManifests(context.Background(), s, "b", "backups/", "u1", current,
				func(context.Context) error { restored = true; return nil })
			if err != nil {
				t.Fatal(err)
			}
			if len(removed) != 0 || len(f.deleted) != 0 || restored {
				t.Errorf("removed %v, deleted %v, restored %v: the legacy key IS current on this store", removed,
					f.deleted, restored)
			}
			if _, ok := f.etags[f.metaKey(current)]; !ok {
				t.Error("the current manifest is gone")
			}
		})
	}
}

// TestUntoldLegacyCopies_AsTheRemovalFindsThem pins round 4, 2:
// UntoldLegacyCopies finds, by HEADs alone, the keys RemoveLegacyManifests
// keeps as untold, so a dry run says what its run keeps, and exits as it
// does, and deletes nothing. current needn't be stored yet: a key is then
// untold when its own HEAD gives no ETag.
func TestUntoldLegacyCopies_AsTheRemovalFindsThem(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	for _, tc := range []struct {
		name               string
		foldKeys           bool
		currentTag, oldTag string // what each HEAD gives; "-" is not stored
		untold             bool
	}{
		{"one object, no ETag", true, "", "-", true},
		{"one object, quotes only", true, `""`, "-", true},
		{"one object, an ETag", true, `"cur"`, "-", false},
		{"two objects, none for current", false, "", `"old"`, true},
		{"two objects, none for the copy", false, `"new"`, `""`, true},
		{"two objects, both given", false, `"new"`, `"old"`, false},
		{"current not stored yet, the copy gives none", false, "-", "", true},
		{"current not stored yet, the copy gives one", false, "-", `"old"`, false},
		{"no copy", false, "", "-", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: tc.foldKeys}
			if tc.oldTag != "-" {
				f.put(legacy, tc.oldTag, []byte("the old manifest"))
			}
			if tc.currentTag != "-" {
				f.put(current, tc.currentTag, []byte("the manifest"))
			}
			err := UntoldLegacyCopies(context.Background(), f, "b", "backups/", "u1", current)
			var untold *UntoldLegacyCopiesError
			switch {
			case tc.untold && (!errors.As(err, &untold) || len(untold.Keys) != 1 || untold.Keys[0] != legacy):
				t.Errorf("err = %v, want %s untold", err, legacy)
			case !tc.untold && err != nil:
				t.Errorf("err = %v, want none", err)
			}
			if len(f.deleted) != 0 {
				t.Errorf("deleted %v: HEADs alone", f.deleted)
			}
			if !tc.untold || tc.currentTag == "-" {
				return
			}
			// The removal it stands for keeps the same key, the same way.
			_, rerr := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
				func(context.Context) error { return nil })
			if !errors.As(rerr, &untold) || len(untold.Keys) != 1 || untold.Keys[0] != legacy {
				t.Errorf("RemoveLegacyManifests = %v, want %s untold", rerr, legacy)
			}
		})
	}
}
