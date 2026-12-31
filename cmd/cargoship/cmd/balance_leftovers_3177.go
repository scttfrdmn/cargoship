package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rebalanceAfterLeftovers is runRebalancing of upload uploadID, whose
// manifest m was read from src, once the leftovers of earlier balances of
// it are removed (removeBalanceLeftovers, the #3177 review); a dry run says
// what --execute would remove.
func rebalanceAfterLeftovers(ctx context.Context, cmd *cobra.Command, m *manifest.Manifest, src manifest.ManifestSource,
	s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, dryRun bool,
	storedAs *manifest.StoredSSE, reads *chunkReadCheck, store ...manifest.WriteOption) error {
	removeBalanceLeftovers(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), s3Client, kmsClient, bucket, prefix, m, src, dryRun)
	return runRebalancing(ctx, cmd, m, src, s3Client, kmsClient, bucket, prefix, uploadID, dryRun, storedAs, reads,
		store...)
}

// balanceLeftovers is what earlier balances of an upload left under its own
// root, uploads/<id>/, that its manifest doesn't name (findBalanceLeftovers).
type balanceLeftovers struct {
	root    string    // the upload's own root
	keys    []string  // the leftovers
	written time.Time // when anything under root was last written, or a multipart upload there got a part
	now     time.Time // S3's clock at the listing, else the local one
}

// findBalanceLeftovers lists the own root under prefix of m's upload, and
// returns what earlier balances of it left there that m doesn't name (the
// #3177 review). A balance whose manifest write S3 got and didn't answer
// keeps its new chunks, since S3 can store the write later (#3160):
//
//   - If S3 never stores it, its new chunks, chunk-rebalance-N
//     (manifest.IsRebalanceChunkKey), are named by nothing, and a balance
//     after it numbers its own above a fresh offset, so none overwrites
//     them.
//   - If S3 stores it, the chunks that balance vacated are named by
//     nothing, since it stopped before it deleted them. A file a balance
//     moves records the chunk it came from (manifest.FileEntry
//     RebalancedFrom), so each is found by m's own files; one a balance
//     before moved out of a rebalance chunk is a chunk-rebalance-N key.
//
// Either way they were billed for good: "run balance again" left them.
func findBalanceLeftovers(ctx context.Context, client *s3.Client, bucket, prefix string,
	m *manifest.Manifest) (balanceLeftovers, error) {
	lo := balanceLeftovers{root: manifest.UploadsPrefix(prefix) + m.UploadID + "/"}
	origins := map[string]bool{}
	for _, f := range m.Files {
		if f.RebalancedFrom != "" {
			origins[manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.RebalancedFrom)] = true
		}
	}
	var found []string
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(lo.root)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return lo, fmt.Errorf("list s3://%s/%s: %w", bucket, lo.root, err)
		}
		if t, ok := awsmiddleware.GetServerTime(page.ResultMetadata); ok && lo.now.IsZero() {
			lo.now = t
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if lm := aws.ToTime(o.LastModified); lm.After(lo.written) {
				lo.written = lm
			}
			if strings.HasPrefix(key, lo.root) && (origins[key] || manifest.IsRebalanceChunkKey(prefix, bucket, key)) {
				found = append(found, key)
			}
		}
	}
	open, err := listOpenUploads(ctx, client, bucket, prefix, m.UploadID)
	if err != nil {
		return lo, err
	}
	if open.active.After(lo.written) {
		lo.written = open.active
	}
	if lo.now.IsZero() {
		lo.now = time.Now()
	}
	lo.keys = keysNotNamedBy(found, []*manifest.Manifest{m}, nil, prefix)
	return lo, nil
}

// removeBalanceLeftovers removes, before a balance --execute of m's upload,
// read from src, writes anything, what earlier balances of it left that m
// doesn't name (findBalanceLeftovers, the #3177 review), saying so on out,
// and its warnings on errOut. A dry run says what --execute would remove.
//
// It removes nothing while anything under the upload's root was written,
// or a multipart upload there got a part, within orphanQuietPeriod by S3's
// clock, as delete waits for an upload with no manifest: another balance
// may be writing its new chunks there, and its manifest would name them. By
// then a write S3 got and didn't answer has landed, or never will, so m is
// what is stored. It removes nothing either when the manifest changed since
// this balance read it, nor one that another upload's manifest names
// (vacatedChunksToDelete), as a version prune compacted names its former
// ancestors' chunks.
func removeBalanceLeftovers(ctx context.Context, out, errOut io.Writer, s3Client *s3.Client, kmsClient *kms.Client,
	bucket, prefix string, m *manifest.Manifest, src manifest.ManifestSource, dryRun bool) {
	lo, err := findBalanceLeftovers(ctx, s3Client, bucket, prefix, m)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(errOut, "Warning: couldn't look for chunks earlier balances left that the manifest doesn't "+
			"name, so none is removed: %s\n", termsafe.Line(err.Error()))
		return
	case len(lo.keys) == 0:
		return
	}
	where := "s3://" + bucket + "/" + lo.root
	if age := lo.now.Sub(lo.written); age < orphanQuietPeriod {
		_, _ = fmt.Fprintf(errOut, "Warning: left the %d chunk(s) earlier balances left under %s, which the manifest "+
			"doesn't name, in place: something there was written %s ago, and another balance may be writing it. A "+
			"balance --execute once nothing there has been written for %s removes them\n", len(lo.keys),
			termsafe.Line(where), max(age, 0).Round(time.Second), waitOf(orphanQuietPeriod))
		return
	}
	if dryRun {
		_, _ = fmt.Fprintf(out, "🧹 --execute removes the %d chunk(s) earlier balances left under %s, which the "+
			"manifest doesn't name\n", len(lo.keys), termsafe.Line(where))
		return
	}
	all, unreadable, lerr := listUploadManifestsChecked(ctx, s3Client, kmsClient, bucket, prefix)
	deletable, warning := vacatedChunksToDelete(errOut, lo.keys, all, unreadable, lerr, m.UploadID, prefix)
	if warning != "" {
		_, _ = fmt.Fprintf(errOut, "Warning: %s\n", warning)
	}
	if changed := manifestChangedSince(ctx, s3Client, src); changed != "" {
		_, _ = fmt.Fprintf(errOut, "Warning: left the %d chunk(s) earlier balances left in place: %s\n", len(lo.keys),
			changed)
		return
	}
	deleted, errs := pipeline.DeleteObsoleteChunks(ctx, s3Client, bucket, deletable)
	_, _ = fmt.Fprintf(out, "🧹 Removed %d of the %d chunk(s) earlier balances left under %s, which the manifest "+
		"doesn't name\n", deleted, len(lo.keys), termsafe.Line(where))
	warnChunkDeletes(errOut, errs)
}

// manifestChangedSince says why the manifest at src isn't the one read from
// it, by its ETag, "" when it is: another command stored one since, or it
// can't be told.
func manifestChangedSince(ctx context.Context, client *s3.Client, src manifest.ManifestSource) string {
	if src.ETag == "" {
		return "S3 gave no ETag for the manifest, so whether another command changed it since can't be told"
	}
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(src.Bucket), Key: aws.String(src.Key)})
	switch {
	case err != nil:
		return fmt.Sprintf("the manifest couldn't be checked again (%s)", termsafe.Line(err.Error()))
	case strings.Trim(aws.ToString(head.ETag), `"`) != strings.Trim(src.ETag, `"`):
		return "another command changed the manifest since this balance read it"
	}
	return ""
}
