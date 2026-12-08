package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResumeRecordedBytes pins #1959: a resume records, with the bytes its
// manifest's files hold, those of what it left out of the manifest and
// couldn't delete, which stay billed.
func TestResumeRecordedBytes(t *testing.T) {
	m := &manifest.Manifest{TotalBytes: 30, Files: []manifest.FileEntry{{Path: "a", Size: 10}, {Path: "b", Size: 20}}}
	tests := []struct {
		name   string
		m      *manifest.Manifest
		result *pipeline.Result
		want   int64
	}{
		{"nothing left", m, &pipeline.Result{}, 30},
		{"a chunk left", m, &pipeline.Result{Undeleted: pipeline.ClassTotal{Bytes: 7, Objects: 1}}, 37},
		{"no result", m, nil, 30},
		{"no manifest", nil, &pipeline.Result{Undeleted: pipeline.ClassTotal{Bytes: 7, Objects: 1}}, 107},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resumeRecordedBytes(tc.m, tc.result, 100))
		})
	}
}
