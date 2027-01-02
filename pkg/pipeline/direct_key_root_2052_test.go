package pipeline

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUploaderStage_BuildS3Key_UnderTheManifestsRoot pins #2052: a
// direct file is keyed under the root its manifest is under
// (manifest.UploadKey), the root a resume sweeps. buildS3Key path.Join-ed
// the prefix, which put a file apart from its manifest under a prefix with
// an interior "//", or a "." or ".." segment; since #3167 such a prefix is
// refused before anything is written, and since #3168 a file has no other
// key: with no upload ID, the stage isn't made.
func TestDirectUploaderStage_BuildS3Key_UnderTheManifestsRoot(t *testing.T) {
	root := filepath.Join(string(filepath.Separator)+"src", "root")
	for _, tc := range []struct {
		prefix, want string
	}{
		{"p", "p/uploads/u/files/d/a.txt"},
		{"a/b", "a/b/uploads/u/files/d/a.txt"},
		{"", "uploads/u/files/d/a.txt"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			up := &DirectUploaderStage{config: &DirectUploaderConfig{Prefix: tc.prefix, UploadID: "u", SourcePath: root}}
			got := up.buildS3Key(filepath.Join(root, "d", "a.txt"))
			assert.Equal(t, tc.want, got)
			manifestRoot := manifest.UploadKey(tc.prefix, "u", "")
			assert.True(t, strings.HasPrefix(got, manifestRoot+DirectFilesSegment+"/"),
				"%q is under the manifest's root %q", got, manifestRoot)
			p := &Pipeline{config: &PipelineConfig{S3Prefix: tc.prefix, UploadID: "u"}}
			assert.True(t, strings.HasPrefix(got, p.sweepRoots()[0]), "a resume's sweep lists it")
		})
	}
}
