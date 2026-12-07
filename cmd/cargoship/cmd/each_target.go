package cmd

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// uploadTarget is an upload a command was given, by its URL or by flags.
type uploadTarget struct {
	// url is the argument that named the upload; empty when the flags did.
	url                      string
	bucket, prefix, uploadID string
}

// resolveUploadTargets resolves each URL in args by resolveUploadTarget, for
// a command that checks every upload it is given (#1646): verify A B used to
// check A alone. The flags apply to each URL, and one that disagrees with a
// URL is a usage error. With no URL, the flags name the one upload. Every URL
// is resolved before any is returned, so a usage error comes before any work.
func resolveUploadTargets(args []string, bucket, prefix, uploadID string) ([]uploadTarget, error) {
	if len(args) == 0 {
		if err := resolveUploadTarget(nil, &bucket, &prefix, &uploadID); err != nil {
			return nil, err
		}
		return []uploadTarget{{bucket: bucket, prefix: prefix, uploadID: uploadID}}, nil
	}
	targets := make([]uploadTarget, 0, len(args))
	for _, a := range args {
		b, p, u := bucket, prefix, uploadID
		if err := resolveUploadTarget([]string{a}, &b, &p, &u); err != nil {
			return nil, targetError(len(args), a, err)
		}
		targets = append(targets, uploadTarget{url: a, bucket: b, prefix: p, uploadID: u})
	}
	return targets, nil
}

// uploadTargetNames returns each target's name for eachTarget: its URL. Only
// a target named by flags has none, and it is the only one.
func uploadTargetNames(targets []uploadTarget) []string {
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.url
	}
	return names
}

// bucketTarget is a bucket, and a prefix in it, a command was given.
type bucketTarget struct {
	// url is the argument that named it; empty when the flags did.
	url            string
	bucket, prefix string
}

// resolveBucketTargets resolves each s3://bucket/prefix URL in args, for
// access-check, which checks each (#1646). --bucket and --prefix apply to
// each URL: a --prefix gives a URL with none its prefix, and a flag that
// disagrees with what a URL names is a usage error. It used to replace the
// URL's, so the bucket the URL named went unchecked. With no URL, the flags
// name the one bucket. Every URL is resolved before any is returned.
func resolveBucketTargets(args []string, bucket, prefix string) ([]bucketTarget, error) {
	if len(args) == 0 {
		if bucket == "" {
			return nil, fmt.Errorf("%w: bucket is required (provide an s3:// URL or --bucket)", ErrUsage) // #1463
		}
		return []bucketTarget{{bucket: bucket, prefix: prefix}}, nil
	}
	targets := make([]bucketTarget, 0, len(args))
	for _, a := range args {
		b, p, err := s3pkg.ParseS3URL(a)
		switch {
		case err != nil:
			err = fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1463
		case b == "":
			err = fmt.Errorf("%w: %s names no bucket", ErrUsage, a)
		case bucket != "" && bucket != b:
			err = fmt.Errorf("%w: --bucket %q disagrees with %s, which names %q; drop the flag, or name the bucket by flags alone",
				ErrUsage, bucket, a, b)
		case prefix != "" && p != "" && strings.Trim(prefix, "/") != strings.Trim(p, "/"):
			err = fmt.Errorf("%w: --prefix %q disagrees with %s, which names %q; drop the flag, or name the prefix by flags alone",
				ErrUsage, prefix, a, p)
		}
		if err != nil {
			return nil, targetError(len(args), a, err)
		}
		if p == "" {
			p = prefix
		}
		targets = append(targets, bucketTarget{url: a, bucket: b, prefix: p})
	}
	return targets, nil
}

// targetError names the URL a usage error is about when a command was given
// several and the error doesn't name it already.
func targetError(n int, url string, err error) error {
	if n == 1 || strings.Contains(err.Error(), url) {
		return err
	}
	return fmt.Errorf("%s: %w", url, err)
}

// eachTarget runs check for each target, names naming them, all of them
// whatever any one returns (#1646). With one target it returns check's error
// as it is, for main to log. With several, it logs through logger each error
// check didn't report itself, with the target's name, then which targets
// failed ("2 of 3 <failed>"), and returns a silent error that keeps each
// one's exit code. The errors are logged as main logs one target's (#1774
// review: they were "Error: ..." lines of their own format).
func eachTarget(logger *slog.Logger, names []string, failed string, check func(i int) error) error {
	if len(names) == 1 {
		return check(0)
	}
	errs := []error{ErrSilent}
	var which []string
	for i, name := range names {
		err := check(i)
		if err == nil {
			continue
		}
		if !IsSilent(err) {
			logger.Error("check failed", "target", name, "error", err)
		}
		errs = append(errs, err)
		which = append(which, name)
	}
	if len(which) == 0 {
		return nil
	}
	logger.Error(fmt.Sprintf("%d of %d %s", len(which), len(names), failed), "targets", strings.Join(which, ", "))
	return errors.Join(errs...)
}

// onceEach returns targets without any whose key is an earlier one's (#1774
// review: verify A A verified A twice), and warns once, through logger, of
// the ones given more than once, by name.
func onceEach[T any](logger *slog.Logger, targets []T, key, name func(T) string) []T {
	seen := make(map[string]bool, len(targets))
	kept := targets[:0:0]
	var repeated []string
	for _, t := range targets {
		k := key(t)
		if seen[k] {
			if !slices.Contains(repeated, name(t)) {
				repeated = append(repeated, name(t))
			}
			continue
		}
		seen[k] = true
		kept = append(kept, t)
	}
	if len(repeated) > 0 {
		logger.Warn("given more than once, checked once", "targets", strings.Join(repeated, ", "))
	}
	return kept
}

// uploadKey is the upload an uploadTarget names, for onceEach.
func uploadKey(t uploadTarget) string {
	return t.bucket + "\x00" + strings.Trim(t.prefix, "/") + "\x00" + t.uploadID
}

// bucketKey is the bucket and prefix a bucketTarget names, for onceEach.
func bucketKey(t bucketTarget) string { return t.bucket + "\x00" + strings.Trim(t.prefix, "/") }
