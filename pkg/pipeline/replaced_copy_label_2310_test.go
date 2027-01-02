package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReplacedObjects_ACopyIsNotAFileTheSourceNoLongerHas pins #2310's
// review: the object a resume replaced because its file became a copy of
// another (Builder.ReplaceFile) is said to be that, not "a file the source no
// longer has", which the source still has. A file the source dropped keeps
// its own text.
func TestReplacedObjects_ACopyIsNotAFileTheSourceNoLongerHas(t *testing.T) {
	p := &Pipeline{config: &PipelineConfig{S3Prefix: "p"},
		replacedFiles: []manifest.FileEntry{
			{Path: "/src/gone", Size: 9, S3Key: "p/uploads/u/files/gone", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/copy", Size: 4, S3Key: "p/uploads/u/files/copy", ObjectETag: "e", Mode: new(uint32(0o644))},
		},
		replacedCopies: map[string]bool{"p/uploads/u/files/copy": true}}
	got := map[string]string{}
	for key, o := range p.replacedObjects() {
		got[key] = o.what
	}
	assert.Equal(t, map[string]string{
		"p/uploads/u/files/gone": "the stored copy of /src/gone, a file the source no longer has",
		"p/uploads/u/files/copy": "the stored copy of /src/copy as it was, a file this resume recorded as a copy of another",
	}, got)
}
