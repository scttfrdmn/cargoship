package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// TestHeldRootedClauseAt_SendsTheTerminalNoEscape pins #2779: the clause
// the delete, sync, restore, prune and scuttle refusals share printed the
// recorded bucket, the prefix, the upload ID, the root and the listing's
// error as they are, so a key or a manifest that anyone who may store
// objects under the prefix wrote could send the operator's terminal an
// escape. Each is written as Go escapes it now.
func TestHeldRootedClauseAt_SendsTheTerminalNoEscape(t *testing.T) {
	const prefix, id = "/p" + esc2779, "u" + esc2779
	for _, tc := range []struct {
		name, prefix, root string
		err                error
	}{
		{name: "the listing failed", prefix: prefix, err: errors.New("list s3://b//p" + esc2779 + "/uploads/: SlowDown")},
		{name: "its own rooted root", prefix: prefix},
		{name: "another rooted uploads prefix", prefix: prefix, root: "p" + esc2779 + "//uploads/" + id + "/"},
		{name: "the root under the prefix cleaned", prefix: "/x//y" + esc2779, root: "x/y" + esc2779 + "/uploads/" + id + "/"},
		{name: "a prefix a sync saved", prefix: prefix + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTerminalSafe2779(t, heldRootedClauseAt("b", "orig"+esc2779, tc.prefix, id, tc.root, tc.err))
			assertTerminalSafe2779(t, rootedPrefixClause("b", "orig"+esc2779, tc.prefix))
		})
	}
}

// TestRootedRefusals_SendTheTerminalNoEscape pins #2779 for each refusal
// that names a version held rooted: of a prune, of a version built on it,
// of a delete whose listing S3 denies, and the warning of a sync that
// stores a full version instead. The whole of each is checked.
func TestRootedRefusals_SendTheTerminalNoEscape(t *testing.T) {
	ctx := context.Background()
	const prefix, id = "p" + esc2779, "u" + esc2779
	v := &manifest.Manifest{UploadID: id, Prefix: "/" + prefix, Bucket: "orig" + esc2779}
	refusals := map[string]func() error{
		"prune": func() error {
			return refuseRootedPrune(ctx, heldLister{}, "b", prefix, "ds"+esc2779, []*manifest.Manifest{v})
		},
		"build on": func() error {
			latest := &manifest.Manifest{UploadID: "latest" + esc2779, Prefix: prefix, Bucket: "b"}
			return refuseRootedChain(ctx, heldLister{}, "b", prefix, []*manifest.Manifest{latest, v}, latest, syncBuildsOn)
		},
		"delete": func() error {
			_, err := planRootedDelete(ctx, deniedLister{}, v, "b", prefix, id)
			return err
		},
	}
	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			err := refusal()
			require.Error(t, err)
			assertTerminalSafe2779(t, err.Error())
		})
	}

	t.Run("a sync's full version", func(t *testing.T) {
		chain := []*manifest.Manifest{v}
		rooted := refuseRootedChain(ctx, heldLister{}, "b", prefix, chain, v, syncBuildsOn)
		var re *rootedChainError
		require.ErrorAs(t, rooted, &re)
		for _, e := range []*legacyChunksError{
			{uploadID: id, prefix: "/" + prefix, bucket: "b", readPrefix: prefix, chain: chain, rooted: re},
			{uploadID: id, prefix: "/" + prefix, bucket: "b", readPrefix: prefix, chain: chain, held: true},
			{uploadID: id, prefix: "/" + prefix, bucket: "b", readPrefix: prefix, chain: chain,
				listErr: errors.New("list " + prefix + ": SlowDown")},
			{uploadID: id, prefix: "/" + prefix, bucket: "b", readPrefix: prefix, chain: chain},
			{uploadID: id, prefix: prefix + "//", bucket: "b", readPrefix: prefix, chain: chain},
		} {
			assertTerminalSafe2779(t, e.Error())
			assert.NotContains(t, e.chainClause(), "\x1b", "%q", e.chainClause())
		}
	})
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
