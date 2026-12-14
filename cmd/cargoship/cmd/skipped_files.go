package cmd

import (
	"errors"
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
	n := len(left.Files)
	_, _ = fmt.Fprintf(w, "\n⚠️  Upload %s left out %d %s that vanished, %s replaced or changed while %s read. "+
		"Its manifest records every other file; run it again to store %s as %s then:\n",
		left.UploadID, n, plural(n, "file", "files"), plural(n, "was", "were"), plural(n, "it was", "they were"),
		plural(n, "it", "them"), plural(n, "it is", "they are"))
	for i, f := range left.Files {
		if i == leftOutListed {
			_, _ = fmt.Fprintf(w, "   … and %d more (--json lists every one)\n", len(left.Files)-leftOutListed)
			break
		}
		_, _ = fmt.Fprintf(w, "   • %q, %s: %s\n", f.Path, f.Reason, f.Detail)
	}
	return left
}

// uploadOutcome is the error upload exits with once its manifest is stored:
// the files it left out (#1766), which it lists on w, and a DVC step that
// failed (#2213), which it names. Either exits 1, and with both the error
// joins them, so --json still lists the files left out. nil when neither.
func uploadOutcome(w io.Writer, result *pipeline.Result, bucket, prefix string, dvcFailed error) error {
	left := leftOutError(w, result)
	if dvcFailed == nil {
		return left
	}
	stored := fmt.Errorf("upload %s is stored (s3://%s/%s), but %w", result.UploadID, bucket, prefix, dvcFailed)
	if left == nil {
		return stored
	}
	return errors.Join(stored, left)
}
