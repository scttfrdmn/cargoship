package pipeline

import (
	"path/filepath"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResumeTargetMismatch pins the comparison #1435's resume check makes.
func TestResumeTargetMismatch(t *testing.T) {
	src := t.TempDir()
	other := t.TempDir()
	for _, tc := range []struct {
		name                       string
		recSource, recBucket, recP string
		source, bucket, prefix     string
		mismatch                   bool
	}{
		{name: "same", recSource: src, recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "p"},
		{name: "same, slash form", recSource: filepath.ToSlash(src), recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "p"},
		{name: "same, unclean", recSource: src + "/", recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "p"},
		{name: "prefix as typed", recSource: src, recBucket: "b", recP: "/p/", source: src, bucket: "b", prefix: "p"},
		{name: "bucket root", recSource: src, recBucket: "b", recP: "", source: src, bucket: "b", prefix: ""},
		{name: "nothing recorded", source: src, bucket: "b", prefix: ""},
		{name: "no source this run", recSource: src, recBucket: "b", recP: "p", bucket: "b", prefix: "p"},
		{name: "other source", recSource: other, recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "p", mismatch: true},
		{name: "missing source", recSource: filepath.Join(src, "gone"), recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "p", mismatch: true},
		{name: "other bucket", recSource: src, recBucket: "c", recP: "p", source: src, bucket: "b", prefix: "p", mismatch: true},
		{name: "other prefix", recSource: src, recBucket: "b", recP: "q", source: src, bucket: "b", prefix: "p", mismatch: true},
		{name: "prefix vs root", recSource: src, recBucket: "b", recP: "p", source: src, bucket: "b", prefix: "", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &manifest.Manifest{UploadID: "u", SourcePath: tc.recSource, Bucket: tc.recBucket, Prefix: tc.recP}
			err := ResumeTargetMismatch(m, tc.source, tc.bucket, tc.prefix)
			if (err != nil) != tc.mismatch {
				t.Fatalf("ResumeTargetMismatch = %v, want mismatch %v", err, tc.mismatch)
			}
		})
	}
}
