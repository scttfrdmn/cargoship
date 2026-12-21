package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWatchRoot_PinIsAbsolute pins the #1717 follow-up: watchRoot pinned
// filepath.EvalSymlinks of the watch path, which is relative for a relative
// path through a relative link. From another working directory the pin named
// another directory. It is absolute; a relative pin saved before names the
// same directory from here, so it is pinned again, absolute, not refused.
func TestWatchRoot_PinIsAbsolute(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(base, "real", "docs"), 0o750))
	if err := os.Symlink("real", filepath.Join(base, "share")); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	t.Chdir(base)
	docs := filepath.Join("share", "docs")
	want := filepath.Join(base, "real", "docs")

	dir, pin, err := watchRoot(docs, true, "", pullRootLinkHints)
	require.NoError(t, err)
	assert.True(t, pin, "the first cycle pins it")
	assert.Equal(t, want, dir, "the pin must be absolute")

	dir, pin, err = watchRoot(docs, true, filepath.Join("real", "docs"), pullRootLinkHints)
	require.NoError(t, err, "a relative pin of the same directory")
	assert.Equal(t, want, dir)
	assert.True(t, pin, "a relative pin is pinned again, absolute")

	dir, pin, err = watchRoot(docs, true, want, pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, want, dir)
	assert.False(t, pin)
}

// TestWriters_ReadTheKeyCaseConfigValidateReads pins the #1614 nits
// follow-up: config --validate reads the file through viper, which folds key
// case, so Storage.Default_Storage_Class: glacierr failed it. A writer read
// the same file exact-case, stored its data in STANDARD, and only warned that
// the key had no effect. Both read it now: the writer stores in the class the
// key names, and refuses one S3 doesn't have.
func TestWriters_ReadTheKeyCaseConfigValidateReads(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1614 key case\n"), 0o600))
	upload := []string{"create", "upload", src, "--bucket", "bkt", "--region", "us-east-1", "--quiet", "--ignore-budget"}

	t.Run("a class S3 has", func(t *testing.T) {
		fake := configHome(t, "Storage:\n  Default_Storage_Class: STANDARD_IA\n")
		out, _ := runWithConfig(t, upload...) // the fake refuses the PutObject
		require.NotNil(t, firstPut(fake.seen()), "no PutObject sent: %s", out)
		assert.Equal(t, []string{"STANDARD_IA"}, putClasses(fake.seen()), "the classes the data was stored in")
	})
	t.Run("one it doesn't", func(t *testing.T) {
		configHome(t, "Storage:\n  Default_Storage_Class: glacierr\n")
		_, vErr := runWithConfig(t, "config", "--validate")
		require.Error(t, vErr, "config --validate must fail the class")

		fake := configHome(t, "Storage:\n  Default_Storage_Class: glacierr\n")
		_, err := runWithConfig(t, upload...)
		require.Error(t, err, "create upload must refuse the class config --validate fails")
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "storage.default_storage_class")
		assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
	})
	t.Run("a section set twice in two cases", func(t *testing.T) {
		const twice = "aws:\n  region: us-east-1\nAWS:\n  profile: p\n"
		configHome(t, twice)
		_, vErr := runWithConfig(t, "config", "--validate")
		require.Error(t, vErr)
		assert.Equal(t, ExitUsage, ExitCode(vErr), "refused as the writers refuse it (#2616): %v", vErr)

		fake := configHome(t, twice)
		_, err := runWithConfig(t, upload...)
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "aws is set twice")
		assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
	})
}

// TestUploadTarget_RefusesWhatResumeRefuses pins the #1744 follow-up:
// resolveUploadTarget refused an upload ID with "/" or the "uploads" marker,
// while resume.ValidateUploadID also refuses "\" and "..", so such an ID
// went on to a request. One rule refuses both, exit 2.
func TestUploadTarget_RefusesWhatResumeRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		id   string
	}{
		{"--upload-id with a backslash", nil, `a\b`},
		{"--upload-id ..", nil, ".."},
		{"--upload-id holding ..", nil, "a..b"},
		{"a URL whose ID has a backslash", []string{`s3://b/p/uploads/a\b`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, p, u := "b", "p", tc.id
			if tc.args != nil {
				b, p = "", ""
			}
			err := resolveUploadTarget(tc.args, &b, &p, &u)
			require.Error(t, err, "accepted as bucket %q, prefix %q, upload ID %q", b, p, u)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "is not an upload ID")
		})
	}
	for _, path := range [][]string{{"info"}, {"delete"}} {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			fake := configHome(t, "")
			out, err := runRootAll(t, append(path, "--bucket", "b", "--upload-id", `a\b`)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Empty(t, fake.seen(), "an S3 request was sent")
		})
	}
}
