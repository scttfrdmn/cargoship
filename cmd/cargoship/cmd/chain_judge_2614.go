package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainJudge judges the version chain a command rewrites or deletes data on
// the word of, as a read of the chain judges it, before the command plans
// anything (#2614): balance, and dataset prune and its compaction. Each makes
// the checks sync makes of the chain it builds on (guardedChainRead) that a
// read makes too, with sync's own pieces: the chain read as sync reads it
// (sourcedFetcher), a version read sealed that records no manifest
// encryption refused (refuseUnclaimedSeal), then the ManifestStorageGuard's
// CheckChain, with --trust-plaintext-manifest and --trust-manifest-key. It
// takes none of a writer's checks of the version it seals (WriterKeys): these
// commands store a version that is already there again, and a read of it
// judges it as it judges any other.
type chainJudge struct {
	s3     *s3.Client
	kms    *kms.Client // decrypts manifests and resolves aliases; nil = none
	bucket string
	prefix string
	// trust is --trust-plaintext-manifest: a refusal of a plaintext manifest
	// is a note.
	trust bool
	// trustKeys is --trust-manifest-key: a change to a key of them is a note.
	trustKeys []string
	// said is the notes printed, so each is printed once.
	said map[string]bool
}

// newChainJudge returns the chainJudge of the chains under prefix in bucket.
func newChainJudge(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string, trust bool,
	trustKeys []string) *chainJudge {
	return &chainJudge{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix, trust: trust,
		trustKeys: append([]string(nil), trustKeys...), said: map[string]bool{}}
}

// fetcher reads the chain of latest, the newest version, as sync reads the
// chain it builds on (sourcedFetcher): each version as a restore reads it,
// and one found at neither the current nor the legacy location under the
// rooted prefix a release before v0.44.0 stored it at (#2486). It records in
// srcs the manifest object each version is read from, for the guard.
func (j *chainJudge) fetcher(latest *manifest.Manifest, srcs map[string]manifest.ManifestSource) manifest.ChainFetcher {
	return syncManifestStore{s3: j.s3, kms: j.kms, bucket: j.bucket, prefix: j.prefix}.sourcedFetcher(latest, srcs)
}

// resolve returns the chain of latest, newest first: latest alone when it
// builds on nothing, else as fetch reads it, or, for a nil fetch, as fetcher
// does. srcs holds the manifest object latest was read from, and each
// version fetcher reads is added to it; a caller with its own fetch, such
// as prune's, from its listing, holds every version's there already. A
// version that can't be read is an error: the chain can't be judged
// without it, and a version with no data of its own is judged by the data
// of the versions below it.
func (j *chainJudge) resolve(ctx context.Context, latest *manifest.Manifest, srcs map[string]manifest.ManifestSource,
	fetch manifest.ChainFetcher) ([]*manifest.Manifest, error) {
	if latest.PreviousManifestID == "" {
		return []*manifest.Manifest{latest}, nil
	}
	if fetch == nil {
		fetch = j.fetcher(latest, srcs)
	}
	return manifest.ResolveChain(ctx, latest, fetch)
}

// judge judges chain, newest first, each version read from its object in
// srcs: a version read sealed that records no manifest encryption is refused
// first (refuseUnclaimedSeal, as sync refuses it), role naming the chain's
// newest version, then the guard's CheckChain, which reads no data. Each of
// the guard's notes is printed to warn once. It returns the guard, for its
// DataKey. A refusal wraps manifest.ErrManifestDowngrade.
func (j *chainJudge) judge(ctx context.Context, warn io.Writer, chain []*manifest.Manifest,
	srcs map[string]manifest.ManifestSource, role chainRole) (*manifest.ManifestStorageGuard, error) {
	if err := refuseUnclaimedSeal(chain, srcs, role); err != nil {
		return nil, err
	}
	g := manifest.NewManifestStorageGuard(j.s3, j.bucket, j.prefix, chain[0].UploadID).
		Chain(manifest.NewReadChain(j.prefix, chain, srcs)).Trust(j.trust).TrustKeys(j.trustKeys)
	if j.kms != nil {
		g.AliasResolver(j.kms)
	}
	if err := g.CheckChain(ctx); err != nil {
		return nil, err
	}
	for _, n := range g.Notes() {
		if !j.said[n] {
			j.said[n] = true
			_, _ = fmt.Fprintf(warn, "⚠️  %s\n", n)
		}
	}
	return g, nil
}
