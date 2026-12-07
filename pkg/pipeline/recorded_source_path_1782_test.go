package pipeline

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRecordedSourcePath pins #1782: the manifest records the scan root in the
// form the walk gives the files under it, cleaned and in slash form, and
// records no root when it was given none.
func TestRecordedSourcePath(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"./src":                           "src",
		"src/":                            "src",
		filepath.FromSlash("/srv/./data"): "/srv/data",
		filepath.FromSlash("/srv/data"):   "/srv/data",
		".":                               ".",
	} {
		assert.Equal(t, want, recordedSourcePath(in), "%q", in)
	}
}
