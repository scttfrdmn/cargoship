package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// resumedUploadU is a direct upload's manifest read from x//j: upload U of
// /src, whose files it records as typed, at x//j/uploads/U/files/…, as a
// resume with #2052 stores them, with the keys of those files, and the keys
// a run before #2052 that stopped before its first partial-manifest save
// stored copies of them at, under x/j, the prefix path.Join cleaned (#2126):
// a.txt's and b.txt's, and wp/uploads/2024/c.txt's (nested), which is in an
// upload root below U's there. d.txt has no copy, and gone.txt, which the
// manifest doesn't name, is a copy of none of its files.
func resumedUploadU() (m *manifest.Manifest, files, copies []string, nested, gone string) {
	m = &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "U", Bucket: "b", Prefix: "x//j", SourcePath: "/src"}
	for _, rel := range []string{"a.txt", "b.txt", "d.txt", "wp/uploads/2024/c.txt"} {
		key := "x//j/uploads/U/files/" + rel
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + rel, S3Key: key, Size: 1})
		files = append(files, key)
	}
	return m, files, []string{"x/j/uploads/U/files/a.txt", "x/j/uploads/U/files/b.txt"},
		"x/j/uploads/U/files/wp/uploads/2024/c.txt", "x/j/uploads/U/files/gone.txt"
}

// copyRoots2126 are what the root the copies are in, x/j/uploads/U/, holds
// besides them: nothing, an upload's final manifest, or a partial one. With
// either manifest, the copies may be that upload's (#2088 review H1).
var copyRoots2126 = []struct {
	name    string
	stored  string // a manifest object stored in x/j/uploads/U/, or ""
	another bool
}{
	{name: "no manifest in their root"},
	{name: "an upload's manifest in their root", stored: "x/j/uploads/U/manifest.json.gz", another: true},
	{name: "a partial manifest in their root", stored: "x/j/uploads/U/manifest.partial.json.gz", another: true},
}

// storedU2126 is what the bucket holds for resumedUploadU under one of
// copyRoots2126: the files and the manifest as typed, the copies, the nested
// copy and gone.txt, and the root's manifest, if any.
func storedU2126(stored string) map[string]int64 {
	m, files, copies, nested, gone := resumedUploadU()
	objects := map[string]int64{manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ): 1, nested: 1, gone: 1}
	for _, k := range append(files, copies...) {
		objects[k] = 1
	}
	if stored != "" {
		objects[stored] = 1
	}
	return objects
}

// TestDelete_TakesTheCleanedCopiesOfTheUploadsFiles pins #2126 for delete's
// keys. A resume with #2052 of a direct upload a run before it stopped
// before its first partial-manifest save keeps that run's copy of each file
// it stored again, under the prefix path.Join cleaned (#2125). The manifest
// records the file as typed, so delete named only that key, and left the
// copy, billed. Delete removes every file of the upload, so it takes each
// copy of one, which one LIST of the root they are in finds, and deletes it
// under #2088 review H1's binding: when no upload's manifest, final or
// partial, is stored in a root it is in. A copy in a root below the upload's
// there is kept, whatever its root holds (#2125 review B1′); gone.txt, a copy
// of no file the manifest names, isn't one of its keys.
func TestDelete_TakesTheCleanedCopiesOfTheUploadsFiles(t *testing.T) {
	for _, tc := range copyRoots2126 {
		t.Run(tc.name, func(t *testing.T) {
			m, files, copies, nested, gone := resumedUploadU()
			keys := uploadObjectKeys(m, m.Prefix)
			require.Subset(t, keys, files, "the files are read as typed")
			assert.Subset(t, keys, append([]string{nested}, copies...), "delete takes their copies")
			assert.NotContains(t, keys, gone)

			f := &fakeLister{pageSize: 1000, objects: storedU2126(tc.stored)}
			priors := uploadPriorKeys(m, m.Prefix)
			present, _, err := existingObjects(context.Background(), f, "b", m.Prefix, keys, priors)
			require.NoError(t, err)
			root := slices.DeleteFunc(slices.Clone(f.prefixes), func(p string) bool { return p != "x/j/uploads/U/files/" })
			assert.Len(t, root, 1, "one LIST of the copies' root: %v", f.prefixes)
			deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), present.only(keys),
				priors, uploadOwnObjectKeys(m, m.Prefix), present)
			require.NoError(t, err)
			wantDeleted, wantKept := append(slices.Clone(files), copies...), []string{nested}
			if tc.another {
				wantDeleted, wantKept = files, append([]string{nested}, copies...)
			}
			assert.ElementsMatch(t, wantDeleted, deletable)
			assert.ElementsMatch(t, wantKept, kept)
		})
	}
}

// TestPrune_TakesTheCleanedCopiesOfThePrunedFilesAlone is the delete pin's
// for dataset prune, with the case delete never meets: a copy whose file a
// kept version reads. A store can hold the copy's key and its file's as one
// object, so deleting the copy could delete the file. Prune takes the copy
// only of a file it deletes: not of one a kept version references
// (KeepObjectKeys), and not of one another manifest there names
// (keysNotNamedBy), which it keeps too.
func TestPrune_TakesTheCleanedCopiesOfThePrunedFilesAlone(t *testing.T) {
	m, files, copies, nested, gone := resumedUploadU()
	plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{m}, KeepObjectKeys: map[string]bool{files[1]: true}}
	priors := plan.PrunablePriorKeys()
	keys := pruneDeletionKeys(m.Prefix, plan)
	assert.Subset(t, keys, []string{copies[0], nested}, "prune takes the copies of the files it deletes")
	assert.NotContains(t, keys, copies[1], "not of one a kept version reads")
	assert.NotContains(t, keys, gone)
	assert.Contains(t, priors, copies[0], "H1 binds the copy")
	assert.True(t, plan.PrunableOwnObjectKeys()[nested], "and B1′ keeps the nested one")

	// Another manifest there names a.txt: prune keeps it, and its copy.
	named := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "W", Bucket: "b", Prefix: m.Prefix, SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: files[0], Size: 1}}}
	left := keysNotNamedBy(keys, []*manifest.Manifest{m, named}, plan.Prune, m.Prefix)
	assert.NotContains(t, left, files[0])
	assert.NotContains(t, left, copies[0], "nor the copy of a file another manifest names")

	for _, tc := range copyRoots2126 {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeLister{pageSize: 1000, objects: storedU2126(tc.stored)}
			present, _, err := existingObjects(context.Background(), f, "b", m.Prefix, keys, priors)
			require.NoError(t, err)
			deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), present.only(keys),
				priors, plan.PrunableOwnObjectKeys(), present)
			require.NoError(t, err)
			assert.Equal(t, !tc.another, slices.Contains(deletable, copies[0]),
				"a.txt's copy is deleted unless a manifest is in its root: %v", deletable)
			assert.Contains(t, kept, nested)
			assert.NotContains(t, deletable, copies[1])
		})
	}
}

// TestTagExisting_TagsTheCleanedCopiesOfTheUploadsFiles is the delete pin's
// for lifecycle tag-existing: it tags each copy as it tags the file, under
// the same binding, so a rule that covers the copy tiers it with the file.
// One it keeps, nested or in a root that holds a manifest, isn't tagged and
// isn't a failure, and one that isn't stored is no object. --json counts the
// copies it tagged among the objects and names those it kept.
func TestTagExisting_TagsTheCleanedCopiesOfTheUploadsFiles(t *testing.T) {
	for _, tc := range copyRoots2126 {
		t.Run(tc.name, func(t *testing.T) {
			m, files, copies, nested, gone := resumedUploadU()
			tags := map[string]map[string]string{}
			for k := range storedU2126(tc.stored) {
				tags[k] = map[string]string{}
			}
			f := &fakeTagging{tags: tags}
			report := &tagExistingReport{Bucket: "b", Prefix: m.Prefix}
			tagExistingObjects(context.Background(), f, "b", dataObjectKeys([]*manifest.Manifest{m}, m.Prefix), false, report)

			wantTagged, wantKept := append(slices.Clone(files), copies...), []any{nested}
			if tc.another {
				wantTagged, wantKept = files, []any{copies[0], copies[1], nested}
			}
			assert.ElementsMatch(t, wantTagged, f.puts)
			assert.NotContains(t, f.puts, gone)
			var got map[string]any
			b, err := json.Marshal(report)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(b, &got))
			assert.Equal(t, float64(len(wantTagged)-len(files)), got["cleaned_copies"], "%s", b)
			named, _ := got["kept_cleaned_copies"].([]any)
			assert.ElementsMatch(t, wantKept, named, "%s", b)
			assert.Equal(t, float64(len(wantTagged)), got["objects"], "%s", b)
			assert.Equal(t, float64(len(wantTagged)), got["tagged"], "%s", b)
			assert.Equal(t, float64(0), got["failed"], "d.txt has no copy, which is no failure: %s", b)
		})
	}
}

// refusingLister is a fakeLister that fails each LIST of a prefix in refuse
// with its error.
type refusingLister struct {
	fakeLister
	refuse map[string]error
}

func (f *refusingLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if err := f.refuse[aws.ToString(in.Prefix)]; err != nil {
		f.prefixes = append(f.prefixes, aws.ToString(in.Prefix))
		return nil, err
	}
	return f.fakeLister.ListObjectsV2(ctx, in, opts...)
}

// TestListableCopies pins which copies delete and prune look for (#2126):
// those in a files/ root under the prefix cleaned that holds an object,
// asked once a root, with a one-key LIST. Neither listed there for an
// upload stored since v0.52.0, which a role whose s3:ListBucket has an
// s3:prefix condition on the prefix as typed may not, so a root S3 denies
// leaves its copies out, named, and fails nothing. Another error fails.
func TestListableCopies(t *testing.T) {
	const (
		ua, ub = "x/j/uploads/U/files/a.txt", "x/j/uploads/U/files/wp/uploads/2024/c.txt"
		va     = "x/j/uploads/V/files/a.txt"
		ru, rv = "x/j/uploads/U/files/", "x/j/uploads/V/files/"
	)
	copies := map[string]bool{ua: false, ub: true, va: false}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	for _, tc := range []struct {
		name       string
		stored     []string
		refuse     map[string]error
		want       map[string]bool
		wantDenied int
		wantErr    bool
	}{
		{name: "roots that hold objects", stored: []string{ua, va}, want: copies},
		{name: "a root that holds none", stored: []string{ua}, want: map[string]bool{ua: false, ub: true}},
		{name: "a root S3 denies", stored: []string{ua, va}, refuse: map[string]error{ru: denied},
			want: map[string]bool{va: false}, wantDenied: 1},
		{name: "a root it can't list otherwise", stored: []string{ua, va}, refuse: map[string]error{rv: errors.New("SlowDown")},
			wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &refusingLister{fakeLister: fakeLister{objects: map[string]int64{}, pageSize: 1000}, refuse: tc.refuse}
			for _, k := range tc.stored {
				f.objects[k] = 1
			}
			got, gotDenied, err := listableCopies(context.Background(), f, "b", "x//j", copies)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), rv)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			require.Len(t, gotDenied, tc.wantDenied)
			if tc.wantDenied > 0 {
				assert.Contains(t, gotDenied[0], "s3://b/"+ru)
			}
			assert.ElementsMatch(t, []string{ru, rv}, f.prefixes, "one LIST a root")
		})
	}
}

// refusingTagging is a fakeTagging that fails each LIST of a prefix in
// refuse with its error.
type refusingTagging struct {
	*fakeTagging
	refuse map[string]error
}

func (f *refusingTagging) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if err := f.refuse[aws.ToString(in.Prefix)]; err != nil {
		return nil, err
	}
	return f.fakeTagging.ListObjectsV2(ctx, in, opts...)
}

// TestTagExisting_ARootOfTheCopiesItCantList is TestListableCopies for
// lifecycle tag-existing: a root of the copies it can't list leaves them
// untagged and is reported, and fails the run unless S3 denied it.
func TestTagExisting_ARootOfTheCopiesItCantList(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantFail bool
	}{
		{name: "S3 denies it", err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}},
		{name: "another error", err: errors.New("SlowDown"), wantFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, files, _, _, _ := resumedUploadU()
			tags := map[string]map[string]string{}
			for k := range storedU2126("") {
				tags[k] = map[string]string{}
			}
			f := &refusingTagging{fakeTagging: &fakeTagging{tags: tags}, refuse: map[string]error{"x/j/uploads/U/files/": tc.err}}
			report := &tagExistingReport{Bucket: "b", Prefix: m.Prefix}
			tagExistingObjects(context.Background(), f, "b", dataObjectKeys([]*manifest.Manifest{m}, m.Prefix), false, report)

			assert.ElementsMatch(t, files, f.puts, "the files are tagged, and no copy")
			assert.Zero(t, report.CleanedCopies)
			require.Len(t, report.CleanedCopyErrors, 1)
			assert.Contains(t, report.CleanedCopyErrors[0], "s3://b/x/j/uploads/U/files/")
			var out bytes.Buffer
			require.NoError(t, printTagExistingReport(&out, report, false))
			assert.Contains(t, out.String(), "unlisted copies: 1 root(s)")
			err := tagExistingError(report, nil)
			if !tc.wantFail {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "could not be listed")
		})
	}
}
