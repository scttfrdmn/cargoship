package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// replacedTime is the time a read by date (`restore --as-of`) counts
// replaced, the version a fleet cycle's full version replaces, from, which
// the full version records as not_before when it is later than its own
// (#3053): as EffectiveTimes counts it over listed, every manifest the cycle
// listed, when it listed them, and none when they don't hold it, as a read
// reaches nothing past a version that isn't stored (the #3089 review, round
// 1); else as rec, the manifest cache entry of replaced, records it; else
// replaced's own time, a lower bound, which note says, for the heartbeat.
func replacedTime(replaced *manifest.Manifest, listed []*manifest.Manifest,
	rec manifestcache.Recorded) (at time.Time, note string) {
	at = replaced.NewestCreatedAt()
	later := func(t time.Time) time.Time {
		if t.After(at) {
			return t
		}
		return at
	}
	switch {
	case listed != nil:
		i := slices.IndexFunc(listed, func(l *manifest.Manifest) bool { return l.UploadID == replaced.UploadID })
		if i < 0 {
			return time.Time{}, "" // not stored: the full version counts from its own time
		}
		return later(manifest.EffectiveTimes(listed)(listed[i])), ""
	case !rec.EffectiveAt.IsZero():
		return later(rec.EffectiveAt), ""
	}
	recorded := "no time of upload " + replaced.UploadID
	if !at.IsZero() {
		recorded = "upload " + replaced.UploadID + "'s own time, " + at.UTC().Format(time.RFC3339) + ", a lower bound,"
	}
	return at, fmt.Sprintf("the full version records %s as the earliest time a read by date (--as-of) counts it "+
		"from: the manifest cache entry, written before v0.57.0, doesn't record the time of the versions upload %s "+
		"continues, which this writer can't read, and a read counts the full version from the latest of them while "+
		"they are stored (#3053)", recorded, replaced.UploadID)
}

// lineTimeWarning says that a full version in place of upload replaced
// records at, the time of the versions of replaced's line read, as the
// earliest time a read by date counts it from, a lower bound, because err
// stopped the read of the rest (#3053, manifest.LineTime), and, when S3 or
// KMS refused it (readDenied), which permissions record the exact time.
func lineTimeWarning(replaced string, at time.Time, err error) string {
	why := ""
	if readDenied(err) {
		why = ": S3 or KMS refused a read. " + grantForTime
	}
	return fmt.Sprintf("This full version records %s as the earliest time a read by date (--as-of) counts it from, "+
		"a lower bound: a read counts it from the latest time of upload %s and the versions it continues while they "+
		"are stored, and not all of them could be read (%v)%s (#3053)", at.UTC().Format(time.RFC3339), replaced, err,
		why)
}

// grantForTime is what a warning of a lower bound says when S3 or KMS
// refused a manifest read (the #3089 review, round 5): the read stops at a
// refusal, as every manifest read does, and doesn't take a plaintext
// manifest beside a refused one, which a writer may have planted.
const grantForTime = "Without s3:ListBucket, S3 refuses the read of a key that isn't there as it refuses one the " +
	"role may not read, and without kms:Decrypt on its key an encrypted manifest can't be read: grant " +
	"s3:GetObject and s3:ListBucket on the destination, and kms:Decrypt on the manifest's key, to record the exact " +
	"time"

// storedRead returns the chain fetcher of each version as the destination
// stores it, for the time a full version records (#3053): the store's usual
// read (rootedVersionSource), its encrypted manifest first, with the
// store's KMS client, then its plaintext one, at the current and the legacy
// location, then where a release before v0.44.0 stored it, whatever a local
// copy records of its encryption. It stops at the first refusal, as every
// manifest read does: a plaintext manifest beside a refused one may be
// planted, and its time moves what a read by date reads (the #3089 review,
// round 5).
func (s syncManifestStore) storedRead() manifest.ChainFetcher {
	return func(ctx context.Context, id string) (*manifest.Manifest, error) {
		m, _, err := s.rootedVersionSource(ctx, id)
		return m, err
	}
}

// storedLineTime is the time a read by date counts upload id from, which a
// full version of absPath in place of it records as not_before (#3053): read
// through store (storedRead), as id and the versions it continues are
// stored, which a prune may have stamped since local, --prev-manifest's
// copy of id, was taken (the #3089 review, round 1). It is zero when id
// isn't stored, as a read counts nothing from it then. When S3 or KMS
// refuses the read of id, as a write-only role's, or one without
// s3:ListBucket, which S3 refuses a key that isn't there, it is local's own
// time, a lower bound, which it says on w, with the permissions that record
// the exact time: v0.56.0 stored that full version, recording none (rounds
// 3 and 5). So it is when S3 refuses the read where a release before
// v0.44.0 stored id, which unwraps to the not-found of the current location
// (round 4). When a version further along the line can't be read, it is
// the time of those read, a lower bound, which it says on w
// (lineTimeWarning). Any other failure to read id itself, as a manifest
// that doesn't parse, or a plaintext one stored where local records an
// encrypted one (a downgrade, #1039), is the upload's refusal.
func storedLineTime(ctx context.Context, w io.Writer, store manifest.ChainFetcher, local *manifest.Manifest,
	absPath string) (time.Time, error) {
	id := local.UploadID
	stored, err := store(ctx, id)
	switch {
	case err != nil && readDenied(err):
		at := local.NewestCreatedAt()
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", termsafe.LineFor(w, fmt.Sprintf("This full version records %s, upload %s's "+
			"own time as --prev-manifest records it, as the earliest time a read by date (--as-of) counts it from, a "+
			"lower bound: S3 or KMS refused the read of its stored manifest (%v), so neither a time a prune stored on "+
			"it since nor the versions it continues can be read, and a read counts it from the latest of those while "+
			"they are stored. %s (#3053)", at.UTC().Format(time.RFC3339), id, err, grantForTime)))
		return at, nil
	case err != nil && manifest.IsNotFound(err):
		return time.Time{}, nil
	case err == nil && sealedManifest(local) && !sealedManifest(stored):
		err = fmt.Errorf("%w: --prev-manifest records that upload %s's manifest is encrypted, and the one stored "+
			"for it is plaintext", manifest.ErrManifestDowngrade, id)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("refusing to upload a full version of %s in place of upload %s: the time a "+
			"read counts that version from, which the full version records (#3053), can't be read: read its "+
			"stored manifest: %w", absPath, id, err)
	}
	at, err := manifest.LineTime(ctx, stored, store)
	if err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", termsafe.LineFor(w, lineTimeWarning(id, at, err)))
	}
	return at, nil
}

// sealedManifest reports whether m records that its manifest is encrypted
// (--encrypt-manifest), as a sealed manifest records it within.
func sealedManifest(m *manifest.Manifest) bool {
	return m.Encryption != nil && m.Encryption.ManifestEncrypted
}

// readDenied reports whether err is S3 or KMS denying a manifest read: S3
// refusing the GET (manifest.IsAccessDenied), as a write-only role's, or
// the read at a key a release before v0.44.0 wrote
// (*manifest.RootedReadRefusedError, which is also a not-found, and so is
// asked first), or KMS the Decrypt of an encrypted manifest's data key
// (manifest.ErrEncryptedManifest).
func readDenied(err error) bool {
	var rr *manifest.RootedReadRefusedError
	return manifest.IsAccessDenied(err) || errors.As(err, &rr) || errors.Is(err, manifest.ErrEncryptedManifest)
}
