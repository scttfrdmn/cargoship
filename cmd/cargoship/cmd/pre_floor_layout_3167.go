package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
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

// writerLook is what a fleet writer's sync keeps of its look in the trees
// where a release before v0.58.0 stored its prefix's uploads (#3167
// review). The writer policy v0.58.0 emits grants that listing
// (fleet.WriterIAMPolicy); one made before doesn't, and the writer warns
// of the denial every cycle, so the warning names the one statement that
// ends it (preFloorListWay), and the heartbeat carries it
// (fleet.SourceStatus.PreFloorUnchecked), as fleet status shows.
type writerLook struct {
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
	return &writerLook{}
}

// preFloorListWay is the way on from a look in the trees of
// manifest.PreFloorTrees(prefix) in bucket that S3 denied a sync, denied,
// whose client is in region: the one statement that grants it, which a
// fleet writer policy made before v0.58.0 lacks
// (fleet.PreFloorListStatement), to add to the writer's policy with
// nothing else in it changed (#3250 review). A way that rebuilt the whole
// policy from what the sync knows dropped what it doesn't, as a writer's
// --write-only or KMS key. Its ARN is in region's partition; a region in
// none, or none, is taken to be in aws, and the way says how another
// partition changes it. It is "" when the statement doesn't grant every
// prefix denied, as under a policy that denies the listing of prefix
// itself, which it isn't the grant of, or can't be written, for a prefix
// IAM would read as a pattern.
func preFloorListWay(region, bucket, prefix string, denied []manifest.PreFloorDenied) string {
	if fleet.CheckRegionName(region) != nil {
		region = ""
	}
	st, known, err := fleet.PreFloorListStatement(fleet.WriterPolicyOptions{Bucket: bucket, DataPrefix: prefix,
		Region: region})
	twin := "/"
	if p := manifest.NormalizePrefix(prefix); p != "" {
		twin += p + "/"
	}
	if err != nil || slices.ContainsFunc(denied, func(d manifest.PreFloorDenied) bool {
		return !strings.HasPrefix(d.Prefix, twin)
	}) {
		return ""
	}
	partition := ""
	if !known {
		partition = " (its ARN names the aws partition, as the region is unknown: in another, such as aws-cn or " +
			"aws-us-gov, it names that one, arn:aws-cn:s3:::…)"
	}
	return fmt.Sprintf("A fleet writer policy made before %s lacks that grant, and its writer warns so every cycle. "+
		"To end it, add this statement to the writer's policy, and change nothing else in it%s: %s", floor.Release,
		partition, st)
}

// judgePreFloor is judgePreFloor of the store's prefix for a sync, which
// writes and destroys nothing (manifest.PreFloorWrites), printing to
// stderr, with the way on from a look S3 denied (preFloorListWay). A fleet
// writer's sync (s.writer) keeps it; a cycle's (writerLook.logged) doesn't
// print it.
func (s syncManifestStore) judgePreFloor(ctx context.Context) error {
	if s.s3 == nil {
		return nil
	}
	r := manifest.CheckPreFloor(ctx, s.s3, s.bucket, s.prefix, "")
	warnings, err := r.Judge(manifest.PreFloorWrites, "", false)
	for _, line := range warnings {
		if len(r.Denied) > 0 {
			if way := preFloorListWay(s.s3.Options().Region, s.bucket, s.prefix, r.Denied); way != "" {
				line += ". " + way
			}
		}
		if s.writer == nil || len(r.Denied) == 0 {
			_, _ = fmt.Fprintln(termsafe.Stderr(), line)
			continue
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
