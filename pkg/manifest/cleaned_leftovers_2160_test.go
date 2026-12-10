package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leftoverLister lists keys, as listedKeys does, but denies a listing of
// any prefix in denied, and counts its requests.
type leftoverLister struct {
	keys     []string
	denied   map[string]bool
	requests int
}

func (l *leftoverLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.requests++
	prefix := aws.ToString(in.Prefix)
	if l.denied[prefix] {
		return nil, errors.New("api error AccessDenied: Access Denied")
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, prefix) && len(out.Contents) < int(aws.ToInt32(in.MaxKeys)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestCleanedLeftoverOf pins the rule #2160 shares between a resume's sweep
// of an upload's files/ root under its prefix cleaned (#2111) and `budget
// reconcile`: what the sweep does with an object a stopped run left there
// that the manifest doesn't name, and so what reconcile counts of it. One
// with a ".", ".." or empty segment below the root, or outside it, is left
// unbooked, and asks nothing. One in a root that holds an upload's manifest,
// the upload's own, its legacy twin, one above it or one below it, is that
// upload's. One in an upload root below the upload's own that holds none is
// kept and booked (#2125 review B1′). Any other is the stopped run's, which
// the sweep deletes. A check S3 denies leaves it unchecked, with the error.
func TestCleanedLeftoverOf(t *testing.T) {
	const root = "x/y/uploads/V/files/"
	const gone, nested = root + "gone.txt", root + "wp/uploads/2024/old.jpg"
	for _, tc := range []struct {
		name, root, key string
		stored          []string        // besides the key
		denied          map[string]bool // prefixes S3 denies listing
		want            LeftoverFate
		err             bool
		requests        int // -1: any
	}{
		{name: "outside the root", key: "x/y/uploads/W/files/a.txt", want: LeftoverIgnored},
		{name: "beside files/", key: "x/y/uploads/V/g.txt", want: LeftoverIgnored},
		{name: "an empty segment below the root", key: root + "d//e.txt", want: LeftoverIgnored},
		{name: "a . segment below the root", key: root + "./f.txt", want: LeftoverIgnored},
		{name: "a .. segment below the root", key: root + "../../W/files/a.txt", want: LeftoverIgnored},
		{name: "no root, as for a prefix path.Join leaves", root: "-", key: gone, want: LeftoverIgnored},
		{name: "the stopped run's", key: gone, want: LeftoverFree, requests: -1},
		{name: "a file named like a manifest in files/ is no manifest", key: gone,
			stored: []string{root + ManifestFileNameGZ}, want: LeftoverFree, requests: -1},
		{name: "the upload's root holds a manifest", key: gone, stored: []string{"x/y/uploads/V/" + ManifestFileNameGZ},
			want: LeftoverHeld, requests: -1},
		{name: "the upload's root holds a partial manifest", key: gone,
			stored: []string{"x/y/uploads/V/" + PartialManifestFileNameGZ}, want: LeftoverHeld, requests: -1},
		{name: "its pre-#1012 twin holds a manifest", key: gone, stored: []string{"x/y//uploads/V/" + ManifestFileName},
			want: LeftoverHeld, requests: -1},
		{name: "an upload root above it holds a manifest", root: "a/uploads/A/files/y/uploads/V/files/",
			key: "a/uploads/A/files/y/uploads/V/files/gone.txt", stored: []string{"a/uploads/A/" + ManifestFileNameGZ},
			want: LeftoverHeld, requests: -1},
		{name: "in an upload root below the upload's own that holds no manifest", key: nested, want: LeftoverNested,
			requests: -1},
		{name: "in an upload root below the upload's own that holds a manifest", key: nested,
			stored: []string{root + "wp/uploads/2024/" + ManifestFileNameGZ}, want: LeftoverHeld, requests: -1},
		{name: "S3 denies the check of a root below the upload's own", key: nested,
			denied: map[string]bool{root + "wp/uploads/2024/manifest.": true}, want: LeftoverUnchecked, err: true, requests: -1},
		{name: "S3 denies the check of the upload's root", key: gone,
			denied: map[string]bool{"x/y/uploads/V/manifest.": true}, want: LeftoverUnchecked, err: true, requests: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := root
			switch tc.root {
			case "-":
				r = ""
			case "":
			default:
				r = tc.root
			}
			l := &leftoverLister{keys: append([]string{tc.key}, tc.stored...), denied: tc.denied}
			got, err := CleanedLeftoverOf(context.Background(), NewStoredUploads(l, "b"), r, tc.key)
			assert.Equal(t, tc.want, got)
			if tc.err {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "AccessDenied")
			} else {
				require.NoError(t, err)
			}
			switch tc.requests {
			case -1:
				assert.Positive(t, l.requests, "its roots are asked of")
			default:
				assert.Zero(t, l.requests, "it asks nothing")
			}
			assert.Equal(t, tc.want != LeftoverIgnored, IsCleanedLeftover(r, tc.key), "IsCleanedLeftover agrees")
		})
	}
}

// TestInUploadRootBelow pins which keys are nested in an upload root below
// an upload's own (#2125 review B1′): an uploads/<id>/<name> in the key below
// the root, but not the root itself, nor one above it or beside it.
func TestInUploadRootBelow(t *testing.T) {
	const root = "x/y/uploads/V/"
	for key, want := range map[string]bool{
		root + "files/wp/uploads/2024/old.jpg":      true,
		root + "files/d/uploads/B/files/x.txt":      true,
		root + "files/d/uploads/B/":                 false, // no name after the ID
		root + "files/a.txt":                        false,
		root + "files/myuploads/2024/a.txt":         false,
		"x/y/uploads/W/files/wp/uploads/2024/a.jpg": false,
		"a/uploads/A/files/x/y/uploads/V/files/a":   false,
	} {
		assert.Equal(t, want, InUploadRootBelow(root, key), key)
	}
}
