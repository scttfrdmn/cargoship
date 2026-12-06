package pipeline

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReparsePointError_NamesWhatItIs pins the third item of the #1732
// security review's round 4. On Windows a file or directory that is a reparse
// point is refused when it is opened, and each was said to be "now a
// symlink". A Data Deduplication file is no link, and it was there at the
// scan. The error names what it is from its reparse tag.
func TestReparsePointError_NamesWhatItIs(t *testing.T) {
	const path = `C:\src\d\f.dat`
	for _, tc := range []struct {
		name, component string
		tag             uint32
		want, not       string
	}{
		{"a symbolic link", "", 0xA000000C, "is now a symlink", ""},
		{"a junction on the path", `d`, 0xA0000003, `d on its path is now a symlink`, ""},
		{"a deduplicated file", "", 0x80000013,
			"is a deduplicated file (Windows Data Deduplication), which cargoship can't read safely", "symlink"},
		{"a cloud file", "", 0x9000101A, "is a reparse point (tag 0x9000101A), not a regular file cargoship can read safely", "symlink"},
		{"a cloud directory on the path", `d`, 0x9000101A,
			"d on its path is a reparse point (tag 0x9000101A), not a directory cargoship reads through", "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := reparsePointError(path, tc.component, tc.tag)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, strconv.Quote(path))
			if tc.not != "" {
				assert.NotContains(t, err.Error(), tc.not)
			}
		})
	}
}
