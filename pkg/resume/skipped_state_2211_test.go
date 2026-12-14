package resume

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSkippedState_NamesTheWayToBeRidOfIt pins #2211: the warning about a
// state file that can't be read, which every `resume`, `resume list` and
// `resume clean` prints, named no way to be rid of it. It names
// `cargoship resume clean <id>`, which removes such a file, or, for a file
// whose name can't be an upload ID, the file.
func TestSkippedState_NamesTheWayToBeRidOfIt(t *testing.T) {
	err := errors.New("failed to parse state file (may be corrupted): unexpected end of JSON input")
	assert.Equal(t, "the local resume state of upload 20261213-2211 can't be read, so it is skipped: failed to parse "+
		"state file (may be corrupted): unexpected end of JSON input; `cargoship resume clean 20261213-2211` removes it",
		SkippedState{UploadID: "20261213-2211", Err: err}.String())
	assert.Equal(t, "the local resume state of upload a..b can't be read, so it is skipped: "+
		"invalid upload ID \"a..b\"; remove a..b"+StateFileExtension+" from the state directory",
		SkippedState{UploadID: "a..b", Err: errors.New(`invalid upload ID "a..b"`)}.String())
}
