package cmd

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// gcFixture is v1 ← v2 (compacted, so no parent, but naming v1's base object)
// ← v3, plus an unrelated upload x1, all under prefix "ds".
func gcFixture() (v1, v2, v3, x1 *manifest.Manifest) {
	v1 = &manifest.Manifest{UploadID: "u1", DatasetID: "u1", Prefix: "ds",
		Files: []manifest.FileEntry{{Path: "base", S3Key: "ds/uploads/u1/files/base"}, {Path: "a", S3Key: "ds/uploads/u1/files/a"}}}
	v2 = &manifest.Manifest{UploadID: "u2", DatasetID: "u1", Prefix: "ds",
		Files: []manifest.FileEntry{{Path: "base", S3Key: "ds/uploads/u1/files/base"}, {Path: "a", S3Key: "ds/uploads/u2/files/a"}}}
	v3 = &manifest.Manifest{UploadID: "u3", DatasetID: "u1", Prefix: "ds", PreviousManifestID: "u2",
		Files: []manifest.FileEntry{{Path: "c", S3Key: "ds/uploads/u3/files/c"}}}
	x1 = &manifest.Manifest{UploadID: "x1", Prefix: "ds", Files: []manifest.FileEntry{{Path: "x", S3Key: "ds/uploads/x1/files/x"}}}
	return
}

// TestKeysNotNamedBy pins #1022 for prune: an object another manifest here
// still names is never deleted with the pruned versions.
func TestKeysNotNamedBy(t *testing.T) {
	v1, v2, v3, x1 := gcFixture()
	all := []*manifest.Manifest{v1, v2, v3, x1}
	keys := []string{"ds/uploads/u1/files/base", "ds/uploads/u1/files/a", "ds/uploads/u1/manifest.json.gz"}
	got := keysNotNamedBy(keys, all, []*manifest.Manifest{v1}, "ds")
	want := []string{"ds/uploads/u1/files/a", "ds/uploads/u1/manifest.json.gz"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("keysNotNamedBy = %v, want %v (v2 still names base)", got, want)
	}
	// Without v1 excluded, v1's own entries hold everything it names.
	if got := keysNotNamedBy(keys, all, nil, "ds"); !reflect.DeepEqual(got, []string{"ds/uploads/u1/manifest.json.gz"}) {
		t.Errorf("keysNotNamedBy with v1 included = %v", got)
	}
}

// TestVacatedChunksToDelete pins #1022 for balance: a vacated chunk another
// upload still names stays, and the upload that holds it is reported; when the
// listing failed or a manifest is unreadable, every vacated chunk stays.
func TestVacatedChunksToDelete(t *testing.T) {
	v1, v2, v3, x1 := gcFixture()
	all := []*manifest.Manifest{v1, v2, v3, x1}
	keys := []string{"ds/uploads/u1/files/base", "ds/uploads/u1/files/a"}
	deletable, warning := vacatedChunksToDelete(io.Discard, keys, all, nil, nil, "u1", "ds")
	if !reflect.DeepEqual(deletable, []string{"ds/uploads/u1/files/a"}) || !strings.Contains(warning, "u2") {
		t.Errorf("vacatedChunksToDelete = %v (%q), want [ds/uploads/u1/files/a] and a warning naming u2", deletable, warning)
	}
	deletable, warning = vacatedChunksToDelete(io.Discard, keys, []*manifest.Manifest{v1, x1}, nil, nil, "u1", "ds")
	if !reflect.DeepEqual(deletable, keys) || warning != "" {
		t.Errorf("nothing else names them: got %v (%q)", deletable, warning)
	}
	unreadable := []unreadableManifest{{UploadID: "u9", Err: errors.New("AccessDenied")}}
	if deletable, warning = vacatedChunksToDelete(io.Discard, keys, all, unreadable, nil, "u1", "ds"); deletable != nil || !strings.Contains(warning, "u9") {
		t.Errorf("an unreadable manifest must keep every chunk: got %v (%q)", deletable, warning)
	}
	if deletable, warning = vacatedChunksToDelete(io.Discard, keys, nil, nil, errors.New("throttled"), "u1", "ds"); deletable != nil || !strings.Contains(warning, "throttled") {
		t.Errorf("a failed listing must keep every chunk: got %v (%q)", deletable, warning)
	}
}

func TestUnionIDs(t *testing.T) {
	if got := unionIDs([]string{"a", "b"}, []string{"b", "c", "a"}); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("unionIDs = %v, want [a b c]", got)
	}
	if got := unionIDs(nil, nil); got != nil {
		t.Errorf("unionIDs(nil, nil) = %v, want nil", got)
	}
}

// TestDatasetMembers: a legacy version (no DatasetID) belongs to its chain
// root's dataset, and a compacted one keeps the DatasetID it records (#1022).
func TestDatasetMembers(t *testing.T) {
	v1, v2, v3, x1 := gcFixture()
	legacyRoot := &manifest.Manifest{UploadID: "l1"}
	legacyNext := &manifest.Manifest{UploadID: "l2", PreviousManifestID: "l1"}
	all := []*manifest.Manifest{v3, x1, v1, legacyNext, v2, legacyRoot}
	ctx := context.Background()
	if got := datasetMembers(ctx, all, "u1"); got != "u1,u2,u3" {
		t.Errorf("datasetMembers(u1) = %q, want u1,u2,u3", got)
	}
	if got := datasetMembers(ctx, all, "l1"); got != "l1,l2" {
		t.Errorf("datasetMembers(l1) = %q, want l1,l2", got)
	}
}

// TestDeleteGuardRefusal pins #1026: each guard is overridden only by its own
// flag, and skipping the prompt overrides none.
func TestDeleteGuardRefusal(t *testing.T) {
	deps := &deleteGuard{deps: []string{"u2"}, refs: []string{"u3", "u2"}}
	unreadable := &deleteGuard{unreadable: []unreadableManifest{{UploadID: "u9", Err: errors.New("AccessDenied")}}}
	both := &deleteGuard{deps: []string{"u2"}, unreadable: unreadable.unreadable}
	cases := []struct {
		name string
		g    *deleteGuard
		o    guardOverrides
		want string // substring of the refusal; "" = allowed
	}{
		{"clear", &deleteGuard{}, guardOverrides{}, ""},
		{"dependents", deps, guardOverrides{}, "2 dependent upload(s) (u2, u3)"},
		{"dependents, unreadable allowed", deps, guardOverrides{unreadable: true}, "--allow-dependents"},
		{"dependents allowed", deps, guardOverrides{dependents: true}, ""},
		{"unreadable", unreadable, guardOverrides{}, "--allow-unreadable"},
		{"unreadable, dependents allowed", unreadable, guardOverrides{dependents: true}, "could not be read"},
		{"unreadable allowed", unreadable, guardOverrides{unreadable: true}, ""},
		{"both, one allowed", both, guardOverrides{dependents: true}, "--allow-unreadable"},
		{"both allowed", both, guardOverrides{dependents: true, unreadable: true}, ""},
	}
	deps.report("u1", guardOverrides{dependents: true}) // prints; must not panic
	both.report("u1", guardOverrides{unreadable: true})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.g.refusal("u1", tc.o)
			if tc.want == "" {
				if err != nil {
					t.Errorf("refusal = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal = %v, want one containing %q", err, tc.want)
			}
		})
	}
}
