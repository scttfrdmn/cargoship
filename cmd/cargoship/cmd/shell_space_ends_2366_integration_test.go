//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShellCat_ANameWithASpaceAtEitherEnd pins #2366: of an upload holding
// both " lead.txt" and lead.txt, and both "trail.txt " and trail.txt, a quoted
// `cat " lead.txt"` printed lead.txt, as the shell trimmed the name. It now
// prints the file it names, read back from the stored upload.
func TestShellCat_ANameWithASpaceAtEitherEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops a trailing space from a file name")
	}
	e := newUploadEmulator(t)
	const prefix = "shell-space-ends-2366"
	src := t.TempDir()
	files := map[string]string{
		"lead.txt":   "cargoship-test 2366 lead.txt\n",
		" lead.txt":  "cargoship-test 2366 space-lead.txt\n",
		"trail.txt":  "cargoship-test 2366 trail.txt\n",
		"trail.txt ": "cargoship-test 2366 trail.txt-space\n",
	}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(body), 0o600))
	}
	id := e.uploadedIDWith(t, src, prefix, "--direct-upload=false")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	var sh *archiveShell
	var err error
	loaded := captureStdout(t, func() {
		sh, err = openArchiveShell(context.Background(), url, testRegion, 0, shellTrust{}, false)
	})
	require.NoError(t, err, loaded)
	var out bytes.Buffer
	sh.out = &out

	for line, name := range map[string]string{
		`cat " lead.txt"`:   " lead.txt",
		`cat \ lead.txt`:    " lead.txt",
		`cat 'trail.txt '`:  "trail.txt ",
		`head "trail.txt "`: "trail.txt ",
		`cat lead.txt`:      "lead.txt",
		`cat trail.txt`:     "trail.txt",
	} {
		t.Run(line, func(t *testing.T) {
			out.Reset()
			sh.dispatch(context.Background(), line)
			said := out.String()
			assert.Contains(t, said, files[name], "%s", said)
			for other, body := range files {
				if other != name {
					assert.NotContains(t, said, body, "%s shows only %q", line, name)
				}
			}
		})
	}
}
