package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDropDataFilesAtManifestKeys pins #1021 after #1426: a kept version's
// pre-#1020 file at a pruned version's manifest key is that file, not an
// unreadable version, while any other unreadable manifest still counts.
func TestDropDataFilesAtManifestKeys(t *testing.T) {
	const bucket, prefix = "b", "ds"
	kept := &manifest.Manifest{UploadID: "v3", Prefix: prefix, Files: []manifest.FileEntry{
		{Path: "manifest.json", S3Key: "ds/uploads/v1/manifest.json"},
		{Path: "app.txt", S3Key: "uploads/v3/files/app.txt"},
	}}
	mismatchAt := func(id, key string) unreadableManifest {
		return unreadableManifest{UploadID: id, Err: fmt.Errorf("download: %w",
			&manifest.UploadIDMismatchError{Requested: id, Recorded: "", Location: "s3://" + bucket + "/" + key})}
	}
	tests := []struct {
		name       string
		manifests  []*manifest.Manifest
		unreadable []unreadableManifest
		want       []string
	}{
		{"a kept version's file at the manifest key is dropped",
			[]*manifest.Manifest{kept}, []unreadableManifest{mismatchAt("v1", "ds/uploads/v1/manifest.json")}, nil},
		{"a copy no manifest names stays unreadable",
			[]*manifest.Manifest{kept}, []unreadableManifest{mismatchAt("v9", "ds/uploads/v9/manifest.json.gz")}, []string{"v9"}},
		{"another error at a named key stays unreadable",
			[]*manifest.Manifest{kept}, []unreadableManifest{{UploadID: "v1", Err: errors.New("AccessDenied")}}, []string{"v1"}},
		{"no readable manifest names it",
			nil, []unreadableManifest{mismatchAt("v1", "ds/uploads/v1/manifest.json")}, []string{"v1"}},
		{"nothing unreadable", []*manifest.Manifest{kept}, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dropDataFilesAtManifestKeys(bucket, prefix, tc.manifests, tc.unreadable)
			var ids []string
			for _, u := range got {
				ids = append(ids, u.UploadID)
			}
			if fmt.Sprint(ids) != fmt.Sprint(tc.want) {
				t.Fatalf("kept %v, want %v", ids, tc.want)
			}
		})
	}
}
