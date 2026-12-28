package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrunedNestedRootsOf pins which upload roots of a key prune takes for
// those of an upload stored inside a version it removes (#2935): those inside
// one of the version's roots, the deepest first, in every spelling, and none
// for the version's own objects.
func TestPrunedNestedRootsOf(t *testing.T) {
	own := uploadRoots("p", "A")
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{key: "p/uploads/A/shard-0/chunk-0.tar.zst"},
		{key: "p/uploads/A/files/a.txt"},
		{key: "p/uploads/A/inner/uploads/B/files/b.txt",
			want: []string{"p/uploads/A/inner/uploads/B/", "p/uploads/A/inner//uploads/B/"}},
		{key: "p//uploads/A/x/uploads/C/manifest.json.gz",
			want: []string{"p//uploads/A/x/uploads/C/", "p//uploads/A/x//uploads/C/"}},
		{key: "q/uploads/A/inner/uploads/B/b.txt"},
	} {
		assert.Equal(t, tc.want, prunedNestedRootsOf(own, tc.key), tc.key)
	}
}

// TestPrunedHeldNestedRoots pins which roots inside a pruned version's hold
// an upload's manifest: an object directly in one with a manifest object's
// name, not deeper, and not the version's own root.
func TestPrunedHeldNestedRoots(t *testing.T) {
	own := uploadRoots("p", "A")
	listed := map[string]bool{
		"p/uploads/A/manifest.json.gz":                                 true,
		"p/uploads/A/inner/uploads/B/manifest.json.gz":                 true,
		"p/uploads/A/inner/uploads/B/files/manifest.json.gz":           true,
		"p/uploads/A/files/site/uploads/pwa/manifest.json":             true,
		"p/uploads/A/files/site/uploads/2024/photo.txt":                true,
		"p/uploads/A/files/site/uploads/txt/manifest.txt":              true,
		"p/uploads/A/inner/uploads/B/manifest.json.gz.pre-compact.bak": true,
	}
	assert.Equal(t, map[string][]string{
		"p/uploads/A/inner/uploads/B/":        {"manifest.json.gz", "manifest.json.gz.pre-compact.bak"},
		"p/uploads/A/files/site/uploads/pwa/": {"manifest.json"},
	}, prunedHeldNestedRoots(own, listed))
}

// TestPrunedChunkedKeys pins, for the #2943 review, round 1, finding 3, that
// the keys a prune deletes for a version that isn't a direct upload are the
// keys pruneDeletionKeys returns for it, its legacy twins among them, and
// none of a direct version's.
func TestPrunedChunkedKeys(t *testing.T) {
	const a, d = "20261227-a2935a2935a2935a", "20261227-d2935d2935d2935d"
	chunked := &manifest.Manifest{Version: "2.2", UploadID: a, Prefix: "p", Bucket: "b", Files: []manifest.FileEntry{{Path: "x"}},
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/" + a + "/inner/uploads/B/shard-0/chunk-0.tar.zst"}}}
	direct := &manifest.Manifest{Version: "2.2", UploadID: d, Prefix: "p", Bucket: "b",
		Files: []manifest.FileEntry{{Path: "site/uploads/2024/photo.txt", S3Key: "uploads/" + d + "/files/site/uploads/2024/photo.txt"}}}
	plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{chunked, direct}, KeepObjectKeys: map[string]bool{}}
	got := prunedChunkedKeys("p", plan)
	want := map[string]bool{}
	for _, k := range pruneDeletionKeys("p", &manifest.PrunePlan{Prune: []*manifest.Manifest{chunked},
		KeepObjectKeys: map[string]bool{}}) {
		want[k] = true
	}
	assert.Equal(t, want, got)
	assert.True(t, got["p/uploads/"+a+"/inner/uploads/B/shard-0/chunk-0.tar.zst"])
	assert.True(t, got["p//uploads/"+a+"/inner/uploads/B/shard-0/chunk-0.tar.zst"], "its legacy twin")
	for _, k := range pruneDeletionKeys("p", plan) {
		if !want[k] {
			assert.False(t, got[k], "%s is the direct version's", k)
		}
	}
}

// TestPrunedNestedOthers pins what the budget store's record of a prune
// leaves out of its listings (the #2943 review, round 1, finding 4): what the
// judgments keep, and what is in a root inside a pruned version's that holds
// an object named like a manifest, by the listing before the deletion.
func TestPrunedNestedOthers(t *testing.T) {
	plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{{UploadID: "A", Prefix: "p"}}}
	rec := &deletionRecord{before: map[string]listedObject{
		"p/uploads/A/files/a.txt":                      {},
		"p/uploads/A/inner/uploads/B/manifest.json.gz": {},
		"p/uploads/A/inner/uploads/B/files/b.txt":      {},
		"p/uploads/A/files/site/uploads/2024/x.txt":    {},
	}}
	judged := &prunedNested{named: map[string][]string{"p/uploads/A/inner/legacy.txt": {"B"}}}
	others := prunedNestedOthers(rec, "p", plan, nil, judged)
	for key, want := range map[string]bool{
		"p/uploads/A/files/a.txt":                      false,
		"p/uploads/A/inner/uploads/B/manifest.json.gz": true,
		"p/uploads/A/inner/uploads/B/files/b.txt":      true,
		"p/uploads/A/inner/uploads/B/files/new.txt":    true,
		"p/uploads/A/inner/legacy.txt":                 true,
		"p/uploads/A/files/site/uploads/2024/x.txt":    false,
		"p/uploads/A/inner//uploads/B/files/b.txt":     true, // in B's root, by another spelling
	} {
		assert.Equal(t, want, others(key), key)
	}
	assert.Nil(t, prunedNestedOthers(nil, "p", plan, judged))
}

// TestPrunedNotAManifest pins which failures to read an object named like a
// manifest, in a root inside a pruned version's, say it is none, and which
// refuse the prune.
func TestPrunedNotAManifest(t *testing.T) {
	plain := []string{manifest.ManifestFileName}
	sealed := []string{manifest.EncryptedManifestFileNameGZ, manifest.ManifestFileName}
	gzipped := []string{manifest.ManifestFileNameGZ}
	backup := []string{manifest.ManifestFileName, "manifest.json.gz.pre-compact.bak"}
	partial := []string{manifest.PartialManifestFileNameGZ}
	parse := json.Unmarshal([]byte("cargoship-test"), &map[string]any{})
	typed := json.Unmarshal([]byte(`["cargoship-test"]`), &manifest.Manifest{})
	require.Error(t, typed)
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test denied"}
	for _, tt := range []struct {
		name   string
		listed []string
		err    error
		none   bool
	}{
		{name: "not JSON", listed: plain, err: fmt.Errorf("failed to unmarshal JSON: %w", parse), none: true},
		{name: "JSON of another shape", listed: plain, err: fmt.Errorf("failed to unmarshal JSON: %w", typed), none: true},
		{name: "JSON that records no upload ID", listed: plain,
			err: &manifest.UploadIDMismatchError{Requested: "chrome", Recorded: ""}, none: true},
		// The #2918 review, round 2, finding 1: these are manifests prune
		// can't read.
		{name: "a format no release writes", listed: plain, err: fmt.Errorf("read: %w", manifest.ErrNeedsNewerCargoship)},
		{name: "JSON of another upload", listed: plain,
			err: &manifest.UploadIDMismatchError{Requested: "chrome", Recorded: "other"}},
		{name: "a name no reader reads", listed: plain,
			err: fmt.Errorf("no manifest is read there: %w", &smithy.GenericAPIError{Code: "NoSuchKey"})},
		{name: "an unknown failure", listed: plain, err: errors.New("cargoship-test")},
		{name: "a gzipped manifest's", listed: gzipped, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a parse error beside a backup", listed: backup, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a partial manifest's", listed: partial, err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "a root that holds none", err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
		{name: "S3 refused it", listed: plain, err: fmt.Errorf("get: %w", denied)},
		{name: "an SDK operation failed", listed: plain,
			err: &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: errors.New("cargoship-test")}},
		{name: "the network failed", listed: plain, err: &net.OpError{Op: "read", Err: errors.New("cargoship-test reset")}},
		{name: "the body was cut short", listed: plain, err: fmt.Errorf("gunzip: %w", io.ErrUnexpectedEOF)},
		{name: "the context ended", listed: plain, err: fmt.Errorf("get: %w", context.DeadlineExceeded)},
		{name: "an encrypted manifest's read", listed: plain, err: fmt.Errorf("read: %w", manifest.ErrEncryptedManifest)},
		{name: "a refused read where a release before v0.44.0 stored one", listed: plain,
			err: &manifest.RootedReadRefusedError{NotFound: &smithy.GenericAPIError{Code: "NoSuchKey"}, Err: denied}},
		{name: "a parse error beside an object named like an encrypted manifest", listed: sealed,
			err: fmt.Errorf("failed to unmarshal JSON: %w", parse)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.none, prunedNotAManifest(tt.listed, tt.err), "%v", tt.err)
		})
	}
}

// TestPrunedNested pins what a prunedNested keeps, says, warns and refuses,
// and what the check just before the deletes says again.
func TestPrunedNested(t *testing.T) {
	n := &prunedNested{
		held:   map[string]string{"r/B/m": "r/B/", "r/B/c": "r/B/", "r/U/f": "r/U/", "r/B/gone": "r/B/"},
		read:   map[string]bool{"r/B/": true},
		named:  map[string][]string{"r/inner/legacy.txt": {"B"}},
		stored: map[string]bool{"r/B/m": true, "r/B/c": true, "r/U/f": true, "r/inner/legacy.txt": true},
	}
	assert.Equal(t, []string{"a", "z"}, n.leave([]string{"a", "r/B/m", "r/B/gone", "r/inner/legacy.txt", "r/U/f", "z"}))
	assert.Equal(t, []string{"r/B/c", "r/B/gone", "r/B/m", "r/U/f", "r/inner/legacy.txt"}, n.keptKeys())
	assert.Equal(t, []string{"r/B/c", "r/B/m", "r/U/f", "r/inner/legacy.txt"}, n.storedKept(), "what S3 stores")
	require.NoError(t, n.refusal("b", "D", "nothing was changed"))

	var w bytes.Buffer
	n.print(&w, "b", "")
	out := w.String()
	assert.Contains(t, out, "  Not deleted: 2 object(s) the pruned versions' manifests name in the root of an upload "+
		"stored inside a pruned version's root, whose manifest is stored there")
	assert.Contains(t, out, "     - s3://b/r/B/ (2 object(s))", "what S3 doesn't store isn't counted")
	assert.Contains(t, out, "  Not deleted: 1 object(s) the pruned versions' manifests name in an upload root inside a "+
		"pruned version's root that holds an object named like an upload's manifest, which isn't one")
	assert.Contains(t, out, "     - s3://b/r/U/ (1 object(s))")
	assert.Contains(t, out, "that the manifest of an upload stored inside a pruned version's root names (B)")
	assert.Contains(t, out, "     - s3://b/r/inner/legacy.txt")
	w.Reset()
	n.warn(&w, "b", "")
	assert.Contains(t, w.String(), "Warning: dataset prune: 4 object(s)")
	assert.Contains(t, w.String(), "the first s3://b/r/B/c.")

	again := &prunedNested{held: map[string]string{"r/B/m": "r/B/", "r/N/x": "r/N/"}, read: map[string]bool{"r/N/": true},
		named:  map[string][]string{"r/inner/legacy.txt": {"B"}, "r/new": {"C"}},
		stored: map[string]bool{"r/B/m": true, "r/N/x": true, "r/inner/legacy.txt": true, "r/new": true}}
	since := again.since(n)
	assert.Equal(t, []string{"r/N/x", "r/new"}, since.keptKeys(), "what the plan said isn't said again")
	w.Reset()
	since.print(&w, "b", " (since the plan)")
	assert.Contains(t, w.String(), "  Not deleted (since the plan): 1 object(s)")
	assert.NotContains(t, w.String(), "r/B/")

	n.unreadable = []prunedNestedUnreadable{{root: "r/U/", err: errors.New("denied")}}
	err := n.refusal("b", "D", "nothing was changed")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to prune dataset D, so nothing was changed")
	assert.Contains(t, err.Error(), "s3://b/r/U/: denied")
	assert.Contains(t, err.Error(), "issues/2935")

	// The #2918 review, round 2, finding 3: a key a chunked version names in
	// a root that holds no manifest.
	n.unheld = map[string]string{"r/N/c": "r/N/", "r/N/gone": "r/N/"}
	n.stored["r/N/c"] = true
	assert.True(t, n.keeps("r/N/c"))
	assert.Contains(t, n.keptKeys(), "r/N/gone")
	assert.Contains(t, n.storedKept(), "r/N/c")
	assert.NotContains(t, n.storedKept(), "r/N/gone")
	w.Reset()
	n.print(&w, "b", "")
	assert.Contains(t, w.String(), "  Not deleted: 1 object(s) the pruned versions' manifests name in an upload root "+
		"inside a pruned version's root that holds no manifest, though a version that isn't a direct upload names them")
	assert.Contains(t, w.String(), "     - s3://b/r/N/ (1 object(s))")
	assert.Equal(t, map[string]string{}, (&prunedNested{unheld: map[string]string{"r/N/c": "r/N/"}}).since(n).unheld,
		"what the plan said isn't said again")

	var none *prunedNested
	assert.False(t, none.keeps("k"))
	assert.Equal(t, []string{"k"}, none.leave([]string{"k"}))
	assert.Nil(t, none.keptKeys())
	assert.Nil(t, none.since(n))
	assert.NoError(t, none.refusal("b", "D", "nothing was changed"))
	none.print(&w, "b", "")
	none.warn(&w, "b", "")
	assert.Same(t, n, n.since(nil))
}
