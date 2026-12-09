package cmd

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootDetours are destination prefixes path.Join cleans to the bucket root.
var rootDetours = []string{".", "./", "x/..", "x/../", "./.", "x/y/../..", "x//..", "/./", "x/./.."}

// rootClimbs are destination prefixes path.Join cleans above the bucket root.
var rootClimbs = []string{"..", "../", "../x", "x/../..", "./..", "x//../..", "/../x/", "../..", "x/../../y"}

// prefixCommand is a command that writes an upload, given the prefix it is
// to write under as what, DESTINATION or S3_URL with the URL, or --prefix.
type prefixCommand struct {
	name, what string
	args       []string
}

// prefixCommands are the commands that write an upload, each to prefix in
// bucket b, of the source src.
func prefixCommands(src, prefix string) []prefixCommand {
	return []prefixCommand{
		{"upload", "DESTINATION", []string{"upload", src, "s3://b/" + prefix}},
		{"upload --resume", "DESTINATION", []string{"upload", src, "s3://b/" + prefix, "--resume"}},
		{"upload --writer-id", "DESTINATION", []string{"upload", src, "s3://b/" + prefix, "--writer-id", "w1"}},
		{"sync", "S3_URL", []string{"sync", src, "s3://b/" + prefix}},
		{"create upload", "--prefix", []string{"create", "upload", src, "--bucket", "b", "--prefix", prefix}},
		{"create upload --resume", "--prefix", []string{"create", "upload", src, "--bucket", "b", "--prefix", prefix,
			"--resume", "--upload-id", "20261208-u"}},
		{"migrate", "DESTINATION", []string{"migrate", "s3://b/archive.tar.zst", "s3://b/" + prefix}},
	}
}

// runPrefixCommand runs args with an endpoint nothing listens on, so a
// command that got past the destination's checks can't reach AWS, and
// returns what it printed and its error. The caller sets
// CARGOSHIP_WRITER_ID.
func runPrefixCommand(t *testing.T, args []string) (string, error) {
	t.Helper()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	var out bytes.Buffer
	root := NewRootCmd(&out)
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

// TestDestination_APrefixThatCleansToTheBucketRoot pins #2095 item 4. A
// destination prefix that path.Join cleans to the bucket root, s3://b/. or
// s3://b/x/.., names the root by a detour. A direct upload before #2052
// stored its files at the bucket root's keys, uploads/<id>/files/…, apart
// from its manifest under x/../uploads/<id>/, and nothing tells such a file
// from a bucket-root upload's, so it can't be read back. upload, sync, create
// upload and migrate took such a prefix. They refuse it now, exit 2, before
// any AWS call. sync --writer-id refuses it as a fleet base with a "." or
// ".." segment (#1611).
func TestDestination_APrefixThatCleansToTheBucketRoot(t *testing.T) {
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	for _, prefix := range rootDetours {
		for _, c := range prefixCommands(src, prefix) {
			t.Run(c.name+" "+prefix, func(t *testing.T) {
				out, err := runPrefixCommand(t, c.args)
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, c.what+` "`)
				assert.ErrorContains(t, err, "names the bucket root by a detour")
				assert.ErrorContains(t, err, "(#2095)")
			})
		}
	}
}

// TestDestination_APrefixThatCleansAboveTheBucketRoot pins the #2107
// review's Low. A destination prefix that path.Join cleans above the bucket
// root, s3://b/.. or s3://b/x/../.., gives each key of the upload ".."
// segments that outnumber the segments before them, which AWS documents as
// an invalid key for every request ("Naming Amazon S3 objects"). The
// commands took such a prefix and failed at the upload's first write, after
// scanning and pricing the source and saving a local resume state. They
// refuse it now, exit 2, before any AWS call, saying so. With a writer id,
// upload checks the destination before the writer's segment is joined to
// it, so s3://b/.. isn't refused as ../writers/<id>.
func TestDestination_APrefixThatCleansAboveTheBucketRoot(t *testing.T) {
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	for _, prefix := range rootClimbs {
		for _, c := range prefixCommands(src, prefix) {
			t.Run(c.name+" "+prefix, func(t *testing.T) {
				out, err := runPrefixCommand(t, c.args)
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, c.what+` "`)
				assert.ErrorContains(t, err, "climbs above the bucket root")
				assert.ErrorContains(t, err, "(#2095)")
			})
		}
	}
}

// TestUpload_AWriterIDOnADestinationWithADotSegment pins the #2107 review's
// nit. With a writer id, upload path.Join-ed the writer's segment to the
// destination prefix, which resolved its "." and ".." segments: s3://b/x/../y
// stored under y/writers/<id>/, another prefix than the one typed, while sync
// --writer-id refuses that URL, as a fleet base (#1611). upload refuses it
// too now, exit 2, by the same rule. Its error names the destination as the
// upload's, not as a fleet base (#2107 re-review nit), where the upload would
// have gone, and the destination that names it. Without a writer id, the
// prefix is keyed as typed, and isn't refused.
func TestUpload_AWriterIDOnADestinationWithADotSegment(t *testing.T) {
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	for _, tc := range []struct{ prefix, seg, cleaned string }{
		{"x/../y", "..", "y"},
		{"x/./y", ".", "x/y"},
		{"./y", ".", "y"},
		{"x/y/.", ".", "x/y"},
		{"x/y/../z", "..", "x/z"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			url := "s3://b/" + tc.prefix
			out, err := runPrefixCommand(t, []string{"upload", src, url, "--writer-id", "w1"})
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, `DESTINATION "`+url+`" has a "`+tc.seg+`" segment, which a writer id's prefix can't take`)
			assert.ErrorContains(t, err, "would be stored under "+tc.cleaned+"/writers/w1/, not under the prefix as typed (#2095)")
			assert.ErrorContains(t, err, "Give the destination without it: s3://b/"+tc.cleaned)
			assert.NotContains(t, err.Error(), "fleet base", "an upload's destination is no fleet base")

			out, err = runPrefixCommand(t, []string{"sync", src, url, "--writer-id", "w1"}) // #1611, as before
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "sync: %v", err)
			assert.ErrorContains(t, err, `fleet base "`+tc.prefix+`" has a "`, "sync")
			assert.ErrorContains(t, err, "(#1611)", "sync")
		})
	}
	t.Run("an env writer id", func(t *testing.T) {
		t.Setenv("CARGOSHIP_WRITER_ID", "w1")
		out, err := runPrefixCommand(t, []string{"upload", src, "s3://b/x/../y"})
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, `DESTINATION "s3://b/x/../y" has a ".." segment`)
		assert.ErrorContains(t, err, "would be stored under y/writers/w1/")
	})
}

// TestRootDetourPrefix: a prefix path.Join cleans to the bucket root, or
// above it, is refused, each with its own reason. The bucket root itself,
// and a prefix that cleans to another one, keeps an interior "//", or has a
// segment that only starts or ends with dots, are taken as before.
func TestRootDetourPrefix(t *testing.T) {
	for _, p := range rootDetours {
		err := rootDetourPrefix("--prefix", p, p, "no --prefix")
		assert.ErrorContains(t, err, "names the bucket root by a detour", p)
	}
	for _, p := range rootClimbs {
		err := rootDetourPrefix("--prefix", p, p, "no --prefix")
		assert.ErrorContains(t, err, "climbs above the bucket root", p)
	}
	for _, p := range []string{"", "/", "//", "x", "x/y", "x//y", "x/./y", "x/../y", "x/y/../../z", "...",
		".x", "x.", "..x", "x..", "x/..y"} {
		assert.NoError(t, rootDetourPrefix("--prefix", p, p, "no --prefix"), p)
	}
}
