package cmd

import (
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// misreadChainError is a sync or an incremental upload refusing to write a
// version on a chain whose readers would read objects of it at other keys
// than the versions that record them do (manifest.BuiltOnMisreads, #2151).
type misreadChainError struct {
	bucket, prefix string
	misreads       []manifest.BuiltOnMisread
	// full is the way to a full version, which reads only its own objects.
	full string
}

// maxNamedMisreads is how many objects a misreadChainError names.
const maxNamedMisreads = 3

func (e *misreadChainError) Error() string {
	named := make([]string, 0, min(len(e.misreads), maxNamedMisreads))
	for _, m := range e.misreads[:min(len(e.misreads), maxNamedMisreads)] {
		what := "a chunk"
		if m.Path != "" {
			what = fmt.Sprintf("%q", m.Path)
		}
		named = append(named, fmt.Sprintf("%s of upload %s, stored at s3://%s/%s, would be read at s3://%s/%s",
			what, m.UploadID, e.bucket, m.Key, e.bucket, m.ReadAt))
	}
	more := ""
	if n := len(e.misreads) - len(named); n > 0 {
		more = fmt.Sprintf(", and %d more", n)
	}
	return fmt.Sprintf("a version written under s3://%s/%s on this chain would read %d of the objects its versions store "+
		"at other keys than they do, so it wouldn't restore them: %s%s. No new version was written (#2151). This is a bug in "+
		"this build; report it, and %s", e.bucket, e.prefix, len(e.misreads), strings.Join(named, "; "), more, e.full)
}

// refuseMisreadChain returns a *misreadChainError when a version written
// under prefix on chain, the chain it builds on, newest first, would read
// objects of it where the versions that record them don't
// (manifest.BuiltOnMisreads, #2151), and nil otherwise. A version copied or
// moved to prefix from where it was written reads its objects there, and so
// must the merged view of a version built on it: one that didn't recorded
// the files it doesn't change as stored, at keys nothing was written to, and
// its restore and verify failed. full is the way to a full version instead.
func refuseMisreadChain(bucket, prefix string, chain []*manifest.Manifest, full string) error {
	misreads := manifest.BuiltOnMisreads(chain, bucket, prefix)
	if len(misreads) == 0 {
		return nil
	}
	return &misreadChainError{bucket: bucket, prefix: prefix, misreads: misreads, full: full}
}
