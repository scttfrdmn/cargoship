package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// judgePreFloor looks in the trees where a release before v0.58.0 stored
// the uploads of prefix in bucket, and no release since reads them
// (manifest.CheckPreFloor, #3167), for a command in mode. It prints each
// warning to w and returns the command's refusal, if any. A command that
// destroys refuses before its first write, so it calls this before any:
// allowFlag is its flag that leaves a tree S3 denied unchecked, "" for
// none, and allowed whether it is set. A nil client looks nowhere.
func judgePreFloor(ctx context.Context, w io.Writer, c *s3.Client, bucket, prefix string, mode manifest.PreFloorMode,
	allowFlag string, allowed bool) error {
	if c == nil {
		return nil
	}
	warnings, err := manifest.CheckPreFloor(ctx, c, bucket, prefix, "").Judge(mode, allowFlag, allowed)
	for _, line := range warnings {
		_, _ = fmt.Fprintln(w, line)
	}
	return err
}
