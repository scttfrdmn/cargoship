//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keptGone2512 is the line a restore's error ends with when files
// --skip-existing kept at its pre-flight were gone by the time they would
// be read (keptGoneRetry), up to how to restore them.
const keptGone2512 = "1 file(s) that --skip-existing kept when the objects this restore reads were judged had gone by " +
	"the time they would be read, so their objects weren't read: "

// a2512 is a.txt's content, of the size given.
func a2512(size int) string {
	line := "cargoship-test 2512 a, kept, then gone after the pre-flight\n"
	return strings.Repeat(line, max(size/len(line), 1))
}

// kept2512 uploads a.txt, holding a, and b.txt to prefix, one object each,
// writes a local copy of a.txt under a new destination for --skip-existing
// to keep, and returns the upload's URL, the destination, the copy's path,
// and each file's object key.
func (e *uploadEmulator) kept2512(t *testing.T, prefix, a string) (src, dest, kept string, objects map[string]string) {
	t.Helper()
	src, objects = e.direct2475(t, prefix, map[string]string{"a.txt": a, "b.txt": "cargoship-test 2512 b\n"})
	dest = t.TempDir()
	kept = filepath.Join(dest, "a.txt")
	require.NoError(t, os.WriteFile(kept, []byte("a local copy of a.txt\n"), 0o600))
	return src, dest, kept, objects
}

// TestRestore_AKeptFileGoneAfterThePreflightIsntReadUnretrieved pins
// #2512 for an archived chunk. With --skip-existing, the Glacier pre-flight
// leaves the chunks only kept files need out of its checks and its
// retrieval request (#2234), and BatchRestore decided again which files it
// keeps. a.txt was kept at the pre-flight, so its chunk, in GLACIER, wasn't
// retrieved, and removed before the reads, so BatchRestore didn't keep it,
// and sent a GET of a chunk the restore never asked S3 to retrieve, which
// failed. BatchRestore keeps the files the pre-flight kept now: a.txt
// fails, unread, and the restore says to run it again. Run again, a.txt
// isn't kept, so its chunk is checked, and its retrieval requested.
func TestRestore_AKeptFileGoneAfterThePreflightIsntReadUnretrieved(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	src, dest, kept, objects := e.kept2512(t, "kept-gone-2512-glacier", a2512(0))
	a, b := objects["a.txt"], objects["b.txt"]
	e.freeze(t, a)
	glacier := newGlacierProxy(t)
	p := newHeadHookProxy2475(t, glacier.url, e.bucket)

	removed := p.removeOnHead(b, kept)
	out, err := runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--skip-existing")
	require.NoError(t, removed(), "the hook ran, and removed a.txt during the pre-flight")
	assert.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v", err)
	assert.Zero(t, p.getsOf(a), "GETs of a's chunk, whose retrieval wasn't requested")
	assert.Zero(t, glacier.restores.Load(), "nor is it requested now")
	assert.ErrorContains(t, err, "a.txt: "+manifest.ErrKeptGone.Error())
	assert.ErrorContains(t, err, keptGone2512+"run the restore again to restore them")
	assert.NoFileExists(t, kept)
	got, rerr := os.ReadFile(filepath.Join(dest, "b.txt"))
	require.NoError(t, rerr, out)
	assert.Equal(t, "cargoship-test 2512 b\n", string(got))

	out, err = runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--skip-existing")
	require.Error(t, err, out)
	assert.Equal(t, ExitPending, ExitCode(err), "a's chunk is checked now, and is in GLACIER: %v\n%s", err, out)
	assert.Equal(t, int64(1), glacier.restores.Load(), "its retrieval is requested")
	assert.Zero(t, p.getsOf(a))
}

// TestRestore_AKeptFileGoneAfterThePreflightIsntReadUnpriced pins #2512
// for a chunk in GLACIER_IR, readable at once, but billed for each GB
// read. The pre-flight prices the reads of the chunks it checks, and
// counts them against --max-restore-cost, but not of those only kept
// files need (#2234). a.txt was kept at the pre-flight, and removed before
// the reads, so BatchRestore read its chunk, unpriced, past the cap. It
// fails, unread, now. Run again, its chunk's read is priced: 8 MiB of
// GLACIER_IR, about $0.0002, which a cap of $0.0001 refuses, and a larger
// one lets the restore read.
func TestRestore_AKeptFileGoneAfterThePreflightIsntReadUnpriced(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	content := a2512(8 << 20)
	src, dest, kept, objects := e.kept2512(t, "kept-gone-2512-ir", content)
	a, b := objects["a.txt"], objects["b.txt"]
	e.inClass(t, s3types.StorageClassGlacierIr, a, b)
	p := newHeadHookProxy2475(t, substrateURL, e.bucket)

	removed := p.removeOnHead(b, kept)
	// The #2536 review, N1: with --json, the restore says how to restore
	// a.txt too.
	out, err := runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--skip-existing",
		"--max-restore-cost", "100", "--json")
	require.NoError(t, removed(), "the hook ran, and removed a.txt during the pre-flight")
	assert.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v", err)
	assert.Contains(t, out, `"restored":1,"failed":1,`, "the --json report")
	assert.Zero(t, p.getsOf(a), "GETs of a's chunk, whose read wasn't priced")
	assert.Equal(t, 1, p.getsOf(b), "b's chunk, whose read was, is read")
	assert.ErrorContains(t, err, "a.txt: "+manifest.ErrKeptGone.Error())
	assert.ErrorContains(t, err, keptGone2512+"run the restore again to restore them; it then judges their objects, "+
		"prices their reads and requests any retrieval they need first")
	assert.NoFileExists(t, kept)
	assert.FileExists(t, filepath.Join(dest, "b.txt"))

	out, err = runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--skip-existing",
		"--max-restore-cost", "0.0001")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "exceeds --max-restore-cost $0.0001", "a's read is priced now, and counted against the cap")
	assert.Zero(t, p.getsOf(a))
	assert.NoFileExists(t, kept)

	out, err = runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--skip-existing",
		"--max-restore-cost", "100")
	require.NoError(t, err, out)
	assert.Equal(t, 1, p.getsOf(a), "under a cap that its price fits, it is read")
	got, rerr := os.ReadFile(kept)
	require.NoError(t, rerr, out)
	assert.Equal(t, content, string(got))
}

// TestBrowse_AKeptFileGoneAfterThePreflightIsntReadUnpriced pins #2512
// for browse, which takes restore's pre-flight (glacierPreflight), and
// decided again too which files it keeps.
func TestBrowse_AKeptFileGoneAfterThePreflightIsntReadUnpriced(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	src, dest, kept, objects := e.kept2512(t, "kept-gone-2512-browse", a2512(0))
	a, b := objects["a.txt"], objects["b.txt"]
	e.inClass(t, s3types.StorageClassGlacierIr, a, b)
	p := newHeadHookProxy2475(t, substrateURL, e.bucket)

	removed := p.removeOnHead(b, kept)
	out, err := runOut(t, newBrowseCmd(selectAllFiles), src, dest, "--region", testRegion, "--skip-existing",
		"--max-restore-cost", "100")
	require.NoError(t, removed(), "the hook ran, and removed a.txt during the pre-flight")
	assert.Error(t, err, out)
	assert.Zero(t, p.getsOf(a), "GETs of a's chunk, whose read wasn't priced")
	assert.ErrorContains(t, err, "a.txt: "+manifest.ErrKeptGone.Error())
	assert.ErrorContains(t, err, keptGone2512+"run browse again, and select them, to restore them")
	assert.NoFileExists(t, kept)
	assert.FileExists(t, filepath.Join(dest, "b.txt"))
}
