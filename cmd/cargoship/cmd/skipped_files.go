package cmd

import (
	"fmt"
	"io"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// leftOutListed is how many of the files a run left out leftOutError lists.
const leftOutListed = 50

// leftOutError returns the error a command exits with for result, a run that
// left out files that vanished, were replaced, or changed while they were
// read (#1766): a *pipeline.SkippedFilesError, which exits 1. It stored and
// recorded every other file and wrote its manifest. It lists them on w first,
// with --quiet too, since the exit code alone doesn't say which. nil when it
// left none out.
func leftOutError(w io.Writer, result *pipeline.Result) error {
	left := result.SkippedError()
	if left == nil {
		return nil
	}
	_, _ = fmt.Fprintf(w, "\n⚠️  Upload %s left out %d %s that vanished, were replaced or changed while %s read. "+
		"Its manifest records every other file; run it again to store these as they are then:\n",
		left.UploadID, len(left.Files), plural(len(left.Files), "file", "files"), plural(len(left.Files), "it was", "they were"))
	for i, f := range left.Files {
		if i == leftOutListed {
			_, _ = fmt.Fprintf(w, "   … and %d more (--json lists every one)\n", len(left.Files)-leftOutListed)
			break
		}
		_, _ = fmt.Fprintf(w, "   • %q, %s: %s\n", f.Path, f.Reason, f.Detail)
	}
	return left
}
