package cmd

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNestedRootsOf pins which upload roots of a key delete takes for those
// of an upload stored inside the one it deletes (#2877): those inside one of
// its own roots, the deepest first, in every spelling, and none for the
// upload's own objects.
func TestNestedRootsOf(t *testing.T) {
	own := uploadRoots("p", "A")
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"p/uploads/A/shard-0/chunk-0.tar.zst", nil},
		{"p/uploads/A/files/a.txt", nil},
		{"p/uploads/A/manifest.json.gz", nil},
		{"p/uploads/A/inner/uploads/B/manifest.json.gz",
			[]string{"p/uploads/A/inner/uploads/B/", "p/uploads/A/inner//uploads/B/"}},
		{"p/uploads/A/inner/uploads/B/x/uploads/C/f",
			[]string{"p/uploads/A/inner/uploads/B/x/uploads/C/", "p/uploads/A/inner/uploads/B/x//uploads/C/",
				"p/uploads/A/inner/uploads/B/", "p/uploads/A/inner//uploads/B/"}},
		{"p//uploads/A/inner/uploads/B/f", []string{"p//uploads/A/inner/uploads/B/", "p//uploads/A/inner//uploads/B/"}},
		{"q/uploads/B/f", nil}, // not under A
	} {
		assert.Equal(t, tc.want, nestedRootsOf(own, tc.key), tc.key)
	}
}

// TestHeldNestedRoots pins that a root inside the upload's own holds an
// upload's manifest when the listing has an object with a manifest object's
// name directly in it, and not for one further down, or in the upload's own
// root, or named otherwise.
func TestHeldNestedRoots(t *testing.T) {
	own := uploadRoots("p", "A")
	listed := existingSet{
		"p/uploads/A/manifest.json.gz":                          1, // the upload's own
		"p/uploads/A/inner/uploads/B/manifest.json.gz":          1,
		"p/uploads/A/inner/uploads/B/files/x/manifest.json":     1, // a file of B's, deeper
		"p/uploads/A/inner/uploads/C/manifest.txt":              1, // no manifest object's name
		"p/uploads/A/inner//uploads/D/manifest.partial.json.gz": 1,
		"p/uploads/A/files/site/manifest.json":                  1, // in no upload root
	}
	listed["p/uploads/A/inner/uploads/B/manifest.json.gz.pre-compact.bak"] = 1
	assert.Equal(t, map[string][]string{
		"p/uploads/A/inner/uploads/B/":  {"manifest.json.gz", "manifest.json.gz.pre-compact.bak"},
		"p/uploads/A/inner//uploads/D/": {"manifest.partial.json.gz"},
	}, heldNestedRoots(own, listed), "each root with the names of the objects named like a manifest in it, sorted")
}

// TestManifestObjectsNamed pins the test of a root's objects named like a
// manifest being files the deleted upload's manifest names.
func TestManifestObjectsNamed(t *testing.T) {
	const root = "p/uploads/A/files/site/uploads/pwa/"
	names := []string{"manifest.json"}
	assert.True(t, manifestObjectsNamed(root, names, map[string]bool{root + "manifest.json": true}))
	assert.False(t, manifestObjectsNamed(root, names, map[string]bool{}), "an object no manifest names")
	assert.False(t, manifestObjectsNamed(root, []string{"manifest.json", "manifest.json.gz"},
		map[string]bool{root + "manifest.json": true}), "one of them no manifest names")
	assert.False(t, manifestObjectsNamed("p/uploads/A/x/uploads/B/", nil, map[string]bool{}), "a root that holds none")
}

// TestNestedUploadsKeepOpen pins which stale multipart uploads in an upload
// root inside its own delete leaves open (#2877), by the rule it keeps an
// object there by (the #2918 review, round 2, finding 4): one in a root that
// holds an object named like a manifest, or at a key the manifest doesn't
// name, or of a chunked upload; the rest it aborts, its own among them.
func TestNestedUploadsKeepOpen(t *testing.T) {
	own := uploadRoots("p", "A")
	const (
		ownChunk = "p/uploads/A/shard-0/chunk-0.tar.zst"
		theirs   = "p/uploads/A/inner/uploads/B/shard-0/chunk-0.tar.zst"
		rooted   = "p//uploads/A/x/uploads/C/files/big.bin"
		ownBig   = "p/uploads/A/files/site/uploads/2024/big.bin"
		other    = "p/uploads/A/files/site/uploads/2024/other.bin"
	)
	mpu := func(key string) types.MultipartUpload {
		return types.MultipartUpload{Key: aws.String(key), UploadId: aws.String("id-" + key[len(key)-7:])}
	}
	stale := func() *openUploads {
		return &openUploads{stale: []types.MultipartUpload{mpu(ownChunk), mpu(theirs), mpu(rooted), mpu(ownBig), mpu(other)}}
	}
	named := map[string]bool{ownChunk: true, ownBig: true, theirs: true}
	for _, tc := range []struct {
		name         string
		n            *nestedUploads
		kept, aborts []string
	}{
		{name: "a direct upload", n: &nestedUploads{roots: map[string]bool{"p/uploads/A/inner/uploads/B/": true},
			isNamed: named, direct: true},
			kept: []string{theirs, rooted, other}, aborts: []string{ownChunk, ownBig}},
		{name: "a chunked upload", n: &nestedUploads{roots: map[string]bool{}, isNamed: named},
			kept: []string{theirs, rooted, ownBig, other}, aborts: []string{ownChunk}},
		{name: "a direct upload's file in a root that holds a manifest",
			n:    &nestedUploads{roots: map[string]bool{"p/uploads/A/files/site/uploads/2024/": true}, isNamed: named, direct: true},
			kept: []string{rooted, ownBig, other}, aborts: []string{ownChunk, theirs}},
		{name: "no judgment", kept: []string{theirs, rooted, ownBig, other}, aborts: []string{ownChunk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := stale()
			kept := tc.n.keepOpen(open, own)
			assert.Equal(t, tc.kept, mpuKeys(kept))
			assert.Equal(t, tc.aborts, mpuKeys(open.stale))
		})
	}
	assert.Nil(t, (&nestedUploads{}).keepOpen(nil, own))

	var w bytes.Buffer
	printKeptNestedOpen(&w, "b", own, []types.MultipartUpload{mpu(theirs), mpu(rooted)})
	out := w.String()
	assert.Contains(t, out, "Not aborted:      2 multipart upload(s)")
	assert.Contains(t, out, "Their parts stay billed until they are aborted")
	assert.Contains(t, out, "s3://b/"+theirs+"\n       aws s3api abort-multipart-upload --bucket b --key "+
		shellarg.Quote(theirs)+" --upload-id "+shellarg.Quote("id-"+theirs[len(theirs)-7:])+"\n")
	assert.Contains(t, out, "--key "+shellarg.Quote(rooted)+" ")

	var many []types.MultipartUpload
	for i := range 12 {
		many = append(many, mpu(fmt.Sprintf("p/uploads/A/inner/uploads/B/shard-0/chunk-%02d", i)))
	}
	w.Reset()
	printKeptNestedOpen(&w, "b", own, many)
	assert.Equal(t, 10, strings.Count(w.String(), "abort-multipart-upload"))
	assert.Contains(t, w.String(), "... and 2 more; list them with: aws s3api list-multipart-uploads --bucket b --prefix "+
		shellarg.Quote("p/uploads/A/"))
}

// TestNestedUploads pins what a nestedUploads keeps, says and refuses.
func TestNestedUploads(t *testing.T) {
	n := &nestedUploads{
		held:   map[string]string{"r/B/m": "r/B/", "r/B/c": "r/B/", "r/U/f": "r/U/"},
		read:   map[string]bool{"r/B/": true},
		unheld: map[string]string{"r/N/x": "r/N/"},
		named:  map[string][]string{"r/inner/legacy.txt": {"B"}},
	}
	assert.Equal(t, []string{"a", "z"}, n.leave([]string{"a", "r/B/m", "r/N/x", "r/inner/legacy.txt", "r/U/f", "z"}))
	assert.Equal(t, []string{"r/B/c", "r/B/m", "r/N/x", "r/U/f", "r/inner/legacy.txt"}, n.keptKeys())
	require.NoError(t, n.refusal("b", "A", false))

	var w bytes.Buffer
	n.print(&w, "b")
	out := w.String()
	assert.Contains(t, out, "Not deleted:      2 object(s) in the root of an upload stored inside this one's")
	assert.Contains(t, out, "s3://b/r/B/ (2 object(s))")
	assert.Contains(t, out, "Not deleted:      1 object(s) in an upload root inside this upload's that holds an object "+
		"named like an upload's manifest, which can't be read as one")
	assert.Contains(t, out, "s3://b/r/U/ (1 object(s))")
	assert.Contains(t, out, "Not deleted:      1 object(s) in an upload root inside this upload's that holds no manifest")
	assert.NotContains(t, out, "Of those:", "no key there is named")
	assert.Contains(t, out, "Not deleted:      1 object(s) that the manifest of an upload stored inside this one's root "+
		"names (B)")
	assert.Contains(t, out, "s3://b/r/inner/legacy.txt")

	n.add(&nestedUploads{held: map[string]string{}, read: map[string]bool{}, unheld: map[string]string{},
		named:      map[string][]string{"r/B/m": {"C"}, "r/inner/legacy.txt": {"B", "C"}, "r/other": {"C"}},
		unreadable: []nestedUnreadable{{root: "r/U/", err: errors.New("denied")}}}, nil)
	assert.Empty(t, n.leave([]string{"r/B/m"}), "kept already")
	assert.Equal(t, []string{"B", "C"}, n.named["r/inner/legacy.txt"])
	assert.NotContains(t, n.named, "r/B/m", "a key kept in a root isn't said again as named")
	assert.Contains(t, n.named, "r/other")

	err := n.refusal("b", "A", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3://b/r/U/: denied")
	assert.Contains(t, err.Error(), "--allow-unreadable")
	assert.NoError(t, n.refusal("b", "A", true), "--allow-unreadable takes it past")
	w.Reset()
	n.print(&w, "b")
	assert.Contains(t, w.String(), "Not read:         the manifest in s3://b/r/U/ can't be read (denied)")

	n.unheld["r/N/named"], n.isNamed = "r/N/", map[string]bool{"r/N/named": true}
	w.Reset()
	n.print(&w, "b")
	assert.Contains(t, w.String(), "Of those:         this upload's manifest names 1, though only a direct upload's files",
		"the #2918 review, round 2, finding 3")

	var none *nestedUploads
	assert.False(t, none.keeps("k"))
	assert.Nil(t, none.keptKeys())
	assert.NoError(t, none.refusal("b", "A", false))
	none.print(&w, "b")
}

// TestNestedUploadsAddMovesWhatARootHoldsNow pins the #2918 review, round 1,
// finding 2: a key the plan kept in a root that held no manifest, which the
// re-check finds holding one, is said kept in it.
func TestNestedUploadsAddMovesWhatARootHoldsNow(t *testing.T) {
	own := []string{"p/uploads/A/"}
	n := &nestedUploads{held: map[string]string{}, read: map[string]bool{},
		unheld: map[string]string{
			"p/uploads/A/inner/uploads/B/c": "p/uploads/A/inner/uploads/B/",
			"p/uploads/A/x/uploads/N/c":     "p/uploads/A/x/uploads/N/",
		}, named: map[string][]string{}}
	n.add(&nestedUploads{held: map[string]string{}, roots: map[string]bool{"p/uploads/A/inner/uploads/B/": true},
		read: map[string]bool{"p/uploads/A/inner/uploads/B/": true}, unheld: map[string]string{},
		named: map[string][]string{}}, own)
	assert.Equal(t, map[string]string{"p/uploads/A/inner/uploads/B/c": "p/uploads/A/inner/uploads/B/"}, n.held)
	assert.Equal(t, map[string]string{"p/uploads/A/x/uploads/N/c": "p/uploads/A/x/uploads/N/"}, n.unheld)
	assert.True(t, n.keeps("p/uploads/A/inner/uploads/B/c"))
}

// TestNotAManifest pins which failures to read an object named like a
// manifest, in a root inside the upload's own, say it is none (the #2918
// review, round 1, finding 1): only a failure to parse a plain manifest.json
// alone in its root (round 2, finding 1).
func TestNotAManifest(t *testing.T) {
	plain := []string{"manifest.json"}
	sealed := []string{manifest.EncryptedManifestFileNameGZ, "manifest.json"}
	gzipped := []string{manifest.ManifestFileNameGZ}
	backup := []string{"manifest.json", "manifest.json.gz.pre-compact.bak"}
	partial := []string{manifest.PartialManifestFileNameGZ}
	parse := json.Unmarshal([]byte("cargoship-test"), &map[string]any{})
	typed := json.Unmarshal([]byte(`["cargoship-test"]`), &manifest.Manifest{})
	require.Error(t, typed)
	tests := []struct {
		name   string
		listed []string
		err    error
		none   bool
	}{
		{name: "not JSON", listed: plain, err: fmt.Errorf("failed to unmarshal JSON: %w", parse), none: true},
		{name: "JSON of another shape", listed: plain, err: fmt.Errorf("failed to unmarshal JSON: %w", typed), none: true},
		{name: "JSON that records no upload ID", listed: plain,
			err: &manifest.UploadIDMismatchError{Requested: "chrome", Recorded: ""}, none: true},
		{name: "a format no release writes", listed: plain, err: fmt.Errorf("read: %w", manifest.ErrNeedsNewerCargoship)},
		{name: "JSON of another upload", listed: plain,
			err: &manifest.UploadIDMismatchError{Requested: "chrome", Recorded: "other"}},
		{name: "a name no reader reads", listed: plain,
			err: fmt.Errorf("no manifest is read there: %w", &smithy.GenericAPIError{Code: "NoSuchKey"})},
		{name: "S3 refused it", listed: plain, err: fmt.Errorf("get: %w", &smithy.GenericAPIError{Code: "AccessDenied"})},
		{name: "an unknown failure", listed: plain, err: errors.New("cargoship-test")},
		{name: "a parse error beside an object named like an encrypted manifest", listed: sealed,
			err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a gzipped manifest's", listed: gzipped, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a parse error beside a backup", listed: backup, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a partial manifest's", listed: partial, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a root that holds none", err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.none, notAManifest(tt.listed, tt.err), "%v", tt.err)
		})
	}
}

// TestNestedReadFailed pins which failures to read a manifest stored inside
// the upload's root a delete may go past with --allow-unreadable, and which
// are its error (the #2918 review, round 2, finding 1).
func TestNestedReadFailed(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test denied"}
	_, gzErr := gzip.NewReader(strings.NewReader("cargoship-test not gzip"))
	require.Error(t, gzErr)
	tests := []struct {
		name   string
		err    error
		failed bool
	}{
		{name: "S3 refused it", err: fmt.Errorf("get: %w", denied)},
		{name: "an SDK operation failed",
			err: &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: errors.New("cargoship-test")}},
		{name: "the network failed", err: &net.OpError{Op: "read", Err: errors.New("cargoship-test reset")}},
		{name: "the body was cut short", err: fmt.Errorf("gunzip: %w", io.ErrUnexpectedEOF)},
		{name: "an encrypted manifest's read", err: fmt.Errorf("read: %w", manifest.ErrEncryptedManifest)},
		{name: "a refused read where a release before v0.44.0 stored one",
			err: &manifest.RootedReadRefusedError{NotFound: &smithy.GenericAPIError{Code: "NoSuchKey"}, Err: denied}},
		{name: "a name no reader reads", err: fmt.Errorf("no manifest is read there: %w", &smithy.GenericAPIError{Code: "NoSuchKey"})},
		{name: "a newer release's", err: fmt.Errorf("read: %w", manifest.ErrNeedsNewerCargoship)},
		{name: "not gzip", err: fmt.Errorf("parse: %w", gzErr)},
		{name: "a damaged gzip", err: fmt.Errorf("parse: %w", gzip.ErrChecksum)},
		{name: "damaged deflate", err: fmt.Errorf("parse: %w", flate.CorruptInputError(7))},
		{name: "not JSON", err: fmt.Errorf("parse: %w", json.Unmarshal([]byte("x"), &map[string]any{}))},
		{name: "another upload's", err: &manifest.UploadIDMismatchError{Requested: "B", Recorded: "C"}},
		{name: "a planted plaintext one", err: fmt.Errorf("%w: claims encryption", manifest.ErrManifestDowngrade)},
		{name: "the context ended", err: fmt.Errorf("get: %w", context.DeadlineExceeded), failed: true},
		{name: "the context was canceled", err: fmt.Errorf("get: %w", context.Canceled), failed: true},
		// The #2918 review, round 3, finding 1: one nestedReadFailed doesn't
		// know is a manifest delete can't read, which --allow-unreadable
		// goes past.
		{name: "an unknown failure", err: errors.New("cargoship-test unknown")},
		{name: "a rooted read of a manifest that records another prefix",
			err: errors.New("the manifest of upload B at s3://b/k records the prefix \"/x\", which no release stored there")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.failed, nestedReadFailed(tt.err), "%v", tt.err)
		})
	}
}

// TestNestedUploadsAddReadsTheRecheck pins the #2918 review, round 3,
// finding 3: add merged the roots read at the re-check into those read at the
// plan, and took the re-check's unreadable roots, so a root read at the plan
// and unreadable at the re-check was said both read and not read.
func TestNestedUploadsAddReadsTheRecheck(t *testing.T) {
	n := &nestedUploads{held: map[string]string{"r/B/c": "r/B/"}, roots: map[string]bool{"r/B/": true},
		read: map[string]bool{"r/B/": true}, unheld: map[string]string{}, named: map[string][]string{}}
	n.add(&nestedUploads{held: map[string]string{"r/B/c": "r/B/"}, roots: map[string]bool{"r/B/": true},
		read: map[string]bool{}, unheld: map[string]string{}, named: map[string][]string{},
		unreadable: []nestedUnreadable{{root: "r/B/", err: errors.New("denied")}}}, nil)
	assert.False(t, n.read["r/B/"], "the root the re-check couldn't read isn't said read")
	var w bytes.Buffer
	n.print(&w, "b")
	assert.NotContains(t, w.String(), "whose manifest is stored there", "the report must not say it was read")
	assert.Contains(t, w.String(), "Not read:         the manifest in s3://b/r/B/ can't be read (denied)")
}
