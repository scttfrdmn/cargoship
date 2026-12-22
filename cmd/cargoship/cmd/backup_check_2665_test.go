package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBackupCheck_PrintsAWordForEachAnswer pins the review of #2665, round
// 8, finding 3, by running the check prune's messages give (backupCheck)
// against an aws stand-in. The check printed nothing for a compaction, and
// nothing too when the GET failed or the object wasn't a gzipped manifest,
// and the advice read nothing as a compaction, to be marked checked. Each
// answer is now a word it prints, and every failure fails the command with
// nothing on stdout.
func TestBackupCheck_PrintsAWordForEachAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the check is a POSIX shell command")
	}
	for _, tool := range []string{"bash", "gunzip", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s isn't on PATH", tool)
		}
	}
	dir := t.TempDir()
	// The aws stand-in: `aws s3 cp URL -` prints the body, or fails as S3's
	// refusal does.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "aws"), []byte("#!/bin/sh\n"+
		"if [ -n \"$FAKE_AWS_FAIL\" ]; then echo 'download failed: An error occurred (403) when calling the "+
		"HeadObject operation: Forbidden' >&2; exit 1; fi\n"+
		"cat \"$FAKE_AWS_BODY\"\n"), 0o700))
	gzipped := func(m *manifest.Manifest) []byte {
		t.Helper()
		b, err := m.ToJSONCompressed()
		require.NoError(t, err)
		return b
	}
	cmdText := backupCheck("s3://bk/p/uploads/u2/manifest.json.gz")
	cmdText = cmdText[strings.Index(cmdText, "`")+1:]
	cmdText = cmdText[:strings.Index(cmdText, "`")]
	for _, tc := range []struct {
		name string
		body []byte
		fail bool
		want string // "" is no answer: no output, and a non-zero exit
	}{
		{"a compaction", gzipped(&manifest.Manifest{UploadID: "u2"}), false, "COMPACTION"},
		{"a manifest that builds on the version before it",
			gzipped(&manifest.Manifest{UploadID: "u2", PreviousManifestID: "u1"}), false, "BUILDS-ON"},
		{"S3 refuses the GET", nil, true, ""},
		{"an object that isn't gzipped", []byte(`{"upload_id":"u2"}`), false, ""},
		{"gzipped JSON that isn't a manifest", gzipped(&manifest.Manifest{}), false, ""},
		{"an empty object", []byte{}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := filepath.Join(t.TempDir(), "body")
			require.NoError(t, os.WriteFile(body, tc.body, 0o600))
			c := exec.Command("bash", "-c", cmdText)
			c.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_AWS_BODY="+body)
			if tc.fail {
				c.Env = append(c.Env, "FAKE_AWS_FAIL=1")
			}
			var stdout, stderr bytes.Buffer
			c.Stdout, c.Stderr = &stdout, &stderr
			err := c.Run()
			if tc.want == "" {
				assert.Error(t, err, "no answer fails the command: stderr %q", stderr.String())
				assert.Empty(t, stdout.String(), "and prints no word")
				return
			}
			require.NoError(t, err, stderr.String())
			assert.Equal(t, tc.want+"\n", stdout.String())
		})
	}
}
