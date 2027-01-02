package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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

// writerLook is what a fleet writer's sync keeps of its look in the trees
// where a release before v0.58.0 stored its prefix's uploads (#3167
// review). The writer policy v0.58.0 emits grants that listing
// (fleet.WriterIAMPolicy); one made before doesn't, and the writer warns
// of the denial every cycle, so the warning says how to end it, and the
// heartbeat carries it (fleet.SourceStatus.PreFloorUnchecked), as fleet
// status shows.
type writerLook struct {
	// writerID is the writer's ID; "" for a cycle with none, whose warning
	// names the grant alone.
	writerID string
	// logged is a cycle's, whose caller logs the warning, as runOneSync
	// prints nothing: the look doesn't print it.
	logged bool
	// denied are the prefixes S3 denied the look, and warning what the sync
	// warns of them; both empty when S3 denied none.
	denied  []string
	warning string
}

// into returns res, the result of a cycle that returned err, with what l
// kept of its look: a new result for a failed cycle that returned none.
func (l *writerLook) into(res *syncRunResult, err error) *syncRunResult {
	if l.warning == "" || (res == nil && err == nil) {
		return res
	}
	if res == nil {
		res = &syncRunResult{}
	}
	res.PreFloorWarning, res.PreFloorUnchecked = l.warning, l.denied
	return res
}

// writerLookOf is the writerLook of a sync by fleet writer id, which prints
// what it keeps; nil for a sync with no writer ID.
func writerLookOf(id string) *writerLook {
	if id == "" {
		return nil
	}
	return &writerLook{writerID: id}
}

// writerListGrantWay is the way on from a look in those trees that S3
// denied fleet writer writerID, whose data is under prefix in bucket: the
// policy `ghostship iam-policy` emits now, which grants it, in place of the
// writer's. A --config-url agent's data is at the bucket root's
// writers/<id>/, and its policy is emitted for the fleet's base; one whose
// data is under the base has its policy emitted for that base with
// --data-under-base. `ghostship init --mint` refuses a writer whose
// identity exists, so a minted writer's policy takes it as a new default
// version of its managed policy.
func writerListGrantWay(bucket, prefix, writerID string) string {
	cmd := fmt.Sprintf("cargoship ghostship iam-policy s3://%s/BASE --writer-id %s", termsafe.Line(bucket),
		termsafe.Line(writerID))
	where := ", BASE the fleet's base,"
	if base, ok := strings.CutSuffix(manifest.NormalizePrefix(prefix), "/"+pipeline.WriterPrefix("", writerID)); ok {
		cmd = fmt.Sprintf("cargoship ghostship iam-policy s3://%s/%s --writer-id %s --data-under-base",
			termsafe.Line(bucket), termsafe.Line(base), termsafe.Line(writerID))
		where = ""
	}
	return fmt.Sprintf("A fleet writer policy made before %s lacks that grant: put the one `%s` emits%s in its place "+
		"(with --write-only for a writer `ghostship init --mint` made, as a new default version of its managed policy "+
		"%s), or this writer warns so every cycle", floor.Release, cmd, where,
		termsafe.Line(fleet.WriterIdentityName(writerID)))
}

// judgePreFloor is judgePreFloor of the store's prefix for a sync, which
// writes and destroys nothing (manifest.PreFloorWrites), printing to
// stderr. A fleet writer's sync (s.writer) names the way on from a look S3
// denied, and keeps it; a cycle's (writerLook.logged) doesn't print it.
func (s syncManifestStore) judgePreFloor(ctx context.Context) error {
	if s.s3 == nil {
		return nil
	}
	r := manifest.CheckPreFloor(ctx, s.s3, s.bucket, s.prefix, "")
	warnings, err := r.Judge(manifest.PreFloorWrites, "", false)
	for _, line := range warnings {
		if s.writer == nil || len(r.Denied) == 0 {
			_, _ = fmt.Fprintln(termsafe.Stderr(), line)
			continue
		}
		if s.writer.writerID != "" {
			line += ". " + writerListGrantWay(s.bucket, s.prefix, s.writer.writerID)
		}
		s.writer.warning = strings.TrimPrefix(line, "⚠️  ")
		s.writer.denied = s.writer.denied[:0]
		for _, d := range r.Denied {
			s.writer.denied = append(s.writer.denied, d.Prefix)
		}
		if !s.writer.logged {
			_, _ = fmt.Fprintln(termsafe.Stderr(), line)
		}
	}
	return err
}
