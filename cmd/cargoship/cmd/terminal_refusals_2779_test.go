package cmd

import (
	"bytes"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// esc2779 clears the screen when a terminal is sent it.
const esc2779 = "\x1b[2J"

// assertTerminalSafe2779 checks that s, a refusal or a warning, sends the
// terminal no escape, and names what holds one as Go escapes it.
func assertTerminalSafe2779(t *testing.T, s string) {
	t.Helper()
	assert.NotContains(t, s, "\x1b", "%q", s)
	assert.Contains(t, s, `\x1b[2J`, "%q", s)
}

// TestScuttleCleaned_SendsTheTerminalNoEscape pins #2779's comment: a
// scuttle that leaves an upload's root under the prefix cleaned printed
// the upload ID, the root and the listing's error as they are, in its
// refusal when the listing failed (refuseUnlistedCleaned) and in its
// warning of what it leaves (printKeptCleaned), so an upload ID of V and
// ESC [2J cleared the terminal. Each is written as Go escapes it now, and
// no command is printed for a root that holds an escape.
func TestScuttleCleaned_SendsTheTerminalNoEscape(t *testing.T) {
	const id = "V" + esc2779
	root := "x/y/uploads/" + id + "/"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied to " + root}
	unlisted := keptCleaned{upload: uploadAt{prefix: "x//y", id: id}, root: root, err: denied}
	listed := keptCleaned{upload: uploadAt{prefix: "x//y" + esc2779, id: id}, root: root,
		objects: map[string]listedObject{root + "files/a.txt": {size: 1}}}

	err := refuseUnlistedCleaned("b", "x//y", []keptCleaned{unlisted})
	require.Error(t, err)
	assertTerminalSafe2779(t, err.Error())

	var w bytes.Buffer
	printKeptCleaned(&w, "b", []keptCleaned{unlisted, listed}, true)
	assertTerminalSafe2779(t, w.String())
	assert.NotContains(t, w.String(), "cargoship scuttle --bucket", "no command is printed for a root that holds an escape")
}
