//go:build integration

package cmd

import (
	"bytes"
	"context"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShellCatHead_AChainOfTwoSourceRootsNeedsTheFlag pins #2366 item 3: of
// the chain #1713 is about, cat and head printed A's y.txt, which v2
// replaced, as though it were the file, though get refuses it (#2302). They
// write nothing, but what they show may be a copy a newer version replaced.
// They now refuse it as get does, unless given --allow-mixed-roots, and a
// file under v2's root is read as before. Item 2: a whole path is named
// quoted, though a temporary directory's path may hold a space.
func TestShellCatHead_AChainOfTwoSourceRootsNeedsTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-shell-cat-2366"
	m1, m2 := e.mixedChain(t, prefix, true)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID

	var sh *archiveShell
	var err error
	loaded := captureStdout(t, func() {
		sh, err = openArchiveShell(context.Background(), url, testRegion, 0, shellTrust{}, false)
	})
	require.NoError(t, err, loaded)
	var out bytes.Buffer
	sh.out = &out
	var aY, bY string
	for shellPath, recorded := range sh.paths {
		switch recorded {
		case filepath.Join(m1.SourcePath, "y.txt"):
			aY = shellPath
		case filepath.Join(m2.SourcePath, "y.txt"):
			bY = shellPath
		}
	}
	require.NotEmpty(t, aY, "the shell lists A's y.txt: %v", sh.paths)
	require.NotEmpty(t, bY, "the shell lists B's y.txt: %v", sh.paths)
	const v1, v2 = "cargoship-test 1713 y, v1", "cargoship-test 1713 y, v2"

	run := func(cwd, line string) string {
		t.Helper()
		out.Reset()
		sh.cwd = cwd
		sh.dispatch(context.Background(), line)
		t.Logf("%s: %s", line, out.String())
		return out.String()
	}
	for _, verb := range []string{"cat", "head"} {
		t.Run(verb, func(t *testing.T) {
			said := run(path.Dir(aY), verb+" y.txt")
			assert.Contains(t, said, verb+" --allow-mixed-roots", "%s refuses A's y.txt", verb)
			assert.Contains(t, said, m2.SourcePath, "naming the root v2 records")
			assert.Contains(t, said, m1.SourcePath, "and the file outside it")
			assert.NotContains(t, said, v1, "a refused %s shows nothing of it", verb)
			// The #2411 review: it says what it refuses to do, and not
			// where the file would be placed, as get's refusal does.
			assert.Contains(t, said, verb+": refusing to read upload ")
			assert.NotContains(t, said, "placed under its whole path", "%s writes nothing", verb)

			assert.Contains(t, run(path.Dir(bY), verb+" y.txt"), v2, "a file under v2's root is read")
			assert.Contains(t, run(path.Dir(aY), verb+" --allow-mixed-roots y.txt"), v1, "--allow-mixed-roots reads it")

			// Its whole path, quoted.
			assert.Contains(t, run("", verb+` "`+bY+`"`), v2)
			assert.Contains(t, run("", verb+` --allow-mixed-roots '/`+aY+`'`), v1)
		})
	}
}
