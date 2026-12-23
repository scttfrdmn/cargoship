//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// TestShellCatHead_WriteAFilesBytesAsTheyAre pins the other side of #2815's
// second change: the archive shell's cat and head copy a file's bytes, which
// are data, not text the CLI prints, so they are written as they are, on a
// terminal as when piped; escaping them would change them. The file holds
// ESC, NUL, CR and CRLF, the C1 CSI both as UTF-8 and as a bare 0x9b, DEL, a
// bidi override, and invalid UTF-8 (0xff 0xfe, and a character cut short).
// The shell is opened as main runs it, with the process's stdout a pipe,
// made terminal-safe for the terminal case, so it writes to termsafe.Stdout.
//
// head writes each of its lines with a newline, and bufio.ScanLines drops a
// CR just before one, as it did before #2815; its file has no CRLF, so its
// bytes out are its bytes in.
func TestShellCatHead_WriteAFilesBytesAsTheyAre(t *testing.T) {
	const (
		catBytes  = "ESC\x1b[2J NUL\x00 CR\rx CRLF\r\n C1 \xc2\x9b2J bare \x9b2J bad \xff\xfe cut \xe6\x97 DEL\x7f bidi \u202e.\nno newline at the end \x1b"
		headBytes = "ESC\x1b[2J NUL\x00 CR\rx\n C1 \xc2\x9b2J bare \x9b2J\nbad \xff\xfe cut \xe6\x97 DEL\x7f bidi \u202e.\n"
	)
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("shell-raw-2815-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"cat.dat": catBytes, "head.dat": headBytes})
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 1)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID

	for _, terminal := range []bool{false, true} {
		for _, c := range []struct{ verb, file, want string }{
			{"cat", "cat.dat", catBytes},
			{"head", "head.dat", headBytes},
		} {
			t.Run(fmt.Sprintf("%s terminal %v", c.verb, terminal), func(t *testing.T) {
				r, w, err := os.Pipe()
				require.NoError(t, err)
				drained := drainPipe(r)
				orig := os.Stdout
				os.Stdout = w
				var shellOut string
				func() {
					defer func() { os.Stdout = orig }()
					if terminal {
						defer termsafe.Filter(w)()
					}
					sh, err := openArchiveShell(context.Background(), url, testRegion, 0, shellTrust{}, false)
					require.NoError(t, err)
					if terminal {
						assert.Same(t, termsafe.Writer(w), sh.out, "the shell writes to the terminal-safe writer")
					} else {
						assert.Same(t, w, sh.out, "piped, the shell writes to stdout itself")
					}
					var p string
					for shellPath, recorded := range sh.paths {
						if filepath.Base(recorded) == c.file {
							p = shellPath
						}
					}
					require.NotEmpty(t, p, "the shell lists %s: %v", c.file, sh.paths)
					shellOut = p
					line := c.verb + ` "/` + p + `"`
					if c.verb == "head" {
						line += " 100"
					}
					sh.dispatch(context.Background(), line)
				}()
				require.NoError(t, w.Close())
				got := <-drained
				require.True(t, strings.HasSuffix(got, c.want),
					"%s writes the file's bytes as they are, and nothing after them:\n%q\nwant suffix:\n%q", c.verb, got, c.want)
				t.Logf("%s %s: %d bytes of the file, after %q", c.verb, shellOut, len(c.want), strings.TrimSuffix(got, c.want))
			})
		}
	}
}
