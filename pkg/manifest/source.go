package manifest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// ManifestSource is the manifest object a read used, and its form (#1039).
type ManifestSource struct {
	// Bucket and Key locate the object that was read.
	Bucket, Key string
	// Encrypted is true for the KMS-encrypted form. Its AEAD authenticates it
	// as sealed for its upload (CSH-SEC-004) by someone who could use KeyID,
	// and that is all: anyone who may write to the bucket and use some KMS key
	// the reader may decrypt with can seal one, so a read judges KeyID against
	// the dataset's key (ManifestStorageGuard, #2300). Nothing authenticates a
	// plaintext manifest.
	Encrypted bool
	// KeyID is, for an encrypted manifest that was read, the KMS key that
	// unwrapped its data key, as KMS reported it: a key ARN
	// (encryption.DecryptManifestWithKey, #2300). The key the envelope names,
	// which its writer chose, is used only when KMS reported none and it names
	// one key, which KMS then checked. "" for a plaintext manifest, for one
	// found without being read (LocateManifest), and for one read when neither
	// says which key it was, which a read refuses.
	KeyID string
	// RelocatedFrom is the upload ID the manifest records when it was read as
	// another upload with DownloadOptions.AllowRelocated, and re-rooted there
	// (#1426); "" when it records the upload it was read as.
	RelocatedFrom string
	// ETag is the ETag S3 gave the object read. It is set only by a read with
	// DownloadOptions.ETag, for a caller that rewrites the manifest on
	// condition that it is unchanged since (IfUnchanged, #1791).
	ETag string
	// Rooted is true for a manifest read under "/p/uploads/", where a release
	// before v0.44.0 stored an upload to s3://b//p (#2132), with
	// DownloadOptions.RootedLocation.
	Rooted bool
	// Stored is when S3 stored the object read, as the response to the read
	// dated it (LastModified); zero when the read didn't record it. The guard
	// dates a version's data by it (#2397).
	Stored time.Time
}

// Form describes the manifest's form. An encrypted one is authenticated as
// sealed under KeyID, the key that unwrapped its data key, as KMS reported it
// (#2300): whether that key is the dataset's is the guard's to judge.
func (s ManifestSource) Form() string {
	switch {
	case s.Encrypted && s.KeyID != "":
		return "encrypted (KMS envelope, authenticated as sealed under " + s.KeyID + ")"
	case s.Encrypted:
		return "encrypted (KMS envelope, authenticated)"
	}
	return "plaintext (not authenticated)"
}

// String describes the form and the object read, for verify and info.
func (s ManifestSource) String() string {
	return fmt.Sprintf("%s, s3://%s/%s", s.Form(), s.Bucket, s.Key)
}

// ErrManifestDowngrade marks a plaintext manifest refused because it records
// manifest encryption (#1039).
var ErrManifestDowngrade = errors.New("refusing a possible downgrade to a plaintext manifest")

// ErrEncryptedManifest marks the failure to read an upload's encrypted
// manifest object (--encrypt-manifest) for want of kms:Decrypt on its key:
// S3 denied its GET, as it does an SSE-KMS object, or KMS denied the Decrypt
// of its data key (#1937). Its dataset, version and parent are recorded only
// inside it, so a caller that can't open it can't tell which dataset it
// belongs to. Any other failure to read one isn't marked (#1937 review).
var ErrEncryptedManifest = errors.New("encrypted manifest")

// encryptedManifestError is a failure to read an encrypted manifest object:
// errors.Is reports it as ErrEncryptedManifest, and its text is err's.
type encryptedManifestError struct{ err error }

func (e encryptedManifestError) Error() string { return e.err.Error() }
func (e encryptedManifestError) Unwrap() error { return e.err }

// Is reports target as ErrEncryptedManifest.
func (e encryptedManifestError) Is(target error) bool { return target == ErrEncryptedManifest }

// manifestEncryptionClaim returns what in m says its manifest was encrypted,
// or "" when nothing does. Data encryption alone (--kms-key-id without
// --encrypt-manifest) is not a claim: that upload's manifest is plaintext.
func manifestEncryptionClaim(m *Manifest) string {
	e := m.Encryption
	switch {
	case e == nil:
		return ""
	case e.ManifestEncrypted:
		return "manifest_encrypted: true"
	case e.ManifestKMSKeyID != "":
		return "a manifest_kms_key_id"
	case e.EncryptedDEK != "":
		return "an encrypted_dek"
	case e.Algorithm != "":
		return "a manifest encryption algorithm"
	}
	return ""
}

// ErrUploadIDMismatch marks a manifest refused because it records an upload ID
// other than the one it was read as (#1426).
var ErrUploadIDMismatch = errors.New("the manifest records a different upload ID")

// UploadIDMismatchError is ErrUploadIDMismatch with the two IDs.
//
// #1426: an upload copied to a new ID under the same prefix (uploads/A/ to
// uploads/B/) keeps a manifest that records A, and every key it names is under
// uploads/A/. Read as B, it resolved to A's objects: verify --deep B passed
// after B's own data was deleted, and delete B removed A's chunks.
type UploadIDMismatchError struct {
	// Requested is the upload the manifest was read as: the ID in its key.
	Requested string
	// Recorded is the upload ID the manifest records.
	Recorded string
	// Location is the manifest object read, "s3://bucket/key", when known.
	Location string
}

func (e *UploadIDMismatchError) Error() string {
	where := "its manifest"
	if e.Location != "" {
		where += " (" + e.Location + ")"
	}
	return fmt.Sprintf("refusing to read upload %s: %s records upload ID %s, so it is a copy or a move of upload %s "+
		"and the objects it names are that upload's, not this one's", e.Requested, where, e.Recorded, e.Recorded)
}

// Unwrap returns ErrUploadIDMismatch.
func (e *UploadIDMismatchError) Unwrap() error { return ErrUploadIDMismatch }

// checkUploadID returns an *UploadIDMismatchError when m, read as upload
// requested from location, records another upload ID.
func checkUploadID(m *Manifest, requested, location string) error {
	if m.UploadID == requested {
		return nil
	}
	return &UploadIDMismatchError{Requested: requested, Recorded: m.UploadID, Location: location}
}

// RootedReadRefusedError is a read with DownloadOptions.RootedLocation that
// found no manifest of upload UploadID at the current or the legacy location
// under Prefix in Bucket, NotFound, and that S3 then refused under Roots(),
// where a release before v0.44.0 stored an upload to s3://b//p (#2486), or
// its sync one to s3://b//p/ (#2545). It is that not-found (Unwrap), as S3
// refuses the GET of a key outside the caller's policy and of a missing key
// without s3:ListBucket alike, so nothing says the manifest is there: Err is
// the first refusal. #2529 review, M1: a refusal of the chain read names the
// ways out from its fields.
type RootedReadRefusedError struct {
	// NotFound is the not-found of the current and the legacy location.
	NotFound error
	// Bucket and Prefix are where the manifest was read, and UploadID the
	// upload it was read as.
	Bucket, Prefix, UploadID string
	// Bases are the uploads prefixes S3 refused the read under, of
	// RootedUploadsPrefixes(Prefix), in the order they were read; nil is
	// "/p/uploads/" alone.
	Bases []string
	// Err is S3's refusal of the read under Root().
	Err error
}

// bases returns e.Bases, or "/p/uploads/" when it is nil.
func (e *RootedReadRefusedError) bases() []string {
	if len(e.Bases) == 0 {
		return []string{rootedUploadsPrefix(e.Prefix)}
	}
	return e.Bases
}

// Root is the first root S3 refused the read under: "/p/uploads/<id>/", or
// "/p//uploads/<id>/" (#2545).
func (e *RootedReadRefusedError) Root() string {
	return e.Roots()[0]
}

// Roots are the roots S3 refused the read under, "/p/uploads/<id>/" or
// "/p//uploads/<id>/" or both, in the order they were read.
func (e *RootedReadRefusedError) Roots() []string {
	var roots []string
	for _, base := range e.bases() {
		roots = append(roots, base+e.UploadID+"/")
	}
	return roots
}

func (e *RootedReadRefusedError) Error() string {
	bases := e.bases()
	if len(bases) == 1 {
		return fmt.Sprintf("%v (and S3 refused the read of s3://%s/%s, where it may be, as %s there: %v)", e.NotFound,
			e.Bucket, e.Root(), RootedStoredBy(e.Bucket, bases[0]), e.Err)
	}
	roots := e.Roots()
	return fmt.Sprintf("%v (and S3 refused the reads of s3://%s/%s and s3://%s/%s, where it may be, as %s at the "+
		"first, and %s at the second: %v)", e.NotFound, e.Bucket, roots[0], e.Bucket, roots[1],
		RootedStoredBy(e.Bucket, bases[0]), RootedStoredBy(e.Bucket, bases[1]), e.Err)
}

// Unwrap returns NotFound: the read is a not-found, as it was before the
// rooted location was looked at.
func (e *RootedReadRefusedError) Unwrap() error { return e.NotFound }

// RootedStoredBy says which release stored the uploads of base, one of
// RootedUploadsPrefixes, in bucket: "a release before v0.44.0 stored an
// upload to s3://b//p" for "/p/uploads/", and "a sync before v0.44.0 stored
// one to s3://b//p/" for "/p//uploads/" (#2545).
func RootedStoredBy(bucket, base string) string {
	recorded := RootedPrefixStoredUnder(base)
	if strings.HasSuffix(recorded, "/") {
		return fmt.Sprintf("a sync before v0.44.0 stored one to s3://%s/%s", bucket, recorded)
	}
	return fmt.Sprintf("a release before v0.44.0 stored an upload to s3://%s/%s", bucket, recorded)
}

// DownloadOptions are the choices a manifest read takes (#1426).
type DownloadOptions struct {
	// AllowRelocated reads a manifest that records another upload ID than the
	// one it is read as: a copy or a move. Its keys under the recorded upload
	// (uploads/<recorded>/) are re-rooted at the requested one, so it names its
	// own objects, never the original's (see RelocateUploadID). Without it such
	// a manifest is refused with an *UploadIDMismatchError.
	AllowRelocated bool
	// ETag records the ETag of the object read in ManifestSource.ETag, so a
	// rewrite of the manifest can be stored only if it is unchanged since this
	// read (IfUnchanged, #1791).
	ETag bool
	// RootedLocation also looks for the manifest under "/p/uploads/<id>/",
	// where a release before v0.44.0 stored an upload to s3://b//p (#2132):
	// it kept the slash after the bucket, so it recorded the prefix "/p".
	// Then under "/p//uploads/<id>/", where its sync stored one to
	// s3://b//p/, which kept the trailing slash too and recorded "/p/"
	// (#2545). Those are looked at last, when there is no manifest at the
	// current or the legacy location, and ManifestSource.Rooted says the
	// manifest was read there. A refusal there is reported as that not-found,
	// a *RootedReadRefusedError. It is for the commands that read an upload
	// by its URL and write nothing of it, and for the chain reads of the
	// commands that build versions (#2486). Only a manifest that records "/p"
	// is read under the first, and "/p/" under the second, as that release
	// stored them (#2529 review, I1): the judgment of a version held rooted
	// (HeldRootedAt) looks at the prefix the manifest records, not where it
	// was read, so one that records another prefix, moved or written there by
	// hand, would be built on, and is refused. A version read there is then held rooted, and the build
	// commands build none on it (#2141). No lister looks there.
	RootedLocation bool
	// PastRefusals reads past S3's refusal of one of the manifest's keys to
	// the next, as it reads past a key that doesn't exist: S3 refuses a role
	// without s3:ListBucket the read of a key that doesn't exist, so such a
	// refusal tells nothing of whether a manifest is there (#3053, the #3089
	// review, round 4). A read that finds no manifest anywhere, and was
	// refused somewhere, returns the first refusal, not the not-found. A
	// plaintext manifest read past the refusal of an encrypted name is
	// refused, as one read past its not-found is, when it records manifest
	// encryption (ErrManifestDowngrade). It is for a caller that reads a
	// version for what it records, and has a version of its own to check it
	// against.
	PastRefusals bool
}

// RelocateUploadID makes m, a manifest that records another upload ID, describe
// upload requested, the one it is stored as (#1426). Every object key it names
// under the recorded upload, "uploads/<recorded>/…" below its prefix, is
// re-rooted at "uploads/<requested>/…", and its UploadID becomes requested. A
// key outside the recorded upload (an ancestor's chunk, a legacy direct
// upload's object at the prefix) is left as it is: the copy shares it with the
// original, which delete's guard sees. Keys are written in their resolved,
// prefix-scoped form, which every reader resolves to the same object.
func RelocateUploadID(m *Manifest, requested string) {
	from := m.UploadID
	if from == requested {
		return
	}
	reroot := func(key string) string { return rerootUploadKey(m.Prefix, m.Bucket, key, from, requested) }
	for i := range m.Chunks {
		m.Chunks[i].S3Key = reroot(m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		m.Files[i].S3Key = reroot(m.Files[i].S3Key)
		m.Files[i].OriginalS3Key = reroot(m.Files[i].OriginalS3Key)
		m.Files[i].RebalancedFrom = reroot(m.Files[i].RebalancedFrom) // #1940
	}
	for i := range m.Shards {
		m.Shards[i].Prefix = reroot(m.Shards[i].Prefix)
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = reroot(m.Shards[i].ChunkKeys[j])
		}
	}
	m.UploadID = requested
}

// rerootUploadKey returns key, a key m names, moved from upload from to upload
// to when it is under "uploads/<from>/" below prefix; otherwise key unchanged.
func rerootUploadKey(prefix, bucket, key, from, to string) string {
	if key == "" || from == "" {
		return key
	}
	resolved := ResolveObjectKey(prefix, bucket, key)
	rel := resolved
	if p := NormalizePrefix(prefix); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(resolved, p+"/"); !ok {
			return key
		}
	}
	rest, ok := strings.CutPrefix(rel, "uploads/"+from+"/")
	if !ok {
		return key
	}
	return UploadKey(prefix, to, rest)
}

// ObjectEncryption is the server-side encryption S3 reports for an object
// (#1560).
type ObjectEncryption struct {
	// Algorithm is x-amz-server-side-encryption: AES256, aws:kms or
	// aws:kms:dsse.
	Algorithm string
	// KMSKeyID is the KMS key of an SSE-KMS object, "" for the AWS managed
	// key.
	KMSKeyID string
}

// KMS reports whether the object is stored under a KMS key.
func (e ObjectEncryption) KMS() bool {
	return strings.HasPrefix(e.Algorithm, string(types.ServerSideEncryptionAwsKms))
}

// String describes how the object is stored.
func (e ObjectEncryption) String() string {
	switch {
	case e.KMS() && e.KMSKeyID != "":
		return "with SSE-KMS under " + e.KMSKeyID
	case e.KMS():
		return "with SSE-KMS under the AWS managed key"
	case e.Algorithm == "":
		return "with no server-side encryption reported"
	case e.Algorithm == string(types.ServerSideEncryptionAes256):
		return "with SSE-S3 (AES256), not under a KMS key"
	}
	return "with " + e.Algorithm + ", not under a KMS key"
}

// kmsManifestsSince is when CargoShip began storing every manifest of an
// upload whose data is under a KMS key (--kms-key-id) under that key too: the
// release of v0.44.0 (#1016). Until then a plaintext manifest was stored under
// the bucket's default encryption.
var kmsManifestsSince = time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)

// plaintextOverEncryptedSince is when every CargoShip writer that builds a
// version on another began refusing to store a plaintext manifest over an
// encrypted one: the release of v0.52.0, when upload --incremental and resume
// joined sync (v0.46.0, #990) in refusing it (#1652). Until then an
// incremental upload without --encrypt-manifest stored one, under its own
// data key, which after a key change isn't the encrypted version's (#2232).
var plaintextOverEncryptedSince = time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)

// S3ObjectReader reads objects and their metadata. *s3.Client is one.
type S3ObjectReader interface {
	S3Downloader
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// UnauthenticatedManifestError is ErrManifestDowngrade for a plaintext
// manifest stored without its upload's data KMS key (#1560).
//
// Nothing authenticates a plaintext manifest, and #1039 refuses only one that
// says it was encrypted. One that claims no encryption at all passed verify
// --deep and restore with files left out. But an upload whose data is under a
// KMS key has its manifests stored under that key too, since v0.44.0, and
// storing an object under the key takes the right to use it. So a plaintext
// manifest stored without the key beside data stored under it wasn't written
// by CargoShip: it may have replaced an encrypted manifest (--encrypt-manifest),
// written by someone who can write to the bucket but not use the key.
type UnauthenticatedManifestError struct {
	// UploadID is the version whose manifest is refused.
	UploadID string
	// Location is the manifest object, "s3://bucket/key"; "" when none was found.
	Location string
	// Manifest is how the manifest object is stored.
	Manifest ObjectEncryption
	// Data is how a data object the manifest names is stored, and DataKey is
	// that object's key.
	Data    ObjectEncryption
	DataKey string
	// DataUploadID is the version whose root holds DataKey, when that isn't
	// UploadID: data the manifest reads through its chain, or names under
	// another version's root (#1615).
	DataUploadID string
	// Err is why the manifest object's storage couldn't be read, when it
	// couldn't; or, with no DataKey, why how the data it reads is stored
	// couldn't be (#1615).
	Err error
	// Claimed is set when Data is the key the manifest records its data
	// under, not how a data object is stored: a writer that may not read its
	// data judges its manifests by that (CheckChain, #1629).
	Claimed bool
	// Over is the version UploadID builds on, whose manifest is encrypted,
	// when there is one (#2232): the manifest is judged against the data of
	// that version and below it, not against its own.
	Over string
	// Unseen is, when the manifest is judged by another version's data
	// (DataUploadID) because none of its own was seen, why it wasn't (#2570):
	// its objects are missing, or S3 refused their HEADs, as it does a missing
	// object's to a caller without s3:ListBucket. Its own data may be under
	// the key its manifest is stored under, as after a change of key between
	// two syncs, so the refusal says to check that before trusting it.
	Unseen error
	// storeAgain is, with Unseen, the way out when those objects are
	// missing: store them again, under the key its manifest records, or
	// write a full version (#2591 review, n2).
	storeAgain string
	// trusted says the refusal was trusted on request, for the note that
	// says so (#2591 review, n3).
	trusted bool
}

// copiedOutsideKMS is the other way a Claimed refusal's manifest gets stored
// outside the key it records (#2404 review 2): a copy of the dataset that
// didn't keep its objects under the key.
const copiedOutsideKMS = "A copy of a dataset under a KMS key that didn't keep its objects under the key (aws s3 sync or " +
	"cp to a bucket whose default encryption is SSE-S3, S3 Batch Operations, DataSync), or its objects stored again " +
	"in place that way, stores its manifests like this too: if that is how it got here, store its objects again under " +
	"the key it records (--sse aws:kms --sse-kms-key-id KEY)"

// overEncrypted is why a plaintext version over an encrypted one is judged
// against the encrypted one's data (#2232).
const overEncrypted = "No CargoShip writer has stored a plaintext version over an encrypted one since v0.52.0, and " +
	"data or a manifest of its own stored under another KMS key shows only that its writer could use that key: anyone " +
	"who may write to the bucket may use the AWS managed aws/s3 key. So this one may have replaced an encrypted manifest " +
	"(--encrypt-manifest), written by someone who can't use the dataset's key: it is not trusted"

func (e *UnauthenticatedManifestError) Error() string {
	if e.Claimed && e.Over != "" {
		return fmt.Sprintf("%s, and builds on upload %s, whose manifest is encrypted. %s", e.claimed(), e.Over, overEncrypted)
	}
	if e.Claimed {
		return fmt.Sprintf("%s. CargoShip has stored such a manifest under its data key since v0.44.0, and nothing "+
			"authenticates a plaintext manifest, so this one may have replaced an encrypted manifest (--encrypt-manifest), "+
			"written by someone who can't use the key: it is not trusted. %s", e.claimed(), copiedOutsideKMS)
	}
	if e.DataKey == "" && e.Err != nil {
		where := ""
		if e.Location != "" {
			where = " " + e.Location
		}
		return fmt.Sprintf("upload %s's plaintext manifest%s couldn't be checked against how the data it reads is stored: %v. "+
			"Nothing else authenticates a plaintext manifest, so it is not trusted", e.UploadID, where, e.Err)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s, and how its plaintext manifest is stored couldn't be checked: %v. Nothing else authenticates "+
			"a plaintext manifest, so it is not trusted", e.data(), e.Err)
	}
	if e.Over != "" {
		return fmt.Sprintf("%s, and builds on upload %s, whose manifest is encrypted. %s", e.stored(), e.Over, overEncrypted)
	}
	return fmt.Sprintf("%s. CargoShip has stored such an upload's manifests under its data key since v0.44.0, and "+
		"nothing authenticates a plaintext manifest, so this one may have replaced an encrypted manifest "+
		"(--encrypt-manifest), written by someone who can't use the key: it is not trusted%s", e.stored(), e.unseenWay())
}

// unseenWay is, for a refusal of a manifest judged by another version's data
// because none of its own was seen (Unseen, #2570), what to check before
// trusting it; "" for any other.
func (e *UnauthenticatedManifestError) unseenWay() string {
	if e.Unseen == nil {
		return ""
	}
	check := fmt.Sprintf("check that upload %[1]s's data objects are there, and that this reader may read them "+
		"(s3:GetObject on them, and s3:ListBucket, without which S3 answers 403 for a missing object)", e.UploadID)
	way := fmt.Sprintf(": %s, before you trust the manifest (--trust-plaintext-manifest)", check)
	if e.trusted {
		// #2591 review, n3: it is, on request.
		way = ". You trusted the manifest on request: " + check
	}
	missing := ""
	if e.storeAgain != "" {
		// n2: and when they really are missing.
		missing = ". If they are missing, " + e.storeAgain + ", and if no one you know deleted them, treat the " +
			"dataset as tampered with"
	}
	return fmt.Sprintf(". If upload %s's own data is stored under the key its manifest is, as after a change of key "+
		"between two syncs, this check didn't see it%s%s", e.UploadID, way, missing)
}

// data says how the data object the manifest is judged against is stored.
func (e *UnauthenticatedManifestError) data() string {
	if e.DataUploadID != "" && e.DataUploadID != e.UploadID {
		seen := ""
		if e.Unseen != nil {
			// #2570: why it is judged by another version's data. #2591
			// review, n1: under a KMS key, as one may have been seen outside
			// KMS before a HEAD S3 refused ended the search.
			seen = fmt.Sprintf("none of upload %s's own data under a KMS key was seen (%v), so it is judged by the "+
				"data its chain reads: ", e.UploadID, e.Unseen)
		}
		return fmt.Sprintf("%supload %s's manifest reads data stored %s (object %s, of upload %s)",
			seen, e.UploadID, e.Data, e.DataKey, e.DataUploadID)
	}
	return fmt.Sprintf("upload %s's data is stored %s (object %s)", e.UploadID, e.Data, e.DataKey)
}

// stored says how the data object and the manifest are stored.
func (e *UnauthenticatedManifestError) stored() string {
	return fmt.Sprintf("%s, but its plaintext manifest %s is stored %s", e.data(), e.Location, e.Manifest)
}

// claimed says, for a Claimed refusal, what the manifest records and how it
// is stored: the key of the data it reads, as its own manifest or, for one
// that records none, the version's whose data it reads records it (#1634
// review).
func (e *UnauthenticatedManifestError) claimed() string {
	if e.DataUploadID != "" && e.DataUploadID != e.UploadID {
		return fmt.Sprintf("upload %s's plaintext manifest %s reads data that upload %s's manifest records stored %s, "+
			"but is stored %s", e.UploadID, e.Location, e.DataUploadID, e.Data, e.Manifest)
	}
	return fmt.Sprintf("upload %s's plaintext manifest %s records its data stored %s, but is stored %s",
		e.UploadID, e.Location, e.Data, e.Manifest)
}

// Unwrap returns ErrManifestDowngrade.
func (e *UnauthenticatedManifestError) Unwrap() error { return ErrManifestDowngrade }

// ErrManifestKeyNotTrusted marks an encrypted manifest refused because the
// KMS key its envelope is sealed under isn't shown to be its dataset's
// (#2300), or an encrypted partial manifest refused because that key isn't
// its upload's (#2364). Every such refusal is also ErrManifestDowngrade, as
// every refusal of a manifest that isn't trusted is.
var ErrManifestKeyNotTrusted = errors.New("the encrypted manifest is sealed under a KMS key that isn't its dataset's")

// ManifestKeyError is ErrManifestKeyNotTrusted with what it judged (#2300).
//
// An encrypted manifest's envelope authenticates it as sealed for its upload
// by someone who could use the key that unwrapped its data key (KeyID), and
// that is all. A reader may decrypt with more keys than its datasets use, and
// anyone who may write to the bucket and seal a manifest under one of them
// could replace a version's manifest, say with one that tombstones files:
// verify --deep passed it, and restore left those files out. So the key is
// judged against the dataset's: the key of the version it builds on, and the
// key the data it names is stored under. One whose key the read didn't learn
// (ManifestSource.KeyID is "") is refused too: nothing shows it is the
// dataset's.
type ManifestKeyError struct {
	// UploadID is the version refused, Location its manifest object, and Key
	// the KMS key its envelope is sealed under; "" when KMS didn't report it
	// and the envelope names no one key, for which alone it is refused.
	UploadID, Location, Key string
	// Want is the key it was judged against: the key of Parent, the version
	// it builds on, when Parent is set; otherwise the key data object DataKey,
	// which it names, is stored under ("" for the AWS managed key). It is ""
	// when Data is set.
	Want string
	// Parent is the version it builds on, when Want is that version's key.
	// Below is the version whose key Want is, when that is a version below
	// Parent; Sealed says whether Want is that version's envelope's key (its
	// manifest is encrypted) or the key of its data object DataKey.
	// Unchained says Below isn't a version of the chain: the version names
	// DataKey under Below's root, as a version prune compacted names its
	// pruned ancestors' objects (#2495; #2589 review, n4).
	Parent, Below string
	Sealed        bool
	Unchained     bool
	DataKey       string
	// DataUploadID is the version whose root holds DataKey, when that isn't
	// UploadID and Want is the key of data it names.
	DataUploadID string
	// Data is how DataKey is stored when it isn't under a KMS key (#2300
	// review): no CargoShip writer since v0.51.0 stores an encrypted
	// version's data that way (#946, #1527), and anyone who may write to the
	// bucket can. nil when DataKey is under Want.
	Data *ObjectEncryption
	// Err is why how the data it reads is stored couldn't be read, when it
	// couldn't; Want is then "".
	Err error
	// Denied is, for a writer's refusal of a plaintext version's data's key
	// (DataKey), that S3 refused this writer the HEAD of that data (403), as
	// it refuses a write-only fleet writer each one (#613), so Key is the
	// key the version's manifest records for it (#2573 review round 3, B1).
	Denied bool
	// Writer is set for a writer's refusal (CheckChain, #2363 review 2): the
	// key the writer seals what it writes under. Key is then neither it nor
	// a key TrustKeys names. Over is the version above, which builds on it,
	// sealed under Want ("" for one whose manifest is plaintext, or whose key
	// the read didn't learn); "" when Want is Writer, for the version the
	// writer would write over it. More counts the older versions of the chain
	// sealed under Key too. With DataKey set (#2363 review 3), UploadID is a
	// plaintext version, DataUploadID too, and Key the key its data object
	// DataKey is stored under, the first shown at or below the version Over
	// (or the writer's) builds on. For a read's refusal (#2421 review), Over
	// is the plaintext version that builds on UploadID, whose manifest is
	// stored under Want, another key than UploadID's envelope is sealed
	// under; Parent is then "". Keyless says that plaintext version records no
	// KMS key for its data and was written before v0.52.0: an upload
	// --incremental without --kms-key-id stored it, and its data, under the
	// bucket's default encryption (#2421 review 2). Recorded says Want is
	// the key that plaintext version records for its data, not the key its
	// manifest is stored under: it was written before v0.44.0, when
	// CargoShip stored such a manifest under the bucket's default
	// encryption (#2421 review 3). Alias is set in place of Want when that
	// plaintext version records its data under an alias (#2421 review 4):
	// the alias names no one key, so Key, the key UploadID's envelope is
	// sealed under, is the one to check against what the alias named, and
	// trust. OverLocation is then that plaintext version's manifest, and
	// OverData one of its own data objects the read found it naming (s3://
	// bucket/key), "" when it found none: its SSE-KMS key ID, which S3 dates,
	// shows what the alias named when it was stored (review 5). Review 6:
	// only if that version's upload stored it, as anyone who may write to
	// the bucket can store it again under another key, dated then; so
	// OverWritten is when S3 stored that version's manifest, which its
	// upload stored after its data, and which bounds the date of each data
	// object it, or an older version, stored. OverDataInherited says OverData
	// is at the prefix root, not under that version's own root, so it or an
	// older version stored it (releases up to v0.30.0 stored a direct
	// upload's objects there, #591): it names one under its root if it can.
	Writer, Over           string
	Keyless, Recorded      bool
	Alias                  string
	OverLocation, OverData string
	OverWritten            time.Time
	OverDataInherited      bool
	More                   int
	// Compacted is, when the data refused was stored before v0.44.0, the
	// plaintext version whose data it is, if its manifest was stored since,
	// on CompactedOn, and names data outside its own upload's root, as one
	// dataset prune's compaction stores again does (#2396 item 1): a
	// manifest as old as the data would have excused the data's key
	// (refuseSealedData). DataOn is when the data was stored.
	Compacted           string
	CompactedOn, DataOn time.Time
	// Rotation is, for a read's refusal for a manifest below trusted for its
	// data outside KMS (Err), with no key shown below, a plaintext version
	// below UploadID that names no data and records a KMS key for it, as a
	// deletion-only sync writes one, whose manifest a HEAD, RotationErr,
	// couldn't check (#2507 review round 2, M1): stored under Key, it would
	// show that sync rotated the dataset to Key, and the version wouldn't be
	// refused (#2501). A retry may show it. A refusal of a key shown below
	// names none: that key is judged whatever the version shows (#2515).
	Rotation    string
	RotationErr error
	// ShownBelow says, for a read's refusal for data below UploadID that
	// shows no key (Err), that a version further below shows Key, which
	// doesn't vouch for that data (#2585 review round 4, R4-n3): the walk
	// doesn't pass such data on a match below (sealedWalk, R3-B1).
	ShownBelow bool
	// TrustIn is where a writer's trusted keys are listed, as its refusal
	// names it (ManifestStorageGuard.TrustListedIn, #2430 review): "" for
	// --trust-manifest-key.
	TrustIn string
	// Found is, for a refusal of a plaintext version's data DataKey whose
	// manifest records another KMS key for it than the key S3 reports the
	// data stored under (#2575), that key: Want, or for a writer's refusal
	// Key, is then the key the manifest records. The two disagree, as when
	// the data was stored again under another key, and its manifest was
	// not written again: a change of key between them, which is trusted
	// only when both keys are.
	Found string
	// RecordedAs is, with Found, the alias the manifest records its data
	// under, which names the key it is judged by (Want, or a writer's Key)
	// now (#2582 review round 2, B1): an alias re-pointed since the data was
	// stored is a change of key too.
	RecordedAs string
	// Beside is, for a refusal of data DataKey of a plaintext version, the
	// object of that version, another of its sampled ones, that the walk
	// judges it by, stored under BesideKey (#2586): the version's data is
	// under two keys, as an in-place re-store of its objects under a new key
	// that isn't finished leaves it. BesideRecorded is the key that version's
	// manifest records for its data, as BesideRecordedAs when that is an
	// alias, "" for none (#2598 review, M2): data stored again under another
	// key disagrees with it (#2575), so finishing the re-store isn't enough.
	Beside, BesideKey                string
	BesideRecorded, BesideRecordedAs string
}

// sealedWhy is why a manifest sealed under another key than its dataset's is
// refused (#2300).
const sealedWhy = "An encrypted manifest's envelope shows only that its writer could use the key it is sealed under, " +
	"and anyone who may write to the bucket and seal a manifest under a KMS key you may decrypt with can store one in " +
	"its place, say one that leaves files out: it is not trusted"

// Error says which key the manifest is sealed under, what that key was judged
// against, and how to trust it.
func (e *ManifestKeyError) Error() string {
	if e.Writer != "" && e.DataKey != "" && e.Err != nil {
		// #2585 review round 2, R2-B1: data that shows no key (aliasUnshown),
		// the writer's own key's too.
		return fmt.Sprintf("%v. A version sealed over plaintext ones is judged, as a read judges it, by the key of each "+
			"data under a KMS key below it, and this data shows none, so a read of a version this writer seals over it "+
			"under %s is refused unless that key is named: if %s is a key of this dataset, %s", e.Err, e.Want, e.Key,
			e.trustArgs(e.Key))
	}
	if e.Writer != "" && e.DataKey != "" && e.Denied {
		return e.writerError(fmt.Sprintf("upload %s, a plaintext version, records its data under KMS key %s, and this "+
			"writer may not read that data to see how it is stored (S3 refused the HEAD of %s)", e.UploadID,
			recordedName(e.Key, e.RecordedAs), e.DataKey))
	}
	if e.Writer != "" && e.DataKey != "" {
		// #2363 review 3; #2402 review 5: Key is "" for data S3 reports
		// stored with SSE-KMS under no key ID.
		stored := dataKeyName(e.Key)
		if e.Found != "" {
			stored = dataKeyName(e.Found) + ", " + recordedKeyWhy + recordedName(e.Key, e.RecordedAs) // #2575
		}
		if e.Beside != "" {
			stored += fmt.Sprintf(", and its data object %s %s", e.Beside, dataKeyName(e.BesideKey)) // #2586
		}
		return e.writerError(fmt.Sprintf("the data of upload %s, %s, a plaintext version, is stored %s", e.UploadID,
			e.DataKey, stored)) + e.unfinishedWhy(e.UploadID, e.Want)
	}
	if e.Key == "" {
		return fmt.Sprintf("upload %s's encrypted manifest %s was read, but KMS didn't report which key unwrapped its data "+
			"key, and its envelope names no one key KMS checked. Nothing shows it is sealed under a key of this dataset, so "+
			"it is not trusted; %s can't name a key that wasn't reported, so read it through AWS KMS, which reports the "+
			"key", e.UploadID, e.Location, e.trustList())
	}
	head := fmt.Sprintf("upload %s's encrypted manifest %s is sealed under KMS key %s", e.UploadID, e.Location, e.Key)
	switch {
	case e.Writer != "":
		return e.writerError(head)
	case e.Err != nil && e.ShownBelow:
		return fmt.Sprintf("%s, and couldn't be checked against how the data it reads is stored: %v. A version further "+
			"below under that key doesn't vouch for this data, so it is not trusted; %s%s", head, e.Err, e.way(),
			e.rotationWhy())
	case e.Err != nil:
		return fmt.Sprintf("%s, and couldn't be checked against how the data it reads is stored: %v. Nothing else shows "+
			"that key is the dataset's, so it is not trusted; %s%s", head, e.Err, e.way(), e.rotationWhy())
	}
	return fmt.Sprintf("%s, but %s. %s; %s%s%s%s", head, e.judged(), sealedWhy, e.way(), e.compactedWhy(),
		e.unfinishedWhy(e.Below, e.Key), e.rotationWhy())
}

// unfinishedWhy says, for a refusal of data of upload id under another key
// than the object beside it (Beside, #2586), when that object is under
// under, the key id is judged against, that an in-place re-store of id's
// objects under under that isn't finished leaves them so; "" for any other
// refusal.
func (e *ManifestKeyError) unfinishedWhy(id, under string) string {
	if e.Beside == "" || !encryption.SameKey(e.BesideKey, under) {
		return ""
	}
	why := fmt.Sprintf(". Upload %[1]s's sampled data is under two keys, as a re-store of its objects in place under "+
		"a new key that isn't finished leaves it: if you are storing them again under %[2]s, finish it, every object "+
		"of upload %[1]s under %[2]s, its manifest too, and its data no longer shows two keys, which is what this "+
		"refuses", id, under)
	if e.BesideRecorded != "" && !encryption.SameKey(e.BesideRecorded, under) {
		// #2598 review, M2.
		why += fmt.Sprintf(". Its manifest records its data under %s, so finishing it isn't enough: every object "+
			"under %s then disagrees with that record, a change of key between the two (#2575), which reads with "+
			"both keys trusted, or after a full version, which builds on none", recordedName(e.BesideRecorded,
			e.BesideRecordedAs), under)
	}
	return why
}

// rotationWhy says, for a refusal whose walk passed a deletion-only version
// whose manifest it couldn't check (Rotation, #2507 review round 2, M1), that
// a retry may show that version rotated the dataset to Key; "" for any other
// refusal.
func (e *ManifestKeyError) rotationWhy() string {
	if e.Rotation == "" {
		return ""
	}
	return fmt.Sprintf(". But first run it again: upload %[1]s, below it, names no data and records a KMS key for it, "+
		"as a sync that only deleted files writes one, and if its manifest is stored under %[2]s, that sync rotated "+
		"this dataset to %[2]s and upload %[3]s isn't refused (#2501); a HEAD of that manifest failed: %[4]v",
		e.Rotation, e.Key, e.UploadID, e.RotationErr)
}

// compactedWhy says, for a refusal of data a compacted version's manifest
// names (Compacted, #2396 item 1), why its age didn't excuse it; "" for any
// other refusal.
func (e *ManifestKeyError) compactedWhy() string {
	if e.Compacted == "" {
		return ""
	}
	return fmt.Sprintf("; upload %[1]s's manifest was stored on %[2]s, after its data (on %[3]s). Data stored before "+
		"v0.44.0 under another key is excused only when its version's manifest was stored before then too, as "+
		"releases before v0.43.0 stored a --kms-key-id upload's data under the bucket's default key (#946). dataset "+
		"prune's compaction stores a version's manifest again, dated when it ran, and upload %[1]s names data outside "+
		"its own upload's root, as a compacted version does. If upload %[1]s was compacted, that explains why the "+
		"data's age didn't excuse it, but not the key upload %[4]s's manifest is sealed under: trust both keys, as "+
		"above, only if %[5]s is this dataset's key", e.Compacted, e.CompactedOn.UTC().Format(time.DateOnly),
		e.DataOn.UTC().Format(time.DateOnly), e.UploadID, e.Key)
}

// writerError is Error for a writer's refusal, whose head names the version
// refused and its key (#2363 review 2). It names the key it was judged
// against, and says how past it: trusting the key refused, which only its
// owner can tell is the dataset's.
func (e *ManifestKeyError) writerError(head string) string {
	var b strings.Builder
	b.WriteString(head)
	if e.More > 0 {
		fmt.Fprintf(&b, " (and so are %d older versions of the chain)", e.More)
	}
	switch {
	case e.Over == "":
		fmt.Fprintf(&b, ", and this writer would seal the version it writes over it under %s", e.Want)
	case e.Want == "":
		fmt.Fprintf(&b, ", and upload %s, which builds on it, isn't sealed under a key this writer knows", e.Over)
	default:
		fmt.Fprintf(&b, ", and upload %s, which builds on it, is sealed under %s", e.Over, e.Want)
	}
	before := e.Want
	if before == "" {
		before = e.Writer
	}
	// #2513 review, N2: the full version an agent run with a config stores
	// is under its own key, the one its cycle's command passes, which before
	// isn't when Want is a key its config lists.
	full := before
	if e.TrustIn != "" {
		full = e.Writer
	}
	if e.DataKey != "" && e.Key == "" {
		// #2402 review 5: S3 names no key, so no key trusted gets past it,
		// as no read's does.
		fmt.Fprintf(&b, ". A writer builds only on versions sealed under its own key (%s) or a key %s, and a version "+
			"sealed over a plaintext one is judged, as a read judges it, by the key of each data under a KMS key at or "+
			"below the plaintext one, down to an encrypted version. %s. S3 names no key ID for that data, as a store "+
			"that omits it reports the AWS managed key's, so nothing shows it is under a key of this dataset, and no key "+
			"can be trusted for it: a read "+
			"refuses it too. If you know the data, store it again under %s (aws s3 cp with --sse aws:kms "+
			"--sse-kms-key-id %s); otherwise someone else stored it, and the dataset was tampered with. Or write a full "+
			"version under %s, which builds on none %s", e.Writer, e.trustNames(), plaintextDataWhy, before,
			shellarg.Quote(before), full, e.fullWays())
		return b.String()
	}
	if e.DataKey != "" {
		// #2363 review 3: the key of a plaintext version's data, which a read
		// judges the version sealed over it by.
		fmt.Fprintf(&b, ". A writer builds only on versions sealed under its own key (%s) or a key %s, and a version "+
			"sealed over a plaintext one is judged, as a read judges it, by the key of each data under a KMS key at or "+
			"below the plaintext one, down to an encrypted version. %s. If %s isn't a key you know, someone else stored "+
			"that version, and the dataset was tampered with; if it is a key of this dataset (its key before a move to "+
			"%s), %s while a version whose "+
			"data is under it is in the chain. If %s is the account's AWS managed key (aws kms describe-key --key-id "+
			"alias/aws/s3 shows that key's ARN), don't trust it on each run, as that accepts a plaintext version anyone "+
			"who may write to the bucket stores under it: write a full version under %s instead, which builds on none %s",
			e.Writer, e.trustNames(), plaintextDataWhy, e.Key, before, e.trustIt(e.Key), e.Key, full, e.fullWays())
		return b.String()
	}
	fmt.Fprintf(&b, ". A writer builds only on versions sealed under its own key (%s) or a key %s. %s. If %s isn't a "+
		"key you know, someone else sealed this version, and the dataset was tampered with; if it is a key of this "+
		"dataset (its key before a move to %s), %s while a version sealed under it is in the chain", e.Writer,
		e.trustNames(), sealedWhy, e.Key, before, e.trustIt(e.Key))
	return b.String()
}

// trustNames says what names a key a writer trusts: --trust-manifest-key,
// or the list TrustIn names (#2430 review).
func (e *ManifestKeyError) trustNames() string {
	if e.TrustIn != "" {
		return e.TrustIn + " lists"
	}
	return "--trust-manifest-key names"
}

// trustIt says how a writer is told to trust key k on each run. The flag
// form quotes k for the shell, as each value a refusal's command names is
// (shellarg.Quote, #2421 review 7); the list form names it as it is.
func (e *ManifestKeyError) trustIt(k string) string {
	if e.TrustIn != "" {
		return "list " + k + " in " + e.TrustIn + ", for each cycle"
	}
	return "pass --trust-manifest-key " + shellarg.Quote(k) + " on each run"
}

// trustArgs says how a read is told to trust keys, as a writer given no key
// judges each link (#2430 review 2, R1): --trust-manifest-key for each, each
// key quoted for the shell (shellarg.Quote, #2421 review 7), or listing them
// as they are where TrustIn says.
func (e *ManifestKeyError) trustArgs(keys ...string) string {
	if e.TrustIn != "" {
		return "list " + strings.Join(keys, " and ") + " in " + e.TrustIn
	}
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = shellarg.Quote(k)
	}
	return "pass --trust-manifest-key " + strings.Join(quoted, " --trust-manifest-key ")
}

// trustList names what lists the keys trusted: --trust-manifest-key, or
// TrustIn.
func (e *ManifestKeyError) trustList() string {
	if e.TrustIn != "" {
		return e.TrustIn
	}
	return "--trust-manifest-key"
}

// fullVersionWays names how each writer writes a full version, which builds
// on none (#2402 review 5): the refusal is shared by sync, upload
// --incremental and the resumes, and a fleet cycle's adds its own command.
const fullVersionWays = "(sync --force, or an upload without --incremental)"

// fleetFullVersionWay is fullVersionWays for an agent run with a config
// (TrustIn, #2497): its cycle's refusal ends with the command that stores a
// full version of its source as the cycle stores it, with the watch path's
// excludes and encryption, under its own key. A bare `sync --force` here was
// another command, run outside the config. #2513 review, N1: the refusal's
// last words name a bare `cargoship sync --force` too, to say what that one
// doesn't keep, so this names the one it gives in full.
const fleetFullVersionWay = "(the `sync --force` this refusal names in full at its end stores one)"

// fleetKeylessFullWay is how an agent run with a config that sets no
// s3_config.kms_key_id stores a full version (#2513 review, I1). The command
// its cycle's refusal names in full at its end passes neither --kms-key-id
// nor --encrypt-manifest, so it would store one with a plaintext manifest,
// and its data under the bucket's default encryption: its config gets a key
// first. #2513 review 2, N-a: sentences of their own, after the one that
// names the full version; and a cycle that trusts the keys builds instead,
// naming no command, so the command is a refused cycle's. The #2513 review,
// round 3, N2: what the command stores as configured now, a plaintext
// manifest, is the refusal's last words' (the cmd package's
// fleetForceSync), so it isn't said here too.
const fleetKeylessFullWay = "To store one encrypted, set s3_config.kms_key_id and `encrypt_manifest: true` in the " +
	"config first: the `sync --force` a refused cycle then names in full stores it under that key."

// fullWays is fullVersionWays, or fleetFullVersionWay for an agent run with a
// config (#2497).
func (e *ManifestKeyError) fullWays() string {
	if e.TrustIn != "" {
		return fleetFullVersionWay
	}
	return fullVersionWays
}

// fullVersionUnder names, without its article, a full version stored under
// key k, which builds on neither version of a change of key, and how it is
// stored: the `sync --force` that stores one, its key quoted for the shell
// (shellarg.Quote). The Keyless and alias forms that name it reach only a
// writer with no key of its own (keyOver), so for an agent run with a
// config (TrustIn, #2497) that is one whose config sets no
// s3_config.kms_key_id: the command its cycle's refusal ends with stores no
// full version under k, nor encrypted, so it names no key and no command,
// and keylessFullWay says how the config gets one first (#2513 review, I1).
func (e *ManifestKeyError) fullVersionUnder(k string) string {
	if e.TrustIn != "" {
		return "full version"
	}
	return "full version (sync --force --kms-key-id " + shellarg.Quote(k) + " --encrypt-manifest)"
}

// keylessFullWay is fleetKeylessFullWay, led by a space, for an agent run
// with a config, after the sentence that names fullVersionUnder; "" for any
// other writer, whose fullVersionUnder names its command.
func (e *ManifestKeyError) keylessFullWay() string {
	if e.TrustIn != "" {
		return " " + fleetKeylessFullWay
	}
	return ""
}

// staysEncrypted says what a full version fullVersionUnder names keeps: its
// encryption, so the versions after it need neither key of the change. An
// agent run with a config that sets no key would store it plaintext
// (fleetKeylessFullWay), so it says nothing of that (#2513 review, I1).
func (e *ManifestKeyError) staysEncrypted() string {
	if e.TrustIn != "" {
		return ""
	}
	return ", and stays encrypted, so the versions after it need neither key"
}

// dataKeyName says how data is stored under key, a KMS key ID S3 reported
// for it: "" when it reported none for data stored with SSE-KMS (#2402
// review 5).
func dataKeyName(key string) string {
	if key == "" {
		return "with SSE-KMS under a key S3 doesn't name"
	}
	return "under KMS key " + key
}

// plaintextDataWhy is why a writer refuses the key of a plaintext version's
// data that a read refuses (#2363 review 3).
const plaintextDataWhy = "Anyone who may write to the bucket can store a plaintext manifest, and the data it names under a " +
	"KMS key they may use, the account's aws/s3 key among them, in place of a version's: that key is not trusted"

// judged says what the key was judged against.
func (e *ManifestKeyError) judged() string {
	want := e.Want
	if want == "" {
		want = "the AWS managed key"
	}
	if e.Parent == "" && e.Over != "" && e.Writer == "" {
		if e.Alias != "" {
			return fmt.Sprintf("upload %s, which builds on it, has a plaintext manifest written before v0.44.0 that "+
				"records its data under %s, an alias, which names no one key: nothing shows %s is a key it named while "+
				"this dataset was written", e.Over, e.Alias, e.Key)
		}
		if e.Recorded {
			return fmt.Sprintf("upload %s, which builds on it, has a plaintext manifest written before v0.44.0 that "+
				"records its data under %s: CargoShip stored such a manifest under the bucket's default encryption then, "+
				"so it is judged by the key it records", e.Over, want)
		}
		if e.Keyless {
			return fmt.Sprintf("upload %s, which builds on it, has a plaintext manifest stored with SSE-KMS under %s, and "+
				"records no KMS key for its data: it was stored without --kms-key-id, under the bucket's default key",
				e.Over, want)
		}
		return fmt.Sprintf("upload %s, which builds on it, has a plaintext manifest stored with SSE-KMS under %s", e.Over, want)
	}
	if e.Parent == "" {
		of := ""
		if e.DataUploadID != "" && e.DataUploadID != e.UploadID {
			of = ", of upload " + e.DataUploadID
		}
		if e.Data != nil {
			return fmt.Sprintf("it names data stored %s (object %s%s)", *e.Data, e.DataKey, of)
		}
		return fmt.Sprintf("it names data stored with SSE-KMS under %s (object %s%s)", want, e.DataKey, of)
	}
	whose, where := e.Parent, "the version it builds on"
	switch {
	case e.Below != "" && e.Unchained:
		whose, where = e.Below, "which it names under that upload's root"
	case e.Below != "" && e.Below != e.Parent:
		whose, where = e.Below, "below the version it builds on, "+e.Parent
	}
	if e.Sealed {
		return fmt.Sprintf("upload %s, %s, is sealed under %s", whose, where, want)
	}
	if e.Data != nil {
		return fmt.Sprintf("the data of upload %s, %s, is stored %s (object %s)", whose, where, *e.Data, e.DataKey)
	}
	if e.Found != "" {
		// #2575: the key its manifest records isn't the key its data is under.
		return fmt.Sprintf("the data of upload %s, %s, is stored with SSE-KMS under %s (object %s), %s%s", whose, where,
			e.Found, e.DataKey, recordedKeyWhy, recordedName(want, e.RecordedAs))
	}
	beside := ""
	if e.Beside != "" {
		beside = fmt.Sprintf(", and its data object %s %s", e.Beside, dataKeyName(e.BesideKey)) // #2586
	}
	return fmt.Sprintf("the data of upload %s, %s, is stored with SSE-KMS under %s (object %s)%s", whose, where, want,
		e.DataKey, beside)
}

// recordedKeyWhy is how a refusal says that the KMS key a plaintext
// version's manifest records for its data isn't the key the data is stored
// under (#2575), followed by the key it records.
const recordedKeyWhy = "while its manifest records its data under "

// way says how past the refusal. Each value one of its commands gives a
// flag is quoted for the shell the user pastes it into (shellarg.Quote,
// #2421 review 7). For data outside KMS it names the way
// past for data that is the dataset's (#2300 review 2): a resume before
// v0.51.0 that added --kms-key-id left what it uploaded first outside KMS
// (#1527), as a release before v0.43.0 did all of a direct upload's (#946).
func (e *ManifestKeyError) way() string {
	if e.Data != nil {
		return fmt.Sprintf("if that data is this dataset's (a resume before v0.51.0 that added --kms-key-id stored what "+
			"it uploaded first outside KMS, as a release before v0.43.0 stored a direct upload's), store it again under "+
			"%s (aws s3 cp with --sse aws:kms --sse-kms-key-id %s), or %s", e.Key, shellarg.Quote(e.Key),
			e.trustArgs(e.Key))
	}
	if e.Alias != "" {
		return e.aliasWay() // #2421 review 4
	}
	if e.keyChange() && e.Keyless {
		// #2421 review 2: no key was passed, and the second key is the
		// bucket's default, which may be aws/s3.
		return fmt.Sprintf("a change of key is trusted only when both keys are. A release before v0.52.0 stored such a "+
			"version for an upload --incremental without --kms-key-id over an encrypted one, and its data, under the "+
			"bucket's default encryption. If that is this dataset's history, %s to read it. If %s is the account's AWS managed key (aws kms describe-key --key-id "+
			"alias/aws/s3 shows that key's ARN), S3 lets anyone who may write to the bucket store objects under it, so "+
			"trusting it accepts any plaintext version stored under it over upload %s: trust it only for that read, "+
			"knowing that. A %s builds on neither version%s.%s If you don't know that history, or %s, "+
			"someone else stored one of these versions, and the dataset was tampered with", e.trustArgs(e.Key, e.Want),
			e.Want, e.UploadID, e.fullVersionUnder(e.Key), e.staysEncrypted(), e.keylessFullWay(), e.Key)
	}
	if e.keyChange() {
		// #2415: both keys, and both versions, which Error's head and judged
		// name.
		from, to := e.Want, e.Key
		how := "as a sync with --kms-key-id " + shellarg.Quote(e.Key) + " after one with " + e.Want + " makes"
		switch {
		case e.Found != "" && !encryption.SameKey(e.Found, e.Key):
			// #2582 review round 2, n3: its data is under a third key,
			// which is judged on its own.
			how = fmt.Sprintf("from the key upload %s's manifest records to the key this version is sealed under. Its "+
				"data is under a third key, %s, judged on its own: storing that data again under %s, and not its "+
				"manifest, makes this, and if nobody you know did, someone else stored it", e.Below, e.Found, e.Found)
		case e.Found != "":
			// #2575: the data was stored again under the key it is under,
			// and its manifest wasn't.
			how = fmt.Sprintf("as storing upload %s's data again under %s, and not its manifest, makes: if nobody you "+
				"know did, someone else stored it", e.Below, e.Found)
		}
		if e.Found != "" && e.RecordedAs != "" {
			// #2582 review round 2, B1: or the alias re-pointed since.
			how += fmt.Sprintf(". %s, the alias upload %s's manifest records, names %s now: re-pointed since that "+
				"data was stored, it shows that move too", e.RecordedAs, e.Below, e.Want)
		}
		if e.Parent == "" {
			from, to = e.Key, e.Want
			before := "v0.52.0"
			if e.Recorded {
				before = "v0.44.0"
			}
			how = "as an upload --incremental --kms-key-id " + shellarg.Quote(to) + " without --encrypt-manifest after " +
				"one with " + from + " made before " + before
		}
		way := fmt.Sprintf("a change of key is trusted only when both keys are. If %s and %s are both keys of this "+
			"dataset (a move from %s to %s, %s), %s. If either isn't a key you know, someone else sealed or stored that "+
			"version, and the dataset was tampered with", from, to, from, to, how, e.trustArgs(from, to))
		if !e.Sealed && !e.Recorded && e.Found == "" {
			// #2421 review: S3 reports the ARN of the key an object is
			// stored under, the AWS managed key's too. A recorded key is the
			// --kms-key-id its writer passed.
			way += fmt.Sprintf(". Before trusting %s, check that it isn't the account's AWS managed key (aws kms "+
				"describe-key --key-id alias/aws/s3 shows that key's ARN): S3 lets anyone who may write to the bucket "+
				"store objects under it, so trusting it vouches for nothing", e.Want)
		}
		return way
	}
	return fmt.Sprintf("if %s is a key of this dataset (a sync with --kms-key-id %s), %s", e.Key, shellarg.Quote(e.Key),
		e.trustArgs(e.Key))
}

// aliasWay is way for a refusal of an encrypted version below a plaintext
// one written before v0.44.0 that records its data under an alias (#2421
// review 4): the key to trust is the version's own, Key, once it is shown
// to be a key the alias named while the dataset was written. Review 5: S3's
// dates show that first, with no CloudTrail: the SSE-KMS key ID of an
// object of the plaintext version's own, or of the encrypted version's,
// which a LastModified that can't be set back dates. The alias's history
// takes each way it is re-pointed, and CloudTrail's Event history keeps 90
// days of it. An alias, and so its history, is per region. A full version
// spares the reads of the versions after it, but not a restore of an older
// one, which still reads both.
//
// Review 6: an object's SSE-KMS key ID is the key whoever stored it last
// chose. Someone who stored the encrypted version again under their key
// can store the object the refusal names again under it too, with
// s3:PutObject alone, and the check showed the very key refused. So it
// counts only dated no later than the plaintext version's manifest
// (OverWritten): one dated later was stored since, and one stored again
// under Key is a sign of tampering, unless the user copied it in place, as
// the recovery guide's #946 and #1000 steps do (review 7). The same date
// bounds the encrypted version's objects, as it is older. A release before
// v0.43.0 stored a direct upload's data under the bucket's default key
// (#946), which the bucket's encryption settings show for today's default.
//
// Review 7: each value a command here gives a flag is quoted for the shell
// (shellarg.Quote), as way's are: the object and the alias come from a
// manifest anyone who may write to the bucket can store, and a user pastes
// the command. REGION and KEY are placeholders.
func (e *ManifestKeyError) aliasWay() string {
	bucket, overKey := splitS3URL(e.OverLocation)
	_, key := splitS3URL(e.Location)
	object := fmt.Sprintf("--bucket %s --key KEY --region REGION, for KEY one of upload %s's own data objects, under "+
		"s3://%s/%s/, and REGION the bucket's,", shellarg.Quote(bucket), e.Over, bucket, path.Dir(overKey))
	storer := "upload " + e.Over
	if b, k := splitS3URL(e.OverData); k != "" {
		object = fmt.Sprintf("--bucket %s --key %s --region REGION, for REGION the bucket's, on one of upload %s's own "+
			"data objects,", shellarg.Quote(b), shellarg.Quote(k), e.Over)
		if e.OverDataInherited {
			object = fmt.Sprintf("--bucket %s --key %s --region REGION, for REGION the bucket's, on an object at the "+
				"dataset's prefix root that upload %s names, which it or an older version stored (releases up to v0.30.0 "+
				"stored a direct upload's objects there),", shellarg.Quote(b), shellarg.Quote(k), e.Over)
			storer = "an upload of this dataset that passed the alias"
		}
	}
	bound := fmt.Sprintf("the LastModified of upload %s's manifest, %s", e.Over, e.OverLocation)
	if !e.OverWritten.IsZero() {
		bound = fmt.Sprintf("%s, when upload %s's manifest was stored", e.OverWritten.UTC().Format(time.RFC3339), e.Over)
	}
	return fmt.Sprintf("this is no change of key, so the one key to judge is %[1]s: is it a key %[2]s named while this "+
		"dataset was written? Check that first by S3's dates, which need no CloudTrail. aws s3api head-object %[3]s "+
		"shows, as SSEKMSKeyId, the key the object is stored under, which is the key the alias named then only if "+
		"%[8]s stored it, and its LastModified, which can't be set back, says whether it did: it must be no later "+
		"than %[9]s. A later LastModified means the object was stored again since, and shows nothing, and one stored "+
		"again under %[1]s, the key this refusal names, is a sign of tampering, not evidence for that key, unless you "+
		"copied it in place yourself, as the recovery guide's steps for data uploaded before v0.43.0 or v0.44.0 "+
		"(#946, #1000) do. If it shows no SSEKMSKeyId, or the bucket's default key (aws s3api get-bucket-encryption "+
		"--bucket %[10]s --region REGION shows today's), or a key that was the bucket's default then, a release before "+
		"v0.43.0 may have stored it under that in place of the alias's key, and it shows nothing of the alias: use the "+
		"alias's history. Upload %[4]s's own data objects, under s3://%[5]s/%[6]s/, "+
		"show the same of when it was written, if the alias was re-pointed between the two, and the same date bounds "+
		"them, as upload %[4]s is older: one dated later was stored since. The alias's history: aws kms describe-key "+
		"--key-id %[11]s --region REGION shows the key the alias names now, in the bucket's region, as an alias is per "+
		"region, and CloudTrail shows each UpdateAlias, DeleteAlias and CreateAlias of it since: its Event history "+
		"keeps 90 days, and anything older needs a trail or CloudTrail Lake. If %[1]s is one, %[12]s, "+
		"or write a %[13]s, "+
		"which builds on neither "+
		"version: a read of it, or of a version after it, needn't trust %[1]s, but a restore that selects upload %[7]s, "+
		"or a version that builds on it, still reads both, and needs it.%[14]s If %[1]s is no key %[2]s named while the "+
		"dataset was written, someone else stored upload %[4]s again, and the dataset was tampered with", e.Key, e.Alias,
		object, e.UploadID, bucket, path.Dir(key), e.Over, storer, bound, shellarg.Quote(bucket), shellarg.Quote(e.Alias),
		e.trustArgs(e.Key), e.fullVersionUnder(e.Key), // #2430: trustArgs; #2497: fullVersionUnder
		e.keylessFullWay()) // #2513 review 2, N-a
}

// splitS3URL returns the bucket and key of url, s3://bucket/key; "" for
// both when it isn't one.
func splitS3URL(url string) (bucket, key string) {
	rest, ok := strings.CutPrefix(url, "s3://")
	if !ok {
		return "", ""
	}
	bucket, key, _ = strings.Cut(rest, "/")
	return bucket, key
}

// keyChange reports whether e refuses a change of key (#2415): from Want, the
// key of the version it builds on, or of a version or data below it, to Key;
// or, with Over, from Key to Want, the key a plaintext version over it is
// stored under (#2421 review). Such a refusal is trusted only when both keys
// are. It is a link between versions: an encrypted version whose own data is
// under another key, with Parent and Over "", isn't one, as a manifest sealed
// under a trusted key is authentic, and its checksums cover the data it names
// (#2421 review). Nor is a writer's refusal (Writer): a writer builds only on
// versions under keys it trusts, each of them.
func (e *ManifestKeyError) keyChange() bool {
	return e.Key != "" && e.Want != "" && e.Err == nil && e.Data == nil && e.Writer == "" && (e.Parent != "" || e.Over != "")
}

// Unwrap returns ErrManifestKeyNotTrusted and ErrManifestDowngrade.
func (e *ManifestKeyError) Unwrap() []error {
	return []error{ErrManifestKeyNotTrusted, ErrManifestDowngrade}
}

// ErrManifestUnchecked means how the data a plaintext manifest decides is
// stored couldn't be read, so the manifest couldn't be judged (CheckChain,
// #1629): a HEAD failed for a reason other than the object not being there.
// A read wraps it in a ManifestUncheckedError, of a plaintext manifest or an
// encrypted one, for a failure S3 or the network may not repeat.
var ErrManifestUnchecked = errors.New("couldn't check a plaintext manifest against how its data is stored")

// ManifestUncheckedError is a read's ErrManifestUnchecked (#2404 review round
// 4, nit a): how the data a version's manifest decides is stored, or how the
// manifest object itself is stored (round 5, nit 3; round 6, I1), couldn't
// be read, for a failure S3 or the network may not repeat (passingFailure),
// as a 5xx or a throttle the SDK's retries didn't outlast, so the version
// wasn't judged. Before round 4, a read refused such a version as not
// trusted, and said to pass --trust-manifest-key: advice to trust a key, for
// a failure a retry clears. It isn't ErrManifestDowngrade: nothing showed
// the manifest isn't trusted. Its data isn't read until it is judged, as
// before, and the trust flags get past it, as they got past the refusal. A
// writer gives it as ErrManifestUnchecked, in its own words (CheckChain).
type ManifestUncheckedError struct {
	// UploadID is the version that wasn't judged, Location its manifest
	// object, and Err the HEAD that failed.
	UploadID, Location string
	Err                error
	// Below is, for an encrypted version judged by the keys below the
	// plaintext version it builds on (#2515), the version there whose
	// data's key wasn't shown (#2541): a HEAD of its data failed, as Err
	// says, or its data was stored over. No trust flag gets past it, as none
	// can name a key that wasn't shown. "" for any other.
	Below string
	// Unseen is set when no data of Below was seen (#2569): none of its data
	// objects looked for is there, or S3 refused a HEAD of one, as Err says.
	// That shows no key either, and anyone who may delete objects in the
	// bucket can make it so. Denied says S3 refused it (403), which it does
	// for a missing object to a caller without s3:ListBucket, and for one
	// that is there to a caller without s3:GetObject on it (#2573 review
	// round 2, N5).
	Unseen, Denied bool
	// Recorded is the KMS key Below's manifest records its data under, which
	// the way out names to store that data again under (#2582 review round
	// 2, n2): a read judges it by that key (#2575). "" when it records none.
	Recorded string
}

// Error says which manifest wasn't checked, and why. That the command is
// to be run again is the command's to say, once, in the hint it gives with
// it (#2404 review round 5, nit 5).
func (e *ManifestUncheckedError) Error() string {
	if e.Below != "" && e.Unseen {
		// #2569: as #2541, with the ways out of a version whose objects
		// were lost.
		return fmt.Sprintf("upload %[1]s's encrypted manifest %[2]s couldn't be checked against how the data of upload "+
			"%[3]s, a plaintext version below it, is stored: that data wasn't seen (%[4]v). A version sealed over "+
			"plaintext ones is judged by the key of each data under a KMS key below it, down to an encrypted version, "+
			"and nothing shows the key upload %[3]s's data is under: deleting a version's objects hides its key. No key "+
			"trusted names a key that isn't shown, so no trust flag gets past this, and no data is read through the "+
			"manifest until it is checked. %[6]sIf you deleted or lost them, store upload %[3]s's missing data objects "+
			"again, %[7]s, or write a full version, which builds on none %[5]s. Otherwise someone deleted them: treat "+
			"the dataset as tampered with", e.UploadID, e.Location, e.Below, e.Err, fullVersionWays, deniedWay(e.Denied),
			underRecorded(e.Recorded))
	}
	if e.Below != "" && errors.Is(e.Err, ErrDataOutsideRecordedKey) {
		// #2582 review round 3, N6: in its own words, not a HEAD's.
		return fmt.Sprintf("upload %[1]s's encrypted manifest %[2]s couldn't be checked against how the data of upload "+
			"%[3]s, a plaintext version below it, is stored: %[4]v. A version sealed over plaintext ones is judged by the "+
			"key of each data under a KMS key below it, down to an encrypted version, and data outside KMS shows none. "+
			"No key trusted names a key that isn't shown, so no trust flag gets past this, and no data is read through "+
			"the manifest until it is checked. If you stored that data outside KMS, or a release before v0.52.0 did, run "+
			"since v0.52.0 shipped (2026-12-12), by a create upload --resume without the upload's --kms-key-id (#1624) "+
			"or, before v0.51.0, a resume that added --kms-key-id (#1527), store it again %[6]s (aws s3 cp with --sse "+
			"aws:kms --sse-kms-key-id "+
			"%[7]s, onto itself), or write a full version, which builds on none %[5]s. Otherwise someone else stored it "+
			"there, which takes no KMS key: treat the dataset as tampered with", e.UploadID, e.Location, e.Below, e.Err,
			fullVersionWays, underRecorded(e.Recorded), e.recordedArg())
	}
	if e.Below != "" && errors.Is(e.Err, ErrAliasUnresolved) {
		// #2582 review round 3, N2: a failure a retry may get past; round
		// 4, R3-N1: or one it gets again.
		why := "That is a failure KMS or the network may not repeat. "
		after := ""
		if aliasRepeats(e.Err) {
			why = ""
			after = ". " + aliasRepeatsWay("reader", fullVersionWays, e.Err)
		}
		return fmt.Sprintf("upload %[1]s's encrypted manifest %[2]s couldn't be checked against how the data of upload "+
			"%[3]s, a plaintext version below it, is stored: %[4]v. %[5]sA version sealed over plaintext ones is judged by "+
			"the key each version below records as well as by the key its data is under, and an alias by the key it "+
			"names now, so no data is read through the manifest until the alias is resolved%[6]s", e.UploadID,
			e.Location, e.Below, e.Err, why, after)
	}
	if e.Below != "" {
		// #2541: no flag is named, as none gets past it.
		return fmt.Sprintf("upload %[1]s's encrypted manifest %[2]s couldn't be checked against how the data of upload "+
			"%[3]s, a plaintext version below it, is stored: %[4]v. A version sealed over plaintext ones is judged by the "+
			"key of each data under a KMS key below it, down to an encrypted version, and nothing shows the key upload "+
			"%[3]s's data is under. No key trusted names a key that isn't shown, so no trust flag gets past this, and no "+
			"data is read through the manifest until it is checked. If the failure repeats (S3 answers a HEAD of an "+
			"object stored with SSE-C, made without its key, with 400), or the data was stored over, someone stored "+
			"upload %[3]s's data again, unless you did: store it again %[6]s (aws s3 cp with --sse aws:kms "+
			"--sse-kms-key-id %[7]s), or write a full version, which builds on none %[5]s", e.UploadID, e.Location,
			e.Below, e.Err, fullVersionWays, underRecorded(e.Recorded), e.recordedArg())
	}
	return fmt.Sprintf("upload %s's manifest %s couldn't be checked against how the data it reads is stored: %v. "+
		"That is a failure S3 or the network may not repeat, and no data is read through the manifest until it is "+
		"checked", e.UploadID, e.Location, e.Err)
}

// recordedArg is the --sse-kms-key-id value the way out of e names: the
// key Below's manifest records, quoted for the shell, or KEY.
func (e *ManifestUncheckedError) recordedArg() string {
	if e.Recorded == "" {
		return "KEY"
	}
	return shellarg.Quote(e.Recorded)
}

// deniedWay is, for data S3 refused a reader the HEADs of (denied), the
// way past it when the objects are there (#2573 review round 2, N5): the
// HEAD takes s3:GetObject, and the read that follows kms:Decrypt; "" otherwise.
// A writer isn't told so: one S3 refuses is judged by the key the version's
// manifest records (keysBelowPlaintext, review round 3, B1), and a
// write-only one may read no data, by design (#613).
func deniedWay(denied bool) string {
	if !denied {
		return ""
	}
	return "If they are there, S3 refused this reader: give it s3:GetObject on them, and kms:Decrypt on their key " +
		"to read them, and run it again. "
}

// Unwrap returns ErrManifestUnchecked and Err.
func (e *ManifestUncheckedError) Unwrap() []error { return []error{ErrManifestUnchecked, e.Err} }

// ReadChain is what a ManifestStorageGuard knows of the chain of versions a
// read resolved (#1615), newest first: the manifest object each version was
// read from, and which data objects it names, as far as the guard needs them.
// NewReadChain builds one; it doesn't keep the manifests.
type ReadChain struct {
	prefix   string
	versions []readVersion
	index    map[string]int // each version's place in versions, by upload ID
	// foreign maps a data object a version names under another version's
	// root, resolved, to the versions that name it: a compacted version names
	// its former ancestors' objects.
	foreign map[string][]string
	// alts maps each data object the chain names that may be at its
	// PriorObjectKey, or, for a version whose prefix is rooted, at the other
	// spelling of its key (#2132), resolved, to the other keys a read looks
	// for it at (ObjectKeys.Alternates), and resolved maps each such prior
	// key back to it (#1665). An object a read finds at one is the same
	// object.
	alts     map[string][]string
	resolved map[string]string
	// rootless maps each data object the chain names under no upload's root,
	// resolved, to the newest version that names it (ownerOf, #2300 review
	// 2): releases up to v0.30.0 stored a direct upload's objects at the
	// prefix root (#591).
	rootless map[string]string
}

// readVersion is one version of a ReadChain.
type readVersion struct {
	id  string
	src ManifestSource
	// own is the first ownSamples data objects it names under its own root
	// (uploads/<id>/), resolved, or at the prefix root, where releases up to
	// v0.30.0 stored a direct upload's (#591): for the upload read, each one
	// there, and for an older version, each one no newer version names
	// (#2300 review 3). When it names none, it is the first ownSamples it
	// names under the roots of uploads the chain has no version of, as a
	// compacted version names its pruned ancestors' (#2495), and pruned is
	// true; empty when it names none of those either. The two are never
	// mixed: #2598 review round 3's exemption of pruned samples from B2
	// (outsideRecorded, prunedSample) relies on a version's own data never
	// being sampled beside its pruned ancestors'.
	own    []string
	pruned bool
	// foreign is the first data object it names under another version's
	// root, resolved; "" when it names none.
	foreign string
	// claim is the KMS key its manifest records its data under
	// (data_kms_key_id); "" when it records none (#1629).
	claim string
	// parent is the version it builds on (PreviousManifestID); "" for none.
	parent string
}

// ownSamples is how many of a version's own data objects the guard looks for
// before it takes the version's data to be out of sight: one may have been
// lost, and S3 refuses a HEAD of a missing object without s3:ListBucket.
const ownSamples = 3

// NewReadChain summarises chain, the versions a read of an upload resolved,
// newest first as ResolveChain returns them (one manifest for an upload with
// no parent), read under prefix. srcs holds the manifest object each version
// was read from, by upload ID; the guard looks for one it doesn't hold as a
// read looks for it. Each data object is where a read finds it
// (NewObjectKeys): at its key, or one of its alternates (#1665).
func NewReadChain(prefix string, chain []*Manifest, srcs map[string]ManifestSource) *ReadChain {
	rc := &ReadChain{prefix: NormalizePrefix(prefix), index: map[string]int{}, foreign: map[string][]string{},
		alts: map[string][]string{}, resolved: map[string]string{}, rootless: map[string]string{}}
	named := map[string]bool{}
	// #2507 review, I2: the oldest version of each upload the chain has, by
	// index. A version names no data of a version written after it, so the
	// uploads a version's pruned objects can be of are those with none at or
	// below it: one planted over it at a pruned version's upload ID, which
	// ResolveChain doesn't order, took its objects for that plant's, and
	// left it none to be judged by.
	lowest := map[string]int{}
	for i, m := range chain {
		if m != nil {
			lowest[m.UploadID] = i
		}
	}
	for i, m := range chain {
		if m == nil {
			continue
		}
		v := readVersion{id: m.UploadID, src: srcs[m.UploadID], parent: m.PreviousManifestID}
		var pruned []string // what it names under the roots of uploads with no version at or below it
		if m.Encryption != nil {
			v.claim = m.Encryption.DataKMSKeyID
		}
		at := NewObjectKeys(m, prefix)
		seen := map[string]bool{}
		for _, k := range namedObjectKeys(m) {
			key := at.Key(k)
			if seen[key] {
				continue
			}
			seen[key] = true
			// #2689 review round 10, 1: a merged file whose read is refused
			// (CompactedRootErr) is read by no one, so it shows nothing of
			// how the version's data is stored: plain verify HEADed it under
			// the prefix as typed, where nothing was stored, and failed the
			// version, "data object missing".
			if at.CompactedRootErr(key) != nil {
				continue
			}
			named[key] = true
			if prior, ok := at.PriorObjectKey(key); ok {
				rc.alts[key] = at.Alternates(key)
				if _, taken := rc.resolved[prior]; !taken {
					rc.resolved[prior] = key
				}
			} else if _, rooted := at.rootedTwin(key); rooted {
				rc.alts[key] = at.Alternates(key) // #2132
			}
			// An object under no upload's root is the upload read's, as
			// versionOf has it, and the data of the newest version that
			// names it (rootless).
			id, under := uploadOf(rc.prefix, key)
			if _, taken := rc.rootless[key]; !under && !taken {
				rc.rootless[key] = m.UploadID
			}
			switch {
			case under && id == m.UploadID, !under && i == 0:
				if len(v.own) < ownSamples {
					v.own = append(v.own, key)
				}
			default:
				rc.foreign[key] = append(rc.foreign[key], m.UploadID)
				if v.foreign == "" {
					v.foreign = key
				}
				// #2300 review 3: an older version's object at the prefix
				// root is its own data too, which a version over it is
				// judged by (sealedWalk), as by data under its root: a
				// version planted from metadata over a v0.30.0 direct
				// upload was judged by nothing.
				if !under && rc.rootless[key] == m.UploadID && len(v.own) < ownSamples {
					v.own = append(v.own, key)
				}
				if j, held := lowest[id]; under && (!held || j < i) && len(pruned) < ownSamples {
					pruned = append(pruned, key)
				}
			}
		}
		// #2495: a version that names no data of its own, as a version prune
		// compacted after a deletion-only sync names none, is judged by the
		// objects it names of uploads with no version at or below it, as its
		// pruned ancestors' are: nothing else judges a version over it by
		// them, as their manifests are gone, and an encrypted version planted
		// over it under another key than theirs was judged by nothing.
		if len(v.own) == 0 && len(pruned) > 0 {
			v.own, v.pruned = pruned, true
		}
		rc.index[v.id] = len(rc.versions)
		rc.versions = append(rc.versions, v)
	}
	// A prior key that is also the key of an object the chain names is that
	// object's.
	for prior := range rc.resolved {
		if named[prior] {
			delete(rc.resolved, prior)
		}
	}
	return rc
}

// sealedLink returns the refusal of chain version i when its manifest and
// that of the version it builds on are both encrypted, under keys known to
// differ (#2300), or when its manifest is encrypted and was read without
// learning the key it is sealed under (#2300 review): KMS didn't report it,
// and the envelope names no one key KMS checked, so nothing shows it is the
// dataset's. nil otherwise, and for a manifest located but not read, which
// decides nothing a read reads. It takes no request.
func (c *ReadChain) sealedLink(i int) *ManifestKeyError {
	v := c.versions[i]
	if v.src.Encrypted && v.src.KeyID == "" && v.src.Key != "" {
		return &ManifestKeyError{UploadID: v.id, Location: "s3://" + v.src.Bucket + "/" + v.src.Key}
	}
	j, ok := c.index[v.parent]
	if !v.src.Encrypted || v.src.KeyID == "" || v.parent == "" || !ok {
		return nil
	}
	p := c.versions[j]
	if !p.src.Encrypted || p.src.KeyID == "" || encryption.SameKey(p.src.KeyID, v.src.KeyID) {
		return nil
	}
	return &ManifestKeyError{UploadID: v.id, Location: "s3://" + v.src.Bucket + "/" + v.src.Key, Key: v.src.KeyID,
		Want: p.src.KeyID, Parent: p.id, Sealed: true}
}

// CheckManifestKeys judges the KMS keys chain c's encrypted versions are
// sealed under, as a read of the chain judges them, as far as that reads no
// data (#2300): a version whose manifest is encrypted, and builds on one
// whose manifest is encrypted too, must be sealed under that version's key,
// and one whose key the read didn't learn is refused. With s3c it also
// judges each plaintext version that builds on an encrypted one against the
// key that one is sealed under, as a read judges it (keyOver, #2421 review
// 2), for a HEAD of the plaintext manifest each: a change of key there is
// trusted only when both keys are. A nil s3c takes no request, and judges
// no plaintext version.
// It is for a command that reads the chain's manifests but none of its data,
// such as dvc export; a read of the data judges more (ManifestStorageGuard).
// A refusal of a version sealed under a key of trusted, the keys
// --trust-manifest-key names, is a note instead. It returns the notes, and
// the refusals joined, each a *ManifestKeyError, with a HEAD that failed
// (ErrManifestUnchecked); nil for a nil c.
func CheckManifestKeys(ctx context.Context, s3c S3ObjectReader, c *ReadChain, trusted []string) (notes []string, err error) {
	if c == nil {
		return nil, nil
	}
	g := &ManifestStorageGuard{c: s3c, trustKeys: trusted, chain: c, since: kmsManifestsSince}
	var unchecked []error
	for i := range c.versions {
		if refusal := c.sealedLink(i); refusal != nil {
			_ = g.refuseKey(refusal)
		}
		if s3c != nil {
			if err := g.plaintextLinkVerdict(ctx, i); err != nil {
				unchecked = append(unchecked, err)
			}
		}
	}
	return g.notes, errors.Join(append(g.refused, unchecked...)...)
}

// plaintextLinkVerdict is CheckManifestKeys's keyOver of chain version i,
// when its manifest is plaintext, was read, and builds on a version whose
// manifest is encrypted and was read: a HEAD of its manifest shows the key
// it is stored under. keyOver records the refusal, or the note; the error
// returned is a HEAD that failed.
func (g *ManifestStorageGuard) plaintextLinkVerdict(ctx context.Context, i int) error {
	v := g.chain.versions[i]
	j, ok := g.chain.index[v.parent]
	if v.src.Encrypted || v.src.Key == "" || v.parent == "" || !ok {
		return nil
	}
	if p := g.chain.versions[j]; !p.src.Encrypted || p.src.Key == "" {
		return nil
	}
	sm := &storedManifest{uploadID: v.id, found: true, location: "s3://" + v.src.Bucket + "/" + v.src.Key, src: v.src,
		pending: true}
	g.stat(ctx, sm)
	if sm.err != nil {
		return &keyUncheckedError{UploadID: v.id, Location: sm.location, Over: v.parent, Key: g.chain.versions[j].src.KeyID,
			Err: sm.err}
	}
	_, _ = g.keyOver(sm, v.parent)
	return nil
}

// keyUncheckedError is CheckManifestKeys's HEAD of upload UploadID's
// plaintext manifest, at Location, that failed (Err), so it wasn't judged
// against Key, the key the encrypted version it builds on, Over, is sealed
// under ("" when the read didn't learn it) (#2421 review 3). No
// --trust-manifest-key gets past it.
type keyUncheckedError struct {
	UploadID, Location, Over, Key string
	Err                           error
}

// Error says which manifest wasn't judged against which key, and why.
func (e *keyUncheckedError) Error() string {
	sealed := "is encrypted"
	if e.Key != "" {
		sealed = "is sealed under KMS key " + e.Key
	}
	return fmt.Sprintf("upload %s's plaintext manifest %s builds on upload %s, whose manifest %s, and couldn't be judged "+
		"against that key: %v. Nothing else shows it is the dataset's, so it is not trusted, and no --trust-manifest-key "+
		"gets past it: retry, or run with credentials that may read the manifest", e.UploadID, e.Location, e.Over, sealed,
		e.Err)
}

// Unwrap returns ErrManifestUnchecked and the HEAD's error.
func (e *keyUncheckedError) Unwrap() []error { return []error{ErrManifestUnchecked, e.Err} }

// CheckListedManifestKeys is CheckManifestKeys for manifests listed under a
// prefix rather than one chain, as the dataset commands list them: each
// version whose manifest is encrypted, and builds on a listed one whose
// manifest is encrypted too, must be sealed under that one's key, and with
// s3c each plaintext one that builds on a listed encrypted one is judged
// against its key. srcs holds the manifest object each was read from, by
// upload ID.
func CheckListedManifestKeys(ctx context.Context, s3c S3ObjectReader, manifests []*Manifest, srcs map[string]ManifestSource,
	trusted []string) (notes []string, err error) {
	c := &ReadChain{index: map[string]int{}}
	for _, m := range manifests {
		if m == nil {
			continue
		}
		c.index[m.UploadID] = len(c.versions)
		v := readVersion{id: m.UploadID, src: srcs[m.UploadID], parent: m.PreviousManifestID}
		if m.Encryption != nil {
			v.claim = m.Encryption.DataKMSKeyID
		}
		c.versions = append(c.versions, v)
	}
	return CheckManifestKeys(ctx, s3c, c, trusted)
}

// namedObjectKeys returns the keys of the data objects m names, as it records
// them: its chunks, then its files' objects. They are all a guard samples of
// a version's data. dataset prune relies on that: it judges a removed version
// by a copy that names only the chunks and files of it that it deletes (the
// #2657 review, round 4, finding 3), so a source sampled here must be left
// out of that copy too (TestNewReadChain_SamplesOnlyChunkAndFileKeys).
func namedObjectKeys(m *Manifest) []string {
	keys := make([]string, 0, len(m.Chunks)+len(m.Files))
	for i := range m.Chunks {
		if k := m.Chunks[i].S3Key; k != "" {
			keys = append(keys, k)
		}
	}
	for i := range m.Files {
		if k := m.Files[i].S3Key; k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// uploadOf returns the upload whose root (uploads/<id>/ below prefix, at the
// current or the legacy location, or where a release before v0.44.0 stored an
// upload to s3://b//p, #2132, or its sync one to s3://b//p/, #2545) holds
// key; ok is false for a key under no upload's root.
func uploadOf(prefix, key string) (id string, ok bool) {
	for _, base := range append(UploadsPrefixes(prefix), rootedUploadsPrefixes(prefix)...) {
		if rest, under := strings.CutPrefix(key, base); under {
			if id, _, found := strings.Cut(rest, "/"); found && id != "" {
				return id, true
			}
		}
	}
	return "", false
}

// ManifestStorageGuard is an S3Downloader over an upload's data that checks,
// as KMS-encrypted data is read, the manifests it was read through (#1560,
// #1615, #1618): a plaintext manifest that decides what is read must be
// stored under the KMS key of that data, as CargoShip has stored every
// manifest of such an upload since v0.44.0. See UnauthenticatedManifestError.
// Four checks, the first before any such data is served:
//
//   - Each plaintext version of the chain the read resolved (Chain), the HEAD
//     above all, is judged against the data it decides: the first of its own
//     data objects found (it looks for up to three it names under its own
//     root, uploads/<id>/, each where a read looks for it, its legacy and
//     prior keys too, #1105 and #1665, and stops at one S3 refuses the HEAD
//     of), or, when none
//     found is under a KMS key, the nearest older version's. Every genuine
//     version names data of its own except one that records only deletions;
//     a planted one may name none, to choose which of its ancestors' files a
//     read sees (#1615). A version none of whose objects is found, because
//     they are gone or S3 refuses the HEAD (as it does for a missing object
//     without s3:ListBucket), doesn't end the search; and when no data under
//     a KMS key is found below a version, the version is judged against each
//     object read under the root of one it couldn't see.
//   - Each data object is judged against the manifest of the version whose
//     root holds it. An object under no upload's root is judged against the
//     upload read.
//   - Each plaintext version that names a data object under another version's
//     root is judged against that object, unless it vouches for it (#1618): its
//     manifest is stored under the KMS key of its own data, a key only its
//     writer could use. A compacted version names its former ancestors'
//     objects, stored under the key they were written with.
//   - An object whose version has no manifest (prune deleted it after
//     compacting the version into a later one) is judged by the versions that
//     name it, as above, and against the upload read when none does. A
//     version that names no data of its own, as a deletion-only version
//     prune compacted, is judged by those objects, as by its own (#2495).
//
// A version whose manifest is encrypted is judged by the KMS key its envelope
// is sealed under, which the read recorded (ManifestSource.KeyID, #2300): the
// envelope shows that its writer could use that key, and only that. Anyone who
// may write to the bucket and seal a manifest under some key the reader may
// decrypt with can store one, so the key must be the dataset's. When the
// version it builds on has an encrypted manifest too, it must be that
// envelope's key, which takes no request. Otherwise it must be the key its own
// first data object found is stored under, and the key of the first evidence
// found at or below the version it builds on, as a plaintext version's data is
// looked for: an encrypted version's key, or data under a KMS key (data outside
// KMS there shows no key). Each data object a read reads through it, under its
// root or named by it under another version's, must be stored under it as
// well, its own first one included: not under another key, nor outside KMS
// (#2300 review), as anyone who may write to the bucket may store an object
// under SSE-S3. No CargoShip writer since v0.51.0 stores an encrypted
// version's data any other way: v0.43.0 stored every --kms-key-id upload's
// data under its key (#946), and v0.51.0 refused a resume that adds a key to
// an upload started without one (#1527). Prune, which alone names other
// versions' objects, refuses a dataset with an encrypted manifest. One whose
// key the read didn't learn is refused (ReadChain.sealedLink). One sealed under a key
// TrustKeys names is noted instead; nothing else (Trust included) turns such a
// refusal into a note. A key rotation (sync --kms-key-id K2 over versions
// sealed under K1) is that refusal until K2 is trusted: nothing in the bucket
// tells it from a planted version. AWS KMS's automatic rotation keeps the key,
// and its ARN. A refusal for data that, with the manifest of the version whose
// data it is, was stored before v0.44.0 is a note (refuseSealedData).
//
// A plaintext version that stores its own data under a KMS key is
// judged against that key, though its ancestors' data is under another: that
// is a key change between syncs, which sync allows. But one that builds on a
// version whose manifest is encrypted is judged against that version's data
// too, and no version vouches for an object of such a version (#2232): its own
// data under the key its manifest is stored under shows only that its writer
// could use some KMS key, as the AWS managed aws/s3 key lets anyone who may
// write to the bucket, and no CargoShip writer stores a plaintext version
// over an encrypted one. Without Chain the guard
// knows nothing of what the upload read names, so it judges that manifest
// against every data object read, and a chain whose key changed is refused.
//
// A plaintext manifest written before v0.44.0 was stored under the bucket's
// default encryption, so for one that old the guard can't tell, and notes it
// instead. Trust turns a refusal into a note too. The guard reads nothing more
// for data that isn't under a KMS key, unless a version of the chain has an
// encrypted manifest, and a few HEAD requests per version for data that is.
// Safe for concurrent use.
type ManifestStorageGuard struct {
	c              S3ObjectReader
	bucket, prefix string
	uploadID       string
	failReads      bool
	trust          bool
	trustKeys      []string // keys whose sealed manifests are trusted (#2300)
	since          time.Time
	chain          *ReadChain
	writerKeys     []string // the keys the writer stores the dataset under (WriterKeys, #2363)
	writerSeals    bool     // the writer seals the version it writes (WriterSeals, #2363 review 3)
	trustIn        string   // where the writer's trusted keys are listed (TrustListedIn, #2430 review)
	// keys resolves an alias a version's manifest records its data under
	// (AliasResolver), and aliases holds what each resolved to: its key, or
	// why it couldn't be (#2582 review round 2, B1; round 3, N2).
	keys    KeyDescriber
	aliases map[string]aliasResolution

	mu       sync.Mutex
	versions map[string]*storedManifest
	own      map[int]*ownData // what HEADs of each chain version's own data found
	// heads holds what headData found for each data object key, so a check
	// HEADs an object once (#2396 item 2): CheckChain judged a version's
	// object (ownOf), then again as one a newer version names under its root
	// (checkForeign).
	heads     map[string]headResult
	vouched   map[string]bool // whether each chain version vouches for what it names (#1618)
	judged    bool            // the chain was judged (#1615)
	chainErr  error           // what judging it refused
	chainErrs []error         // chainErr's refusals, each once (onceEach)
	writing   bool            // CheckChain is judging the chain, for a writer
	// deferred maps a chain version none of whose own data was seen to the
	// versions that are judged against its objects as they are read.
	deferred map[int][]int
	refused  []error
	notes    []string
	// oldData holds the note of each encrypted manifest's refusals for old
	// data under one key, so they are one note (noteOldData, #2396 item 2).
	oldData map[string]*oldDataGroup
	// prejudged holds what JudgeStored refused, by key (#2148).
	prejudged map[string]error

	// trustedPlaintext and trustedKeys record that Trust, and TrustKeys, let
	// a refusal through on this run (TrustUsed).
	trustedPlaintext, trustedKeys bool
	// trustedPlaintextIDs are the versions whose plaintext manifest Trust let
	// through on this run, in the order judged (TrustedPlaintext).
	trustedPlaintextIDs []string
}

// storedManifest is what the guard found for one version's manifest.
type storedManifest struct {
	uploadID  string
	found     bool
	encrypted bool
	location  string
	// src is the manifest object the read used, when the chain says which,
	// and pending is true until a HEAD has read how it is stored (#1615).
	src      ManifestSource
	pending  bool
	enc      ObjectEncryption
	written  time.Time
	err      error
	verdicts map[ObjectEncryption]error
	// failed is headFailed's verdict for err, a HEAD of the manifest that
	// failed, once failedDone: the version's, once, however many of its
	// objects are judged (#2404 review round 5, nit 3), or walks reach it
	// (round 6, I1).
	failed     error
	failedDone bool
	// over is its verdict against the data of the encrypted version it
	// builds on (overVerdict, #2232), once overDone; keyed, against the key
	// that version is sealed under (keyOver, #2421 review), once judged.
	over     error
	overDone bool
	keyed    *keyVerdict
	// sealed is, for an encrypted manifest, what judgeSealed found, once it
	// has judged it; link is its verdict against the encrypted version it
	// builds on, once linkDone (#2300).
	sealed   *walk
	link     error
	linkDone bool
	// dated is true once written has been read for an encrypted manifest
	// (storedBefore), and reads holds, for one, sealedVerdict's verdicts.
	dated bool
	reads map[sealedRead]error
	// claimed is judgeClaim's verdict on it, once claimDone (#2404 review
	// item 4), and storedOver refuseStoredOver's, once storedOverDone.
	// claimRefusal is what judgeClaim refused of it, the refusal or not
	// (--trust-plaintext-manifest notes it), for the walk of an encrypted
	// version above it (#2404 review 2).
	claimed        error
	claimDone      bool
	claimRefusal   *UnauthenticatedManifestError
	storedOver     error
	storedOverDone bool
	// refusals holds, for a plaintext manifest, what judge refused of it for
	// data stored as each encryption, the refusal or not
	// (--trust-plaintext-manifest notes it), for the walk of an encrypted
	// version above it (#2562).
	refusals map[ObjectEncryption]*UnauthenticatedManifestError
}

// ownData is what HEADs of a chain version's own data objects found: the
// first one found, or, when none was, the first one looked for.
type ownData struct {
	key    string
	found  bool
	enc    ObjectEncryption
	stored time.Time // when S3 stored the one found
	// denied is the HEAD S3 refused, which ended the search: the object may be
	// missing (S3 answers 403 for one without s3:ListBucket).
	denied error
	err    error // a HEAD that failed otherwise
	// missing holds each key looked for that S3 has no object at, nor at any
	// other key a read looks for it at (#2133).
	missing []string
}

// NewManifestStorageGuard returns the guard for reading the data of upload
// uploadID, whose manifests were read from bucket under prefix, through c.
func NewManifestStorageGuard(c S3ObjectReader, bucket, prefix, uploadID string) *ManifestStorageGuard {
	return &ManifestStorageGuard{c: c, bucket: bucket, prefix: prefix, uploadID: uploadID,
		since: kmsManifestsSince, versions: map[string]*storedManifest{}, own: map[int]*ownData{},
		heads: map[string]headResult{}, vouched: map[string]bool{}, deferred: map[int][]int{}}
}

// FailReads makes a read of data whose manifest is refused fail with the
// refusal, so restore writes nothing from it. Without it the read goes ahead
// and Err reports the refusal: verify --deep checks all of the data first.
func (g *ManifestStorageGuard) FailReads() *ManifestStorageGuard {
	g.failReads = true
	return g
}

// Trust makes a refusal of a plaintext manifest a note
// (--trust-plaintext-manifest). It doesn't touch the refusal of an encrypted
// one: see TrustKeys.
func (g *ManifestStorageGuard) Trust(trust bool) *ManifestStorageGuard {
	g.trust = trust
	return g
}

// TrustKeys makes the refusal of an encrypted manifest sealed under one of
// keys, KMS key ARNs, a note (--trust-manifest-key, #2300): the caller says
// each is a key of the dataset, as one is after a key rotation.
func (g *ManifestStorageGuard) TrustKeys(keys []string) *ManifestStorageGuard {
	g.trustKeys = append([]string(nil), keys...)
	return g
}

// WriterKeys tells CheckChain the KMS keys the writer stores the dataset
// under, its --kms-key-id (#2363): with them, each encrypted version the
// writer builds on must be sealed under one of keys or a key of TrustKeys
// (checkSealedKeys), for no request. Only someone who may use such a key can
// seal a version under it, and the operator names it as the dataset's. An
// alias names no key here (see encryption.SameKey), so a caller resolves one
// to the key it names first (encryption.ResolveKey), and gives the key first.
// #2582 review round 3, N1: the alias may follow the keys, as the writer is
// given it, so a plaintext version that records it is judged as recording
// the writer's own key (recordedKey), with no kms:DescribeKey. With one key
// before it, the alias names that key (writerAlias, #2727). A read doesn't
// take it: see TrustKeys.
func (g *ManifestStorageGuard) WriterKeys(keys []string) *ManifestStorageGuard {
	g.writerKeys = append([]string(nil), keys...)
	return g
}

// WriterSeals tells CheckChain, with WriterKeys, that the writer seals the
// version it writes under its key (--encrypt-manifest), so that version over
// a plaintext HEAD is judged as a read of it will judge it
// (checkKeysBelowPlaintext, #2363 review 3). A version with a plaintext
// manifest is judged by how it is stored instead.
func (g *ManifestStorageGuard) WriterSeals(seals bool) *ManifestStorageGuard {
	g.writerSeals = seals
	return g
}

// TrustListedIn names where the keys of TrustKeys are listed, for a writer's
// notes and refusals (#2430 review): a fleet agent run with a config trusts
// the keys its trust_manifest_keys lists, and refuses --trust-manifest-key.
// "" names --trust-manifest-key.
func (g *ManifestStorageGuard) TrustListedIn(where string) *ManifestStorageGuard {
	g.trustIn = where
	return g
}

// KeyDescriber resolves a KMS alias to the key it names now
// (kms:DescribeKey). *kms.Client is one.
type KeyDescriber interface {
	DescribeKey(ctx context.Context, in *kms.DescribeKeyInput, opts ...func(*kms.Options)) (*kms.DescribeKeyOutput, error)
}

// AliasResolver gives the guard k to resolve, once per alias, a KMS alias a
// version's manifest records its data under (`--kms-key-id alias/...`, as
// the docs give it), so a read and a writer judge the version by the key
// the alias names now, as for a key ARN (#2582 review round 2, B1). Without
// k, or when k can't resolve it, the guard notes the alias and judges the
// version as before: by its data's key alone.
func (g *ManifestStorageGuard) AliasResolver(k KeyDescriber) *ManifestStorageGuard {
	g.keys = k
	return g
}

// Chain tells the guard the chain of versions the read resolved (#1615), so
// it judges every plaintext version of it, and each version that names
// another version's data. c must be the chain of the upload the guard reads,
// built under its prefix; one that isn't is ignored, and the guard judges as
// it does without one.
func (g *ManifestStorageGuard) Chain(c *ReadChain) *ManifestStorageGuard {
	if c == nil || len(c.versions) == 0 || c.versions[0].id != g.uploadID || c.prefix != NormalizePrefix(g.prefix) {
		return g
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chain = c
	for _, v := range c.versions {
		if _, ok := g.versions[v.id]; ok || v.src.Key == "" {
			continue
		}
		g.versions[v.id] = &storedManifest{uploadID: v.id, found: true, encrypted: v.src.Encrypted,
			location: "s3://" + v.src.Bucket + "/" + v.src.Key, src: v.src, pending: !v.src.Encrypted,
			verdicts: map[ObjectEncryption]error{}}
	}
	return g
}

// GetObject reads the object, and checks the manifests that decided to read
// it when the object is under a KMS key, or when one of them is encrypted
// (checkSealed).
func (g *ManifestStorageGuard) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if rerr := g.prejudgedRefusal(aws.ToString(in.Key)); rerr != nil {
		return nil, rerr // #2148: judged by its HEAD, and not retrieved
	}
	out, err := g.c.GetObject(ctx, in, opts...)
	if err != nil {
		return out, err
	}
	enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	if rerr := g.readCheck(enc)(ctx, aws.ToString(in.Key), enc, aws.ToTime(out.LastModified)); rerr != nil && g.failReads {
		if out.Body != nil {
			_ = out.Body.Close()
		}
		return nil, rerr
	}
	return out, nil
}

// Err returns the refusals, nil when there were none.
func (g *ManifestStorageGuard) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return errors.Join(g.refused...)
}

// Notes returns what the guard couldn't prove but didn't refuse.
func (g *ManifestStorageGuard) Notes() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.notes...)
}

// TrustUsed reports whether the guard let a refusal through on request on
// this run, as its notes say: plaintext, a plaintext manifest's by Trust
// (--trust-plaintext-manifest); keys, an encrypted one's, or a key's, by
// TrustKeys (--trust-manifest-key, or the list TrustListedIn names). A
// flag's effect is per run (the #2614 review, round 4): what a writer stores
// over or from a manifest a read refuses is stored as that manifest is, so
// a later read refuses it too, and a writer refuses on a flag only what the
// flag let through, not every run it is passed to.
func (g *ManifestStorageGuard) TrustUsed() (plaintext, keys bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.trustedPlaintext, g.trustedKeys
}

// TrustedPlaintext returns the upload IDs of the versions whose plaintext
// manifest Trust (--trust-plaintext-manifest) let a refusal of through on
// this run, each once, newest first, as the chain lists them (the #2638
// review, round 7: in the order the guard judged them, which a version
// judged by an older one's data can change). What a writer stores from a
// chain such a version is in, as dataset prune stores the chain merged into
// one manifest, carries what that version records, and is stored as its
// manifest is, not under the chain's data's key (the #2638 review, round 5,
// B1).
func (g *ManifestStorageGuard) TrustedPlaintext() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	ids := append([]string(nil), g.trustedPlaintextIDs...)
	if g.chain == nil {
		return ids
	}
	at := func(id string) int {
		if i, ok := g.chain.index[id]; ok {
			return i
		}
		return len(g.chain.versions)
	}
	slices.SortStableFunc(ids, func(a, b string) int { return at(a) - at(b) })
	return ids
}

// trustedPlaintextOf records that Trust let upload id's plaintext manifest
// through (TrustedPlaintext).
func (g *ManifestStorageGuard) trustedPlaintextOf(id string) {
	if id != "" && !slices.Contains(g.trustedPlaintextIDs, id) {
		g.trustedPlaintextIDs = append(g.trustedPlaintextIDs, id)
	}
}

// CheckHead judges the manifest read, the newest version of the chain, as a
// read judges it before serving any data, but without reading data: the check
// verify makes without --deep (#1581, #1615). It HEADs the data objects the
// manifest decides (see ManifestStorageGuard): its own first ones, or when
// none found is under a KMS key, the nearest older version's. A plaintext
// manifest's object is HEADed when one is under a KMS key; when it names no
// data and records a KMS key for it (#2194); and, over a version whose
// manifest is encrypted, whatever its HEADs of data found: data under no KMS
// key at all (keyOverWalk, #2421 review), or data it didn't see, or a HEAD
// that failed (keyOverVerdict, #2464, below). An encrypted manifest's own
// takes no request. It returns the refusal a
// read would get, nil when there is none; Notes has what it couldn't prove.
// A HEAD of a data object that fails is returned as it is, not as a refusal:
// nothing shows how the data is stored. So, when no data at or below the
// manifest was found at all, is why the first object looked for wasn't: S3's
// refusal, or an error that wraps ErrDataObjectMissing when it isn't there.
// When data was found, it is the first HEAD S3 refused of a version whose
// data went unseen, a sealed version's own past a match below it too (#2559
// review round 2, M3), and nil when each was missing. A version below a
// sealed one whose data went unseen leaves that one unchecked (#2569). Missing names each
// object found missing, whatever CheckHead returns: when
// a newer version is refused for its data found outside KMS, the older
// versions' data is still HEADed as before (sampleRest, #2404 review round 8).
//
// #2464: a plaintext manifest over a version whose manifest is encrypted is
// judged by the key that version's envelope is sealed under (keyOver)
// whatever its HEADs of data found, which takes a HEAD of the manifest: data
// it decides that went unseen, missing or its HEAD refused, and, the #2491
// review, a HEAD that failed otherwise (a throttle, a 5xx, the network).
// dvc, list and info judge it by keyOver whatever its data
// (CheckManifestKeys); verify reported only what was missing, or that it
// couldn't check. A refusal is joined with that failure, which it returns
// too, in one join with the refusals and with each older version's failed
// HEAD (#2527 review, F1): verify lays out each part that isn't a refusal on
// a line of its own, and a failure in a join within the join was printed as
// part of the refusal. So is each HEAD that failed below a refusal
// (sampleRest, F3), which ended the walk with nothing said of it.
func (g *ManifestStorageGuard) CheckHead(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil {
		return errors.New("the guard was given no version chain to check")
	}
	w := g.judgeVersion(ctx, 0)
	below := []error{w.below} // #2527 review, F3: each HEAD below a refusal that failed
	if w.rest > 0 {
		// #2404 review round 8, R1: refused at data found outside KMS, it
		// still names what is missing below, as it did before.
		below = append(below, g.sampleRest(ctx, w.rest, w.restKey))
	}
	if w.verdict == nil && (w.lookup != nil || len(w.unseen) > 0) {
		// #2464: the walk ended on a HEAD that failed, or left data unseen,
		// without judging the HEAD's key (keyOverWalk). Judge it as
		// CheckManifestKeys does, by keyOver, beside what is missing, or the
		// failure. One whose manifest HEAD fails too is judged nil.
		w.verdict = g.keyOverVerdict(ctx, 0)
	}
	// #2300: and every older encrypted version against the encrypted
	// version it builds on, which takes no request; #2421 review: and every
	// older plaintext version that builds on an encrypted one against that
	// version's key, which takes a HEAD of its manifest.
	var links []error
	for i := 1; i < len(g.chain.versions); i++ {
		over, hidden, failed := g.sealedOverPlaintextVerdict(ctx, i)
		links = append(links, g.sealedLinkVerdict(ctx, i), g.keyOverVerdict(ctx, i), over, hidden)
		below = append(below, failed)
	}
	// #2541: and what the HEAD's walk left unchecked below, beside its
	// refusal, each a part of the one join (#2559 review, M1).
	parts := append([]error{w.verdict, w.hidden}, links...)
	if errors.Join(parts...) != nil {
		// #2491 review: both; #2527 review, F1: in one join; #2557: each
		// once.
		return errors.Join(distinctParts(append(append(parts, w.lookup), below...))...)
	}
	if errors.Join(below...) != nil {
		// Below a refusal trusted on request, as the walk's lookup was
		// before #2404, when it went on below it.
		return errors.Join(distinctParts(append([]error{w.lookup}, below...))...)
	}
	switch {
	case w.lookup != nil:
		return w.lookup
	case len(w.unseen) == 0:
		return nil
	case w.found:
		// #2559 review round 2, M3: data was found, a match below a sealed
		// version too, so what is missing is named by Missing, not here. A
		// HEAD S3 refused shows nothing of whether the object is there:
		// it is that version's "not checked", as when no data was found.
		for _, j := range w.unseen {
			if o := g.own[j]; o.denied != nil {
				return o.denied
			}
		}
		return nil
	}
	o := g.own[w.unseen[0]]
	if o.denied != nil {
		return o.denied
	}
	return fmt.Errorf("HEAD s3://%s/%s: %w", g.bucket, o.key, ErrDataObjectMissing)
}

// ErrDataStoredOver marks the failure to judge a version by its data because
// every data object of it the guard found is stored outside KMS, and S3 dates
// it after the version's manifest (#2397). Genuine data is stored before its
// manifest, so that object was copied or stored again outside KMS since, or
// stored over, and shows nothing of the key the version's data was stored
// under.
var ErrDataStoredOver = errors.New("its data was copied or re-stored outside KMS, or stored over, since its manifest " +
	"was written")

// refuseStoredOver is the refusal of chain version i when what showed how the
// data it decides is stored was stored over (lookup wraps ErrDataStoredOver,
// #2397): of the key its manifest is sealed under, when it is encrypted, as a
// read refuses it (judgeChain), or of its plaintext manifest. A refusal, not a
// check that couldn't run (#2404 review item 7): --trust-plaintext-manifest
// gets past it under a plaintext manifest, and --trust-manifest-key naming the
// key under an encrypted one.
func (g *ManifestStorageGuard) refuseStoredOver(ctx context.Context, i int, lookup error) error {
	v := g.chain.versions[i]
	sm := g.manifestOf(ctx, v.id)
	if sm.storedOverDone {
		return sm.storedOver
	}
	sm.storedOverDone = true
	if sm.encrypted {
		sm.storedOver = g.refuseKey(&ManifestKeyError{UploadID: v.id, Location: sm.location, Key: sm.src.KeyID, Err: lookup})
	} else {
		sm.storedOver = g.refuse(&UnauthenticatedManifestError{UploadID: v.id, Location: sm.location, Err: lookup})
	}
	return sm.storedOver
}

// failedWalk is the walk of chain version i when a HEAD of the data it
// decides found err (ownData.err): a lookup that failed, or, when what showed
// how that data is stored was stored over (ErrDataStoredOver), the version's
// refusal (refuseStoredOver). As a verdict, every check returns it as the
// refusal it is, a writer's check of an encrypted version too (#2404 review
// item 7): plain verify returned the lookup as it was, and reported the
// manifest's storage as not checked.
func (g *ManifestStorageGuard) failedWalk(ctx context.Context, i int, err error) walk {
	if errors.Is(err, ErrDataStoredOver) {
		return walk{verdict: g.refuseStoredOver(ctx, i, err)}
	}
	return walk{lookup: err}
}

// sealedOverPlaintextVerdict is CheckHead's verdict on chain version i when
// it is encrypted and builds on a plaintext version (#2396 item 3): judged as
// the HEAD is (judgeSealed), against its own data and the data at and below
// the version it builds on, as a read judges it. Its link judges nothing:
// someone who may seal under another key could plant it over a genuine
// plaintext version, and a HEAD sealed under that key over it, and plain
// verify passed both, which a restore refuses. A failed HEAD is returned as
// one is for the HEAD: nothing shows how the data is stored. nil for any
// other version, and for one whose key the read didn't learn, which its link
// refuses. Refused at data found outside KMS, it HEADs on below, as the
// HEAD's walk does (sampleRest), so Missing names what is missing there, and
// returns a HEAD there that failed as below (#2527 review, F3), for CheckHead
// to join beside the refusal, not within it. hidden is what its walk left
// unchecked below beside the refusal (#2541), apart from it too (#2559
// review, M1).
func (g *ManifestStorageGuard) sealedOverPlaintextVerdict(ctx context.Context, i int) (verdict, hidden, below error) {
	v := g.chain.versions[i]
	if _, ok := g.chain.index[v.parent]; !ok || v.parent == "" || !g.manifestOf(ctx, v.id).encrypted ||
		g.manifestOf(ctx, v.parent).encrypted {
		return nil, nil, nil
	}
	// #2493 review nit 1: one whose key the read didn't learn is judged by
	// its link (sealedLinkVerdict), and judgeSealed returns that refusal
	// again, which CheckHead's errors.Join would hold twice.
	if v.src.KeyID == "" {
		return nil, nil, nil
	}
	w := g.judgeVersion(ctx, i)
	below = w.below
	if w.rest > 0 {
		below = g.sampleRest(ctx, w.rest, w.restKey) // #2404 review round 8, R1, as for the HEAD
	}
	if w.verdict != nil {
		return w.verdict, w.hidden, below
	}
	return w.lookup, w.hidden, below
}

// ErrDataObjectMissing is wrapped by CheckHead's error when it found no data
// object and the first one it looked for isn't there: S3 answered not found,
// not a refusal, at its key and at every other key a read looks for it at
// (#2133).
var ErrDataObjectMissing = errors.New("the data object isn't there")

// Missing returns the keys of the data objects the guard's HEADs found
// missing: S3 answered not found at the key and at every other key a read
// looks for the object at (#2133), so a read of it fails. A HEAD S3 refused
// doesn't count. S3 refuses a HEAD of a missing object to a caller without
// s3:ListBucket, so the refusal doesn't show that the object is gone. The
// newest version's keys come first, each version's in the order they were
// looked for.
func (g *ManifestStorageGuard) Missing() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var keys []string
	for _, i := range slices.Sorted(maps.Keys(g.own)) {
		keys = append(keys, g.own[i].missing...)
	}
	return keys
}

// DataKey returns how the data the chain's newest version decides is
// stored, as the guard finds it (#2614): object, the first data object
// under a KMS key among the version's own, then each older version's, as
// judgeVersion looks for them, and enc, how S3 reported it stored. object is
// "" when none found is under a KMS key, and for a sealed version, whose key
// is its envelope's. err is a HEAD that failed, S3's refusal included, or
// data found stored over, before one was found: nothing shows the key then.
// It HEADs what CheckChain or CheckHead didn't.
//
// A writer that stores the chain again as one version, as dataset prune
// compacts one, stores it under that key, which a read judges it by: not
// under the key its manifest's content records, which whoever wrote that
// manifest chose. It HEADs object again for what enc doesn't hold, its
// Bucket Key setting.
func (g *ManifestStorageGuard) DataKey(ctx context.Context) (object string, enc ObjectEncryption, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil || len(g.chain.versions) == 0 || g.manifestOf(ctx, g.chain.versions[0].id).encrypted {
		return "", ObjectEncryption{}, nil
	}
	for j := range g.chain.versions {
		switch o := g.ownOf(ctx, j); {
		case o.err != nil:
			return "", ObjectEncryption{}, o.err
		case o.denied != nil && !o.found:
			return "", ObjectEncryption{}, o.denied
		case o.found && o.enc.KMS():
			return o.key, o.enc, nil
		}
	}
	return "", ObjectEncryption{}, nil
}

// VersionDataKey is how the own data of one version of a guard's chain is
// stored, as DataKey looks for it (DataKeys): ID, the version's upload ID;
// Object, the first of its data found under a KMS key, or, when none is,
// the first found; Enc, how S3 reported Object stored; Found, whether any
// of it was found; and Err, a HEAD that failed, S3's refusal included, or
// data found stored over, which shows no key. On Err, Object is the key
// looked for.
type VersionDataKey struct {
	ID, Object string
	Enc        ObjectEncryption
	Found      bool
	Err        error
}

// DataKeys returns how the own data of each version of the chain is
// stored, newest first, as DataKey looks for it: each key the chain's data
// is found under, where DataKey gives the first alone (the #2657 review,
// round 1, finding 1). After a change of key without --force, the newest
// version's data is under the new key and an older one's under the old. It
// is nil for a chain whose newest version is sealed, as DataKey's object is
// "" for one. It HEADs what CheckChain or CheckHead didn't.
func (g *ManifestStorageGuard) DataKeys(ctx context.Context) []VersionDataKey {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil || len(g.chain.versions) == 0 || g.manifestOf(ctx, g.chain.versions[0].id).encrypted {
		return nil
	}
	out := make([]VersionDataKey, 0, len(g.chain.versions))
	for j, v := range g.chain.versions {
		o := g.ownOf(ctx, j)
		d := VersionDataKey{ID: v.id, Object: o.key, Enc: o.enc, Found: o.found}
		switch {
		case o.err != nil:
			d.Err = o.err
		case o.denied != nil && !o.found:
			d.Err = o.denied
		}
		out = append(out, d)
	}
	return out
}

// CheckChain judges the chain as a read of all of its data would, but reads
// no data: the check sync makes of the versions it builds on (#1629). Each
// plaintext version is judged against the data it decides, as a read judges
// it before serving any, and one that names another version's data without
// vouching for it, against the first such object as well.
//
// A writer that may read its manifests but not its data, as a write-only
// fleet writer, can't see how the data is stored. When S3 denies a HEAD of
// it, or the data is gone, the version is judged by the key its manifest
// records its data under (data_kms_key_id) instead, or when it records none,
// the nearest older version's: CargoShip stores a manifest that records one
// under a KMS key, so one stored under none is refused. That can't tell one
// KMS key from another, as the data's own storage can. Below a version sealed
// over plaintext ones, or one this writer would seal, data shown gone is
// refused instead, whatever is trusted, as every read leaves a version
// sealed over it unchecked (#2569); a HEAD S3 refused is judged by the key
// the manifest records, with a note (#2573 review round 3, B1).
//
// #2363: each encrypted version is judged by the key it is sealed under: a
// writer skipped them, so it built each new version on one planted under
// another key it may decrypt with, and each inherited the planted version's
// deletions until a read refused the dataset. With WriterKeys, it must be
// sealed under one of them or a key of TrustKeys (checkSealedKeys). Without,
// for a writer given no key, each is judged by the version it builds on, as
// a read judges that link (ReadChain.sealedLink): such a writer's caller
// refuses it an encrypted version to build on (no weaker encryption).
//
// It returns the refusals, which wrap ErrManifestDowngrade, joined with a
// failure to read how an object is stored, which wraps ErrManifestUnchecked;
// nil when there is neither. Notes has what it couldn't prove. A HEAD request
// or two per plaintext version, and none for an encrypted one.
func (g *ManifestStorageGuard) CheckChain(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writing = true
	defer func() { g.writing = false }()
	if g.chain == nil {
		return fmt.Errorf("%w: the guard was given no version chain", ErrManifestUnchecked)
	}
	errs := g.checkSealedKeys(ctx)
	given := map[error]bool{}
	for i, v := range g.chain.versions {
		if g.manifestOf(ctx, v.id).encrypted {
			continue // checkSealedKeys judged it
		}
		w := g.judgeVersion(ctx, i)
		var foreign []error // checkForeign's verdicts, each apart (#2404 review round 7, M1)
		if w.lookup == nil && w.verdict == nil && v.foreign != "" && !g.vouches(ctx, v.id) {
			foreign, w.lookup = g.checkForeign(ctx, v.foreign)
		}
		switch {
		case len(foreign) > 0:
			for _, verdict := range foreign {
				errs = append(errs, forWriter(verdict, given))
			}
		case w.lookup != nil && isAccessDenied(w.lookup):
			errs = append(errs, forWriter(g.judgeClaim(ctx, i), given))
		case w.lookup != nil:
			errs = append(errs, fmt.Errorf("%w: upload %s: %w", ErrManifestUnchecked, v.id, w.lookup))
		case w.verdict == nil && len(w.unseen) > 0:
			// Some of the data it decides wasn't seen, and none found is under
			// a KMS key: it is gone, or S3 won't show it to this writer (a
			// write-only fleet writer, or one without s3:ListBucket). A read
			// would judge it against that data as it is read; sync reads none.
			errs = append(errs, forWriter(g.judgeClaim(ctx, i), given))
		default:
			errs = append(errs, forWriter(w.verdict, given))
		}
	}
	return joinOnce(errs)
}

// forWriter is err, a verdict on a version of the chain, as CheckChain gives
// it. A version whose manifest object's storage couldn't be read is
// unchecked, not refused, whatever the read made of it: a read refuses one
// whose HEAD failed as S3 or the network would fail it again, and leaves
// unchecked one that may not, in the words of a read, which reads no data
// through it until it is checked (#2404 review round 6, nit 1). A writer
// gives each as ErrManifestUnchecked, in its own: it reads no data. Data
// stored over (refuseStoredOver, #2397) is refused, as a read refuses it.
// given holds the verdicts given so: each is given once, however many walks
// of the versions above reach it, and nil after.
func forWriter(err error, given map[error]bool) error {
	var (
		unchecked *ManifestUncheckedError
		ue        *UnauthenticatedManifestError
		verdict   error
		id        string
		cause     error
	)
	switch {
	case errors.As(err, &unchecked):
		verdict, id, cause = unchecked, unchecked.UploadID, unchecked.Err
	case errors.As(err, &ue) && ue.Err != nil && !errors.Is(ue.Err, ErrDataStoredOver):
		verdict, id, cause = ue, ue.UploadID, ue.Err
	default:
		return err
	}
	if given[verdict] {
		return nil
	}
	given[verdict] = true
	return fmt.Errorf("%w: upload %s: %w", ErrManifestUnchecked, id, cause)
}

// distinctParts is parts, CheckHead's, without nil, and with each HEAD that
// failed once (#2557): ownOf keeps what it found of each version, so two
// walks that stop at the same version return the same failed HEAD, and
// verify printed it twice. A failure that a version left unchecked for it
// says already (ManifestUncheckedError's Err) goes too. A refusal that names
// it doesn't drop it: verify prints it on a line of its own after the
// refusal (#2527 review, F1). Parts are compared by identity, and only where
// their values are comparable (sameError).
func distinctParts(parts []error) []error {
	var out []error
	for _, p := range parts {
		if p != nil && !slices.ContainsFunc(out, func(q error) bool { return sameError(p, q) }) {
			out = append(out, p)
		}
	}
	// #2590 review, n2: what to drop is decided over out as it is, before
	// any of it is dropped.
	wrapped := make([]bool, len(out))
	for i, p := range out {
		wrapped[i] = slices.ContainsFunc(out, func(q error) bool {
			ue, ok := q.(*ManifestUncheckedError)
			return ok && q != p && sameError(ue.Err, p)
		})
	}
	var kept []error
	for i, p := range out {
		if !wrapped[i] {
			kept = append(kept, p)
		}
	}
	return kept
}

// sameError reports whether a and b are the same error value: of one type,
// both comparable, and equal. #2590 review, n1: comparable by their values,
// not their type, as == panics on two values of a comparable struct type
// whose interface fields hold values of one type that isn't.
func sameError(a, b error) bool {
	if a == nil || b == nil || reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// joinOnce is errors.Join of errs, with each refusal once (onceEach).
func joinOnce(errs []error) error {
	return errors.Join(onceEach(errs)...)
}

// onceEach is errs without nil, with each refusal once: the walk of every
// version above a version claimVerdict refuses returns that refusal (#2404
// review item 4), and a read judges a version whose manifest's HEAD failed
// both as the chain and as the manifest that decided the object (round 6,
// nit 2).
func onceEach(errs []error) []error {
	seen := map[error]bool{}
	var out []error
	for _, err := range errs {
		switch err.(type) {
		case nil:
			continue
		case *UnauthenticatedManifestError, *ManifestKeyError, *ManifestUncheckedError:
			if seen[err] {
				continue
			}
			seen[err] = true
		}
		out = append(out, err)
	}
	return out
}

// checkSealedKeys is CheckChain's judgement of the encrypted versions of the
// chain, for no request (#2363 review 2). It returns the refusals, nil for
// none, and adds a note of each key TrustKeys names that one is sealed
// under.
//
// With WriterKeys, a writer builds only on versions sealed under one of them
// or a key of TrustKeys. A version sealed under any other key is refused,
// whatever its data: anyone who may seal a manifest under a key may store
// data under it too, so data under a version's key showed only what its
// envelope does, and a writer built on a planted version that named data it
// had stored under its own key, or on the writer's own versions above one.
// A read refuses the link from a version sealed under the writer's key to
// one sealed under another key, and the writer would create that link over
// a HEAD sealed under another key. So after a move to a new key, a writer
// under it needs the old key trusted while a version sealed under the old
// one is in the chain it builds on, as each read of the dataset does; a full
// version under the new key builds on none. One refusal is made for each key
// refused, of the newest version sealed under it, and one note for each key
// trusted.
//
// Without WriterKeys, each version is judged against the version it builds
// on, as a read judges that link (ReadChain.sealedLink). Either way a version
// read without learning the key it is sealed under is refused, whatever is
// trusted.
func (g *ManifestStorageGuard) checkSealedKeys(ctx context.Context) []error {
	var errs []error
	if len(g.writerKeys) == 0 {
		for i := range g.chain.versions {
			if v := g.chain.versions[i]; v.src.Encrypted && g.manifestOf(ctx, v.id).encrypted {
				if err := g.sealedLinkVerdict(ctx, i); err != nil {
					errs = append(errs, err)
				}
			}
		}
		return errs
	}
	type sealed struct {
		key     string
		ids     []string
		flag    string // the key of TrustKeys that trusts it, when one does
		refusal *ManifestKeyError
	}
	var keys []*sealed
	over, overKey := "", g.writerKeys[0]
	for i, v := range g.chain.versions {
		if !v.src.Encrypted {
			over, overKey = v.id, ""
			continue
		}
		key := v.src.KeyID
		if key == "" {
			if refusal := g.chain.sealedLink(i); refusal != nil {
				refusal.TrustIn = g.trustIn
				g.refused = append(g.refused, refusal) // no key to trust
				errs = append(errs, refusal)
			}
			over, overKey = v.id, ""
			continue
		}
		if !g.writerKey(key) {
			at := slices.IndexFunc(keys, func(s *sealed) bool { return encryption.SameKey(s.key, key) })
			if at < 0 {
				s := &sealed{key: key, flag: g.trustedKey(key)}
				if s.flag == "" {
					s.refusal = &ManifestKeyError{UploadID: v.id, Location: "s3://" + v.src.Bucket + "/" + v.src.Key, Key: key,
						Want: overKey, Writer: g.writerKeys[0], Over: over, TrustIn: g.trustIn}
				}
				keys, at = append(keys, s), len(keys)
			} else if keys[at].refusal != nil {
				keys[at].refusal.More++
			}
			keys[at].ids = append(keys[at].ids, v.id)
		}
		over, overKey = v.id, key
	}
	for _, s := range keys {
		if s.refusal != nil {
			g.refused = append(g.refused, s.refusal)
			errs = append(errs, s.refusal)
			continue
		}
		which := fmt.Sprintf("upload %s's encrypted manifest is", s.ids[0])
		if len(s.ids) > 1 {
			which = fmt.Sprintf("the encrypted manifests of %d versions this writer builds on, the newest upload %s, are",
				len(s.ids), s.ids[0])
		}
		g.trustedKeys = true
		g.notes = append(g.notes, fmt.Sprintf("trusted on request (%s): %s sealed under KMS key %s, not this writer's "+
			"own key %s", g.trustedBy(s.flag), which, s.key, g.writerKeys[0]))
	}
	return append(errs, g.checkKeysBelowPlaintext(ctx, func(key string) bool {
		return slices.ContainsFunc(keys, func(s *sealed) bool { return s.refusal != nil && encryption.SameKey(s.key, key) })
	})...)
}

// checkKeysBelowPlaintext is checkSealedKeys's judgement, with WriterKeys,
// of each encrypted version that builds on a plaintext one, and, with
// WriterSeals, of the version the writer would seal over a plaintext HEAD
// (#2363 review 3). A read judges such a version by the key of each data
// under a KMS key at or below the plaintext version, down to an encrypted
// version (#2515), and refuses it when one is another key than the one it is
// sealed under (sealedWalk): anyone who may write to the bucket can store a
// plaintext manifest, and the data it names under a key they may use, the
// account's aws/s3 key among them, in place of a version. So a writer refuses
// each such key unless it is its own or a key of TrustKeys, as for a key a
// version is sealed under, and notes a trusted one, each once. A version
// whose own key was refused (refused) isn't judged again, nor is one whose
// key the read didn't learn. The data's storage is what the plaintext
// versions' own checks read (ownOf), so it takes no request of its own but
// to date data under another key, which a read accepts when it and its
// version were stored before v0.44.0.
func (g *ManifestStorageGuard) checkKeysBelowPlaintext(ctx context.Context, refused func(key string) bool) []error {
	var errs []error
	var judged []string // the keys refused or noted
	keyless := false    // data under no key ID was refused
	judgeKey := func(e keyBelow, over, overKey string) {
		switch {
		case e.unshown != nil:
			// #2585 review round 2, R2-B1: shown by nothing, its own key
			// too, as a read of what it seals over it takes it.
		case e.key == "": // #2402 review 5: SSE-KMS under no key ID, which a read refuses and no trust names
			if keyless {
				return
			}
			keyless = true
		case g.writerKey(e.key) || encryption.SameKey(e.key, overKey) || refused(e.key):
			return
		case slices.ContainsFunc(judged, func(k string) bool { return encryption.SameKey(k, e.key) }):
			return
		default:
			judged = append(judged, e.key)
		}
		pm := g.manifestOf(ctx, e.below)
		if flag := g.trustedKey(e.key); flag != "" && e.unshown != nil {
			g.trustedKeys = true
			g.notes = append(g.notes, fmt.Sprintf("trusted on request (%s): %v", g.trustedBy(flag), e.unshown))
			return
		}
		if flag := g.trustedKey(e.key); flag != "" {
			what := fmt.Sprintf("the data of upload %s, %s, a plaintext version this writer builds on, is stored under "+
				"KMS key %s", e.below, e.object, e.key)
			if e.found != "" {
				what = fmt.Sprintf("the data of upload %s, %s, a plaintext version this writer builds on, is stored under "+
					"KMS key %s, %s%s", e.below, e.object, e.found, recordedKeyWhy, recordedName(e.key, e.alias)) // #2575
			}
			if e.denied {
				what = fmt.Sprintf("upload %s, a plaintext version this writer builds on, whose data this writer may not "+
					"read (S3 refused the HEAD of %s), records its data under KMS key %s", e.below, e.object,
					recordedName(e.key, e.alias))
			}
			g.trustedKeys = true
			g.notes = append(g.notes, fmt.Sprintf("trusted on request (%s): %s, not this writer's own key %s",
				g.trustedBy(flag), what, g.writerKeys[0]))
			return
		}
		refusal := &ManifestKeyError{UploadID: e.below, Location: pm.location, Key: e.key, Want: overKey, DataKey: e.object,
			DataUploadID: e.below, Writer: g.writerKeys[0], Over: over, TrustIn: g.trustIn, Found: e.found,
			Denied: e.denied, RecordedAs: e.alias, Err: e.unshown, Beside: e.beside, BesideKey: e.besideKey,
			BesideRecorded: e.besideRecorded, BesideRecordedAs: e.besideRecordedAs}
		g.refused = append(g.refused, refusal)
		errs = append(errs, refusal)
	}
	judge := func(from int, over, overKey string) {
		found, err := g.keysBelowPlaintext(ctx, from, overKey)
		for _, e := range found {
			judgeKey(e, over, overKey)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	for i, v := range g.chain.versions {
		switch {
		case i == 0 && !v.src.Encrypted:
			if g.writerSeals {
				judge(0, "", g.writerKeys[0]) // the version the writer would seal over it
			}
		case !v.src.Encrypted || v.src.KeyID == "" || refused(v.src.KeyID):
		default:
			if j, ok := g.chain.index[v.parent]; ok && v.parent != "" && !g.chain.versions[j].src.Encrypted {
				judge(j, v.id, v.src.KeyID)
			}
		}
	}
	return errs
}

// keyBelow is data under a KMS key that keysBelowPlaintext found: its key,
// "" when S3 names none, the object, and the version whose data it is.
// denied is set when S3 refused this writer the HEAD of that version's data
// (403), and key is the one its manifest records (#2573 review round 3, B1),
// object the first looked for.
type keyBelow struct {
	key, object, below string
	// found is, when key is the key below's manifest records for its data,
	// the other key object is stored under (#2575).
	found  string
	denied bool
	// alias is the alias the manifest records key as, when it records one
	// (#2582 review round 2, B1).
	alias string
	// unshown is why the data, under key, shows no key, as a read's walk
	// takes it (aliasUnshown, #2585 review round 2, R2-B1): it is judged even
	// when key is this writer's own, and passes only trusted.
	unshown error
	// beside is, for data of a version another of whose sampled objects the
	// walk judges it by, that object, stored under besideKey (#2586), and
	// besideRecorded the key the version's manifest records, as
	// besideRecordedAs when that is an alias (#2598 review, M2).
	beside, besideKey                string
	besideRecorded, besideRecordedAs string
}

// keysBelowPlaintext returns the data under a KMS key at or below chain
// version from, a plaintext version, that a read's walk below a version
// sealed under overKey over it judges (sealedWalk): the first object of each
// version's data found under a KMS key, down to the first encrypted version,
// whose key checkSealedKeys judges. Each key there must be the sealed one
// (#2515), not the first only. Data outside KMS shows none, nor data that S3
// doesn't show. Data S3 reports stored with SSE-KMS under no key ID is
// returned with key "" (#2402 review 5): a read refuses it. Nor does data
// under another key than overKey that, with its version's manifest, was
// stored before v0.44.0, as releases before v0.43.0 stored a --kms-key-id
// upload's data under the bucket's default key (#946): that is noted, and
// the walk goes on below it. A HEAD that fails below data it found or noted
// is err, as it is a read's; above it, the version's own check reports it.
// Either way, and past data stored over, which is err too, the walk goes on
// below (#2541): neither shows a key, and a key below is judged. So it does
// past a deletion-only version whose manifest is stored under overKey, which
// a read's walk takes as data under it (rotatedTo): that shows the key it is
// stored under, not that a key below is that one. A version none of whose
// data was seen, as its objects looked for are missing, is err too, whatever
// is trusted (#2569): a read leaves a version sealed over it unchecked, so a
// version this writer seals over it, or builds on above one sealed over it,
// would be refused by every read. #2559 judged it by the key its manifest
// records, which passed one recording the writer's key, or none, and which
// whoever deleted its objects could store again to record theirs. #2573
// review round 3, B1: when S3 refused this writer the HEAD (403) and showed
// none missing, it is judged by the key its manifest records, as before,
// with a note. S3 refuses a write-only fleet writer, which may read its
// manifests but no data (#613), each HEAD of data, so refusing it refused
// every such writer that seals over its own plaintext dataset, on every
// cycle. A writer that can't see the data accepts that limit (CheckChain):
// a read that may see it checks it, and refuses a version sealed over it
// when it isn't there.
func (g *ManifestStorageGuard) keysBelowPlaintext(ctx context.Context, from int, overKey string) ([]keyBelow, error) {
	var found []keyBelow
	var failed error // #2541: the first data whose key wasn't shown, which no trust flag gets past
	past := false    // past data a read judges or notes, which the plaintext version's own check doesn't go below
	// old reports whether data o of chain version k is under another key than
	// overKey and, with its version's manifest, was stored before v0.44.0
	// (#946), which noteOld notes in place of judging its key.
	old := func(k int, o *ownData) bool {
		return !encryption.SameKey(o.enc.KMSKeyID, overKey) && g.before(o.stored) &&
			g.storedBefore(ctx, g.manifestOf(ctx, g.chain.versions[k].id))
	}
	noteOld := func(k int, o *ownData) {
		id := g.chain.versions[k].id
		g.notes = append(g.notes, fmt.Sprintf("the data of upload %s, %s, a plaintext version this writer builds on, "+
			"is stored %s, not under %s. That data and upload %s's manifest were stored before v0.44.0 (the "+
			"manifest on %s); releases before v0.43.0 stored a --kms-key-id upload's data under the bucket's default "+
			"encryption, so that data's key doesn't show whose the version is", id, o.key, dataKeyName(o.enc.KMSKeyID),
			overKey, id, g.manifestOf(ctx, id).written.UTC().Format(time.DateOnly)))
	}
	// othersBelow is #2586: each other key the samples of chain version k,
	// whose data o was found under a KMS key, are under (otherKeysOf), as a
	// read's walk judges it.
	othersBelow := func(k int, o *ownData) {
		v := g.chain.versions[k]
		others, err := g.otherKeysOf(ctx, k, o)
		switch {
		case err == nil || failed != nil:
		case errors.Is(err, ErrDataOutsideRecordedKey):
			// #2598 review, M1: #2582's B2, as for the version's first sample.
			failed = fmt.Errorf("%w: upload %s: %w. A version sealed over plaintext ones is judged, as a read "+
				"judges it, by the key of each data under a KMS key below it, and nothing shows the key of this "+
				"data: no key trusted names it, so no flag gets past this, and every read refuses a version "+
				"sealed over it. %s", ErrManifestUnchecked, v.id, err, storeAgainWay(v.id, v.claim, g.trustIn))
		default:
			failed = fmt.Errorf("%w: upload %s: %w. A version sealed over plaintext ones is judged, as a read judges "+
				"it, by the key of each data under a KMS key below it, and nothing shows the key of this data: no key "+
				"trusted names it, so no flag gets past this", ErrManifestUnchecked, v.id, err)
		}
		recorded, alias, _ := g.recordedKey(ctx, k) // #2598 review, M2
		for n := range others {
			switch x := &others[n]; {
			case encryption.SameKey(x.enc.KMSKeyID, overKey):
			case old(k, x):
				noteOld(k, x)
			default:
				found = append(found, keyBelow{key: x.enc.KMSKeyID, object: x.key, below: v.id,
					beside: o.key, besideKey: o.enc.KMSKeyID, besideRecorded: recorded, besideRecordedAs: alias})
			}
		}
	}
	for k := from; k < len(g.chain.versions); k++ {
		v := g.chain.versions[k]
		if v.src.Encrypted {
			return found, failed // checkSealedKeys judges the key it is sealed under
		}
		switch o := g.ownOf(ctx, k); {
		case o.err != nil:
			// #2541: and on below it, as a read's walk goes on. Above data it
			// found or noted, the version's own check (judgeVersion) refuses a
			// HEAD that failed, whatever is trusted, but not data stored over,
			// which --trust-plaintext-manifest gets past: that showed no key of
			// the version, nor did the walk below it.
			if failed == nil && (past || errors.Is(o.err, ErrDataStoredOver)) {
				failed = fmt.Errorf("%w: upload %s: %w. A version sealed over plaintext ones is judged, as a read judges "+
					"it, by the key of each data under a KMS key below it, and nothing shows the key of this data: no key "+
					"trusted names it, so no flag gets past this", ErrManifestUnchecked, v.id, o.err)
			}
		case !o.found && o.key != "" && o.denied != nil && len(o.missing) == 0:
			// #2573 review round 3, B1: and on below it, as for data found.
			// Review round 4, nit a: both causes of a 403, as unseenOf.
			note := fmt.Sprintf("this writer couldn't check the data of upload %s, a plaintext version it builds on: S3 "+
				"refused the HEAD of %s (S3 answers 403 for each HEAD of data a write-only writer makes, and for a "+
				"missing object to one without s3:ListBucket), so the version is judged by the key its manifest records "+
				"(%s). A read of the dataset that may read its data checks it: one through a version sealed over it is "+
				"refused if that data isn't there", v.id, o.key, recordedKeyName(v.claim))
			if !slices.Contains(g.notes, note) {
				g.notes = append(g.notes, note)
			}
			// #2582 review round 2, B1: an alias by the key it names now,
			// as for data found; one that can't be resolved as before.
			// Round 3, N1: the writer's own key as it is given, an alias
			// included, is its own (recordedKey).
			key, alias, err := g.recordedKey(ctx, k)
			if err != nil {
				if failed == nil {
					failed = g.aliasUnchecked(v.id, err)
				}
				past = true
				continue
			}
			if key == "" {
				key, alias = v.claim, ""
			}
			if key != "" && !encryption.SameKey(key, overKey) {
				found = append(found, keyBelow{key: key, alias: alias, object: o.key, below: v.id, denied: true})
			}
			past = true
		case !o.found && o.key != "":
			// #2569: and on below it.
			if failed == nil {
				way := fullVersionWays
				if g.trustIn != "" {
					way = fleetFullVersionWay
				}
				failed = fmt.Errorf("%w: upload %s: its data wasn't seen (%s). A version sealed over plaintext ones is "+
					"judged, as a read judges it, by the key of each data under a KMS key below it, and nothing shows the "+
					"key of this data: no key trusted names it, so no flag gets past this, and every read refuses a "+
					"version sealed over it. If you deleted or lost them, store upload %s's missing data objects again, "+
					"%s, or write a full version, which builds on none %s",
					ErrManifestUnchecked, v.id, g.unseenOf(o).Error(), v.id, underRecorded(v.claim), way)
			}
			past = true
		case o.found && !o.enc.KMS():
			// #2582 review round 2, B2: and on below it, as a read's walk
			// goes on.
			if why := g.outsideRecorded(ctx, k, o); why != nil {
				if failed == nil {
					failed = fmt.Errorf("%w: upload %s: %w. A version sealed over plaintext ones is judged, as a read "+
						"judges it, by the key of each data under a KMS key below it, and nothing shows the key of this "+
						"data: no key trusted names it, so no flag gets past this, and every read refuses a version "+
						"sealed over it. %s", ErrManifestUnchecked, v.id, why, storeAgainWay(v.id, v.claim, g.trustIn))
				}
				past = true
			}
		case !o.found || !o.enc.KMS():
		case old(k, o):
			noteOld(k, o)
			past = true
			othersBelow(k, o)
		default:
			found = append(found, keyBelow{key: o.enc.KMSKeyID, object: o.key, below: v.id})
			switch recorded, alias, differs, err := g.recordedKeyDiffers(ctx, k, g.manifestOf(ctx, v.id), o); {
			case err != nil && failed == nil:
				failed = g.aliasUnchecked(v.id, err) // #2582 review round 3, N2
			case err == nil && differs:
				// #2575: and the key its manifest records, as a read judges
				// it.
				found = append(found, keyBelow{key: recorded, alias: alias, object: o.key, below: v.id,
					found: o.enc.KMSKeyID})
			case err == nil && recorded == "" && alias != "":
				// #2585 review round 2, R2-B1: as a read's walk takes it.
				why, serr := g.aliasUnshown(ctx, k, alias, o)
				switch {
				case serr != nil && failed == nil:
					failed = fmt.Errorf("%w: upload %s: %w. A version sealed over plaintext ones is judged, as a read "+
						"judges it, by the key of each data under a KMS key below it, and this HEAD of its manifest shows "+
						"nothing of it: run the command again", ErrManifestUnchecked, v.id, serr)
				case why != nil:
					found[len(found)-1].unshown = why
				}
			}
			past = true
			othersBelow(k, o)
		}
	}
	return found, failed
}

// aliasUnchecked is a writer's failure to judge upload id, whose manifest
// records an alias that couldn't be resolved, err, an AliasUnresolvedError
// (#2582 review round 3, N2; round 4, R3-N1): a read leaves a version sealed
// over it unchecked so too.
func (g *ManifestStorageGuard) aliasUnchecked(id string, err error) error {
	why, after := "That is a failure KMS or the network may not repeat. ", ": run the command again"
	if aliasRepeats(err) {
		way := fullVersionWays
		if g.trustIn != "" {
			way = fleetFullVersionWay
		}
		why = ""
		after = ". " + aliasRepeatsWay("writer", way, err)
	}
	return fmt.Errorf("%w: upload %s: %w. %sA version sealed over plaintext ones is judged, as a read judges it, by "+
		"the key each version below records as well as by the key its data is under, and an alias by the key it names "+
		"now, so nothing is built on it until the alias is resolved%s", ErrManifestUnchecked, id, err, why, after)
}

// aliasRepeatsWay is the way past err, an alias kms:DescribeKey failed to
// resolve for this who ("reader" or "writer") for a reason a retry gets
// again (#2582 review round 4, R3-N1), way the way it writes a full version
// (fullVersionWays). #2585 review round 2, R4-n1: the fault may be the alias
// its manifest records (an invalid ARN, a ValidationException, an answer that
// names no key ARN), which no fix of the reader's gets past either, so a
// reader's way out names the full version too. R4-n2: a cancelled request
// isn't one a retry gets again, nor is it the alias's fault, so it is said
// so, and the version stays unchecked.
func aliasRepeatsWay(who, way string, err error) string {
	if errors.Is(err, context.Canceled) {
		return "The request was cancelled"
	}
	return "Running the command again fails the same way until what that failure names is fixed: this " + who +
		"'s credentials, its KMS endpoint or region, or the alias its manifest records. If no one can resolve the " +
		"alias, write a full version, which builds on none " + way
}

// writerKey reports whether key is one of WriterKeys.
func (g *ManifestStorageGuard) writerKey(key string) bool {
	return slices.ContainsFunc(g.writerKeys, func(k string) bool { return encryption.SameKey(k, key) })
}

// checkForeign judges, for CheckChain, the manifests that decide data object
// key, which a version names under another version's root: verdicts are
// their refusals, each once, apart (#2404 review round 7, M1: one of them
// left unchecked hid the others in a join), and lookup a HEAD of the object
// that failed. An object that isn't there (at its key or any other a read
// looks for it at, #1105, #1665), or isn't under a KMS key, decides nothing
// here.
func (g *ManifestStorageGuard) checkForeign(ctx context.Context, key string) (verdicts []error, lookup error) {
	at, out, err := g.headData(ctx, key)
	switch {
	case isNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	if !enc.KMS() {
		return nil, nil
	}
	return onceEach(g.checkObject(ctx, at, enc, aws.ToTime(out.LastModified))), nil
}

// judgeClaim judges chain version i by the KMS key its manifest records its
// data under, for a writer that can't see the data it decides (CheckChain,
// #1629). A version that records none is judged by the key the nearest older
// version records, as the data it decides is that version's: a manifest
// planted to name no data records none (#1634 review). A manifest stored
// under a KMS key isn't refused, unless it builds on a version whose manifest
// is encrypted and is stored under another key than that version records
// (claimOver, #2232); nor is one when no version at or below it records a
// key. It judges each version once (#2404 review item 4: claimVerdict judges
// one for the walks of every version above it too).
func (g *ManifestStorageGuard) judgeClaim(ctx context.Context, i int) error {
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	if !sm.claimDone {
		sm.claimDone = true
		sm.claimed = g.judgeClaimOnce(ctx, i)
	}
	return sm.claimed
}

// judgeClaimOnce is judgeClaim's judgement of chain version i.
func (g *ManifestStorageGuard) judgeClaimOnce(ctx context.Context, i int) error {
	v := g.chain.versions[i]
	claim, claimer := g.claimAt(i)
	if claim == "" {
		return nil
	}
	sm := g.manifestOf(ctx, v.id)
	g.stat(ctx, sm)
	switch {
	case sm.err != nil:
		// #2404 review round 6, I1: a read judges it from its walks
		// (claimVerdict), and by Err, so it is recorded as judge records
		// it, and cleared by the flag that clears a refusal of the version.
		// A writer gives it as ErrManifestUnchecked (forWriter).
		return g.headFailed(sm, &UnauthenticatedManifestError{UploadID: v.id, Location: sm.location, Err: sm.err})
	case !sm.found:
		sm.claimRefusal = &UnauthenticatedManifestError{UploadID: v.id, Location: sm.location,
			Err: errors.New("no manifest object for it was found")}
		return g.refuse(sm.claimRefusal)
	case sm.enc.KMS():
		// Stored under a KMS key, which takes the right to use one, but not
		// the dataset's when it builds on an encrypted version (#2232).
		return g.claimOver(ctx, sm)
	}
	claimed := ObjectEncryption{Algorithm: string(types.ServerSideEncryptionAwsKms), KMSKeyID: claim}
	refusal := &UnauthenticatedManifestError{UploadID: v.id, Location: sm.location, Manifest: sm.enc,
		Data: claimed, Claimed: true}
	if claimer != v.id {
		refusal.DataUploadID = claimer
	}
	if sm.written.Before(g.since) {
		g.notes = append(g.notes, fmt.Sprintf("%s. It was written on %s, before v0.44.0, when CargoShip stored the "+
			"manifest of a --kms-key-id upload that way, so nothing shows whether it replaced an encrypted manifest",
			refusal.claimed(), sm.written.UTC().Format(time.DateOnly)))
		return nil
	}
	sm.claimRefusal = refusal
	return g.refuse(refusal)
}

// claimVerdict judges chain version i, whose plaintext manifest records the
// KMS key its data is stored under and whose data was found outside KMS, by
// how its manifest is stored (judgeClaim), once (#2404 review item 4). Data
// outside KMS shows no key, so the walk goes on below it. Someone who stored
// junk over its first object, and its manifest again after it, so the junk
// predates the manifest (storedOver), erased the evidence of its key that
// way, and a version planted over it was accepted by plain verify and the
// writers. Such a manifest is stored outside KMS since v0.44.0 while it
// records a key, which judgeClaim refuses. Nil for a version that records no
// key, and for a manifest the read dated before v0.44.0, which is read as
// before. refused is what judgeClaim refused, also when Trust noted it
// instead (#2404 review 2: the walk of an encrypted version above it refuses
// that version's key for it). lookup is the HEAD of its manifest object that
// failed, when it did: then nothing showed how the manifest is stored, nor so
// the key, also when Trust noted it instead (#2404 review round 6, I1).
func (g *ManifestStorageGuard) claimVerdict(ctx context.Context, i int) (refused *UnauthenticatedManifestError,
	lookup, verdict error) {
	v := g.chain.versions[i]
	if v.claim == "" {
		return nil, nil, nil
	}
	sm := g.manifestOf(ctx, v.id)
	if sm.encrypted || g.before(sm.src.Stored) {
		// An encrypted one's data outside KMS is judged against its key
		// (sealedVerdict).
		return nil, nil, nil
	}
	verdict = g.judgeClaim(ctx, i)
	return sm.claimRefusal, sm.err, verdict
}

// claimAt returns the KMS key the nearest chain version at or below i records
// its data under, and that version; "" when none does.
func (g *ManifestStorageGuard) claimAt(i int) (claim, claimer string) {
	for j := i; j < len(g.chain.versions) && claim == ""; j++ {
		claim, claimer = g.chain.versions[j].claim, g.chain.versions[j].id
	}
	return claim, claimer
}

// claimOver is judgeClaim's #2232 check of a chain version whose plaintext
// manifest sm is stored under a KMS key, when it builds on a version whose
// manifest is encrypted: sm must be stored under the key that version
// records (or, when it records none, the nearest older one), which its
// envelope authenticates, as overVerdict judges it against that version's
// data. The recorded key is compared with the key sm's HEAD reports as one
// key, not as a string (recordsKey, #2727): S3 reports a key ARN, and
// --kms-key-id records a key ID as it was given. A key recorded as an alias
// names no key a HEAD reports, but a writer's own, which it resolved, so
// such a manifest is refused then too: no CargoShip writer has stored one
// since v0.52.0, and one written before is noted.
func (g *ManifestStorageGuard) claimOver(ctx context.Context, sm *storedManifest) error {
	over := g.encryptedParentOf(ctx, sm.uploadID)
	if over == "" {
		return nil
	}
	if sm.overDone {
		return sm.over
	}
	sm.overDone = true
	claim, claimer := g.claimAt(g.chain.index[over])
	if claim == "" || g.recordsKey(claim, sm.enc.KMSKeyID) {
		sm.over, _ = g.keyOver(sm, over) // #2421 review
		return sm.over
	}
	refusal := &UnauthenticatedManifestError{UploadID: sm.uploadID, Location: sm.location, Manifest: sm.enc,
		Data: ObjectEncryption{Algorithm: string(types.ServerSideEncryptionAwsKms), KMSKeyID: claim}, Claimed: true,
		DataUploadID: claimer, Over: over}
	if sm.written.Before(plaintextOverEncryptedSince) {
		if v, changed := g.keyOver(sm, over); changed {
			sm.over = v // #2421 review: a change of key, not a note
			return v
		}
		g.notes = append(g.notes, writtenOverEncrypted(refusal.claimed(), over, sm.written))
		return nil
	}
	sm.claimRefusal = refusal
	sm.over = g.refuse(refusal)
	return sm.over
}

// recordsKey reports whether recorded, the KMS key a version's manifest
// records its data under as --kms-key-id was given (a key ARN, a key ID or
// an alias), names key, the key ARN a HEAD reports an object stored under
// (#2727): as encryption.SameKey compares them, so a key ID and its ARN are
// one key, or, for the writer's own alias, by the key it resolved the alias
// to (writerAlias). It takes no request. An alias a read records, or that
// the writer couldn't resolve, names no key here: resolving it would take a
// request, kms:GenerateDataKey as encryption.ResolveKey makes it, which a
// reader may not be allowed, so a version that records one is judged as
// before.
func (g *ManifestStorageGuard) recordsKey(recorded, key string) bool {
	if encryption.SameKey(recorded, key) {
		return true
	}
	resolved := g.writerAlias(recorded)
	return resolved != "" && encryption.SameKey(resolved, key)
}

// writerAlias returns the key the writer resolved alias to, when alias is
// one of WriterKeys that names no one key: the one key WriterKeys name, which
// the writer gives first, as it resolved its --kms-key-id with
// encryption.ResolveKey, the request it seals under it with
// (resolveWriterKeys, #2363 review). "" for any other alias, and when
// WriterKeys name no key, or more than one, so which the alias names isn't
// shown.
func (g *ManifestStorageGuard) writerAlias(alias string) string {
	if encryption.NamesOneKey(alias) || !g.writerKey(alias) {
		return ""
	}
	key := ""
	for _, k := range g.writerKeys {
		switch {
		case !encryption.NamesOneKey(k):
		case key == "":
			key = k
		case !encryption.SameKey(key, k):
			return ""
		}
	}
	return key
}

// writtenOverEncrypted is the note for a plaintext version over encrypted
// upload over, stored under another KMS key than that upload's data and
// written before v0.52.0 (#2232): refused says what is refused.
func writtenOverEncrypted(refused, over string, written time.Time) string {
	return fmt.Sprintf("%s, and builds on upload %s, whose manifest is encrypted. It was written on %s, before v0.52.0, "+
		"when an upload --incremental without --encrypt-manifest stored such a version under its own data key, so "+
		"nothing shows whether it replaced an encrypted manifest", refused, over, written.UTC().Format(time.DateOnly))
}

// keyOver judges sm, the plaintext manifest of a chain version stored under a
// KMS key (or, review 3, below, written before v0.44.0), against the key the envelope of the encrypted version it builds
// on, over, is sealed under (#2421 review). #2232 judges it against that
// version's data, or the key its manifest records (overVerdict, claimOver):
// what whoever sealed over chose, not the key KMS authenticates. With a
// plaintext version written before v0.52.0 under K, over itself under K,
// someone who may seal under another key could store over in place under
// it, naming no data, and every read read through it, its files left out.
// A plaintext version stored under another key than over's envelope is a
// change of key, trusted only when both keys are (refuseKey): changed is
// true then, and verdict is the refusal, nil when it is trusted. It judges a
// version a data check accepted, and one #2232 would note as written before
// v0.52.0 under another key than the data's, so a mismatch is refused in
// place of that note. One written since v0.52.0 under another key than the
// data's is refused by #2232, as no CargoShip writer stores one. A writer
// given its keys judges over's key as it judges each encrypted version's,
// against them (checkSealedKeys), and a manifest whose HEAD names no key, as
// the AWS managed key's may, is judged as before. It takes no request.
//
// #2421 review 3: a release before v0.44.0 stored such a manifest under the
// bucket's default encryption, whatever its data's key, and recorded that
// key: in a bucket whose default is a KMS key, a dataset under one key was
// refused as a move to the default, and a real move named the default, not
// the user's keys. A manifest S3 dates before v0.44.0 (g.since) that records
// its data's key is judged by that key (Recorded), however it is stored, so
// one under SSE-S3 is judged too; S3's LastModified can't be set back, so a
// manifest stored since is judged by how it is stored, as before.
//
// #2421 review 4: a recorded alias names no one key to compare, and
// --trust-manifest-key takes none. A note let someone who may seal under
// another key store over again under it, naming no data, and every read
// passed. So such a version is refused by over's own key (Alias), which the
// user checks against what the alias named, and trusts; changed is true
// then too, as the refusal, or its note, stands in place of #2232's.
func (g *ManifestStorageGuard) keyOver(sm *storedManifest, over string) (verdict error, changed bool) {
	if sm.keyed != nil {
		return sm.keyed.verdict, sm.keyed.changed
	}
	sm.keyed = &keyVerdict{}
	i, ok := g.chain.index[over]
	if !ok || len(g.writerKeys) > 0 {
		return nil, false
	}
	p := g.chain.versions[i]
	if !p.src.Encrypted || p.src.KeyID == "" {
		return nil, false
	}
	claim, inChain := "", false
	if j, ok := g.chain.index[sm.uploadID]; ok {
		claim, inChain = g.chain.versions[j].claim, true
	}
	recorded := claim != "" && g.before(sm.written)
	location := "s3://" + p.src.Bucket + "/" + p.src.Key
	want := ""
	switch {
	case recorded && !encryption.NamesOneKey(claim):
		// #2421 review 4: over's own key is the one to trust, once shown
		// to be the key the alias named; a note let over stored again
		// under another key pass.
		// Review 5: and where S3 dates what the alias named. Review 6:
		// by the date of sm, and, nit 4, an object under its own root
		// where it names one, not one at the prefix root an older version
		// may have stored.
		data, inherited := "", false
		if j, ok := g.chain.index[sm.uploadID]; ok {
			for n, key := range g.chain.versions[j].own {
				if id, under := uploadOf(g.chain.prefix, key); under && id == sm.uploadID {
					data, inherited = key, false
					break
				}
				if n == 0 {
					data, inherited = key, true
				}
			}
		}
		if data != "" {
			data = "s3://" + p.src.Bucket + "/" + data
		}
		sm.keyed.changed = true
		sm.keyed.verdict = g.refuseKey(&ManifestKeyError{UploadID: over, Location: location, Key: p.src.KeyID,
			Over: sm.uploadID, Alias: claim, OverLocation: sm.location, OverData: data, OverWritten: sm.written,
			OverDataInherited: inherited})
		return sm.keyed.verdict, true
	case recorded:
		want = claim
	case sm.enc.KMS():
		want = sm.enc.KMSKeyID
	}
	if want == "" || encryption.SameKey(p.src.KeyID, want) {
		return nil, false
	}
	sm.keyed.changed = true
	keyless := inChain && claim == "" && sm.written.Before(plaintextOverEncryptedSince)
	sm.keyed.verdict = g.refuseKey(&ManifestKeyError{UploadID: over, Location: location, Key: p.src.KeyID, Want: want,
		Over: sm.uploadID, Keyless: keyless, Recorded: recorded})
	return sm.keyed.verdict, true
}

// keyVerdict is keyOver's verdict on a plaintext manifest, and whether its
// key isn't the key of the encrypted version it builds on, or, for a recorded
// alias, isn't shown to be (#2421 review 4).
type keyVerdict struct {
	verdict error
	changed bool
}

// keyOverVerdict is keyOver for chain version i, when its manifest is
// plaintext, stored under a KMS key (or written before v0.44.0, recording
// one), and builds on a version whose manifest is encrypted: the refusal, or
// nil. It takes a HEAD of the manifest, once.
// judgeVersion makes it for a version it judged against data without
// overVerdict, when that refused nothing and saw all it looked for
// (keyOverWalk). CheckHead, which judges the HEAD alone against data, makes
// it for each older version, as it judges each link between encrypted
// versions, and for the HEAD itself when judgeVersion's walk refused nothing
// but ended on data it didn't see or a HEAD that failed (#2464, #2491
// review), which keyOverWalk leaves unjudged.
func (g *ManifestStorageGuard) keyOverVerdict(ctx context.Context, i int) error {
	v := g.chain.versions[i]
	sm := g.manifestOf(ctx, v.id)
	if sm.encrypted {
		return nil
	}
	over := g.encryptedParentOf(ctx, v.id)
	if over == "" {
		return nil
	}
	g.stat(ctx, sm)
	if sm.err != nil || !sm.found {
		return nil
	}
	verdict, _ := g.keyOver(sm, over)
	return verdict
}

// encryptedParentOf returns the version chain version id builds on when that
// version's manifest is encrypted; "" when it isn't, or id builds on no
// version of the chain (#2232).
func (g *ManifestStorageGuard) encryptedParentOf(ctx context.Context, id string) string {
	if g.chain == nil {
		return ""
	}
	i, ok := g.chain.index[id]
	if !ok {
		return ""
	}
	parent := g.chain.versions[i].parent
	if _, ok := g.chain.index[parent]; parent == "" || !ok {
		return ""
	}
	if pm := g.manifestOf(ctx, parent); pm.found && pm.encrypted {
		return parent
	}
	return ""
}

// check judges, for data object key stored as enc on date stored, the
// manifests that decided to read it, and returns what they refused, each
// once (#2404 review round 6, nit 2).
func (g *ManifestStorageGuard) check(ctx context.Context, key string, enc ObjectEncryption, stored time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_ = g.judgeChain(ctx) // its refusals, each once, are chainErrs
	return joinOnce(append(slices.Clone(g.chainErrs), g.checkObject(ctx, key, enc, stored)...))
}

// checkSealed is check for data object key stored outside KMS, as enc (#2300
// review). Data outside KMS shows nothing of a plaintext manifest, so only
// the encrypted manifests that decided to read it are judged: the manifest of
// the version whose root holds it, and of each version that names it under
// another version's. No CargoShip writer since v0.51.0 stores an encrypted
// version's data outside KMS (#946, #1527), and anyone who may write to the
// bucket can store an object there under SSE-S3, so a manifest sealed under some key the
// reader may decrypt with, naming such objects, chose what a read wrote. A
// version left to be judged as its ancestors' data is read (deferred) isn't
// judged by it, as an ancestor's data outside KMS is no evidence of a key.
// A read through a chain without an encrypted manifest takes no request, as
// before; the chain is judged first, as check judges it.
func (g *ManifestStorageGuard) checkSealed(ctx context.Context, key string, enc ObjectEncryption, stored time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil || !slices.ContainsFunc(g.chain.versions, func(v readVersion) bool { return v.src.Encrypted }) {
		return nil // nothing read was decided by a manifest whose key is known
	}
	_ = g.judgeChain(ctx) // its refusals, each once, are chainErrs
	errs := slices.Clone(g.chainErrs)
	namers := g.namersOf(key)
	sm := g.deciderOf(ctx, key)
	if !sm.found && sm.err == nil && sm.uploadID != g.uploadID {
		sm = nil // as checkObject has it
		if len(namers) == 0 {
			sm = g.manifestOf(ctx, g.uploadID)
		}
	}
	if sm != nil && sm.encrypted {
		errs = append(errs, g.sealedVerdict(ctx, sm, key, enc, stored))
	}
	for _, id := range namers {
		if n := g.manifestOf(ctx, id); n != sm && n.encrypted {
			errs = append(errs, g.sealedVerdict(ctx, n, key, enc, stored))
		}
	}
	return joinOnce(errs)
}

// checkObject is check without judging the chain: its verdicts, one for
// each manifest it judges, nil for each it doesn't refuse.
func (g *ManifestStorageGuard) checkObject(ctx context.Context, key string, enc ObjectEncryption, stored time.Time) []error {
	var errs []error
	namers := g.namersOf(key)
	sm := g.deciderOf(ctx, key)
	if !sm.found && sm.err == nil && sm.uploadID != g.uploadID {
		// Its version has no manifest: the versions that name it decide what
		// is read of it (#1618), and the upload read when none does.
		sm = nil
		if len(namers) == 0 {
			sm = g.manifestOf(ctx, g.uploadID)
		}
	}
	judged := map[*storedManifest]bool{}
	// #2232: no version vouches for an object of a version whose manifest is
	// encrypted. A compaction can't read an encrypted manifest, so a plaintext
	// version that names one's objects wasn't written by CargoShip, and its
	// own data under the key its manifest is stored under shows only that its
	// writer could use some KMS key, as the AWS managed aws/s3 key lets anyone
	// who may write to the bucket.
	_, rooted := uploadOf(g.prefix, g.resolvedOf(key))
	sealed := rooted && sm != nil && sm.found && sm.encrypted
	if sm != nil {
		judged[sm] = true
		errs = append(errs, g.verdict(ctx, sm, key, enc, stored))
	}
	for _, id := range namers {
		if n := g.manifestOf(ctx, id); !judged[n] && (sealed || !g.vouches(ctx, id)) {
			judged[n] = true
			errs = append(errs, g.verdict(ctx, n, key, enc, stored))
		}
	}
	// A version deferred to this object's never vouches: none of the data at
	// or below it that was found is under a KMS key.
	for _, id := range g.deferredOf(key) {
		if n := g.manifestOf(ctx, id); !judged[n] {
			judged[n] = true
			errs = append(errs, g.verdict(ctx, n, key, enc, stored))
		}
	}
	return errs
}

// deferredOf returns the versions judgeChain left to be judged against the
// data of the version whose root holds data object key. An object under the
// root of an upload with no version at or below a version that names it and
// none of its own is that version's data too (#2495): such a version's data
// is its pruned ancestors' objects (readVersion.own), so a version left to be
// judged against it was judged by no object read.
func (g *ManifestStorageGuard) deferredOf(key string) []string {
	if g.chain == nil {
		return nil
	}
	ids := func(j int) []string {
		out := make([]string, 0, len(g.deferred[j]))
		for _, i := range g.deferred[j] {
			out = append(out, g.chain.versions[i].id)
		}
		return out
	}
	// #2507 review, I2: and the versions deferred to a version judged by it
	// as a pruned object, though the chain has a version of its upload: one
	// planted over that version at the pruned version's ID, which decides
	// what is read of it, and had nothing deferred to it.
	var out []string
	if j, ok := g.chain.index[g.versionOf(key)]; ok {
		out = ids(j)
	}
	for _, id := range g.namersOf(key) {
		if j, ok := g.chain.index[id]; ok && g.chain.versions[j].pruned {
			out = append(out, ids(j)...)
		}
	}
	return out
}

// vouches reports whether chain version id may name data objects under other
// versions' roots that aren't stored under its key (#1618): its manifest is
// encrypted, or plaintext and stored under the KMS key of its own data. Only
// a writer who can use that key could have stored it there, as the checks of
// the chain take it, so a version written after a key change vouches for the
// objects it absorbed from versions written before. A version that names no
// data of its own under a KMS key doesn't vouch, nor does one trusted only by
// its age or on request; without a chain, none does. Nor does any vouch for
// an object of a version whose manifest is encrypted (checkObject, #2232).
// Nor does one judged by pruned versions' objects (#2495), which aren't its
// own: it would vouch for all of them by the first, under its manifest's
// key, and each of the others is judged (#2507 review, I1).
func (g *ManifestStorageGuard) vouches(ctx context.Context, id string) bool {
	if g.chain == nil {
		return false
	}
	if v, ok := g.vouched[id]; ok {
		return v
	}
	v := false
	if i, ok := g.chain.index[id]; ok {
		v = g.vouchesAt(ctx, i)
	}
	g.vouched[id] = v
	return v
}

// vouchesAt is vouches for chain version i. A version whose manifest is
// encrypted vouches for nothing (#2300): an object it names is judged against
// the key it is sealed under (verdict), as no CargoShip writer stores an
// encrypted version's objects under another key.
func (g *ManifestStorageGuard) vouchesAt(ctx context.Context, i int) bool {
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	if sm.encrypted || g.chain.versions[i].pruned {
		return false
	}
	o := g.ownOf(ctx, i)
	if o.err != nil || !o.found || !o.enc.KMS() {
		return false
	}
	g.stat(ctx, sm)
	return sm.err == nil && sm.found && sm.enc.KMS() && sm.enc.KMSKeyID == o.enc.KMSKeyID
}

// judgeChain judges each plaintext version of the chain against the data it
// decides, once (#1615), and returns what it refused. A HEAD of that data that
// fails is a refusal: nothing shows the manifest may be trusted. One that
// fails as S3 or the network may not fail again leaves the version unchecked
// instead (unchecked, #2404 review round 4, nit a). A version below which no
// data under a KMS key was found is left to be judged against each object
// read under the root of a version whose data wasn't seen.
func (g *ManifestStorageGuard) judgeChain(ctx context.Context) error {
	if g.judged || g.chain == nil {
		return g.chainErr
	}
	g.judged = true
	var errs []error
	for i, v := range g.chain.versions {
		w := g.judgeVersion(ctx, i)
		switch {
		case w.lookup != nil && passingFailure(w.lookup):
			w.verdict = g.unchecked(ctx, v.id, w.lookup)
		case w.lookup != nil && g.manifestOf(ctx, v.id).encrypted:
			sm := g.manifestOf(ctx, v.id)
			w.verdict = g.refuseKey(&ManifestKeyError{UploadID: v.id, Location: sm.location, Key: sm.src.KeyID, Err: w.lookup})
		case w.lookup != nil:
			sm := g.manifestOf(ctx, v.id)
			w.verdict = g.refuse(&UnauthenticatedManifestError{UploadID: v.id, Location: sm.location, Err: w.lookup})
		}
		if w.verdict == nil {
			// #2559 review, R1: a failed HEAD trusted on request too, as data
			// is read through the version then.
			for _, j := range w.unseen {
				g.deferred[j] = append(g.deferred[j], i)
			}
		}
		errs = append(errs, w.verdict, w.hidden)
	}
	g.chainErrs = onceEach(errs)
	g.chainErr = errors.Join(g.chainErrs...)
	return g.chainErr
}

// walk is what judgeVersion found for a chain version.
type walk struct {
	verdict error // its refusal; nil when there is none or it isn't judged
	lookup  error // a HEAD of the data it decides that failed
	// found is true when data at or below it was found, and unseen holds the
	// versions at or below it whose own data wasn't, when none found is under
	// a KMS key; for a sealed version's walk, its own, whatever was found
	// (#2559 review, R1), which CheckHead reports a HEAD S3 refused of (round
	// 2, M3). A version below a sealed one whose data wasn't seen leaves it
	// unchecked instead (#2569).
	found  bool
	unseen []int
	// rest is set when the walk ended on data found outside KMS that
	// refused it, by how a manifest is stored (#2404 review item 4) or for
	// being stored over (#2397), where the search went on below that data
	// before: the index of the version after it. restKey is, for a sealed
	// version's walk, the key it is sealed under, which the search judged
	// the data below by (sampleRest); "" for a plaintext version's.
	rest    int
	restKey string
	// hidden is, beside a refusal as verdict, what a sealed version's walk
	// left unchecked below, which no trust flag gets past (#2541,
	// uncheckedBelow): a refusal trusted on request leaves it.
	hidden error
	// below is, for CheckHead, the first HEAD below what a sealed version's
	// walk left unchecked (hidden, or verdict) that failed too, which that
	// names nothing of: said on a line of its own, as a HEAD below a refusal
	// that failed is (sampleRest, #2527 review, F3).
	below error
}

// cut returns w with rest set to go on from chain version j+1, as a walk
// that refused at version j's data, found outside KMS, did before. key is
// the key a sealed version's walk is sealed under, "" for a plaintext
// version's.
func (w walk) cut(j int, key string) walk {
	w.rest, w.restKey = j+1, key
	return w
}

// failedAt is failedWalk, in a walk of chain version i, for a HEAD of
// version j's data that found err, cut to go on below j (walk.rest) when it
// found that data stored over: found outside KMS, it went on before. A
// lookup that failed otherwise ended the walk before too. key is as for
// cut.
func (g *ManifestStorageGuard) failedAt(ctx context.Context, i, j int, err error, key string) walk {
	w := g.failedWalk(ctx, i, err)
	if errors.Is(err, ErrDataStoredOver) {
		w = w.cut(j, key)
	}
	return w
}

// sampleRest HEADs the data of chain versions from from on, as a walk that
// ended at a refusal before them went on before #2404 (walk.rest): until
// data under a KMS key, a HEAD that failed other than for data stored over,
// or for a sealed version's walk, sealed under key, an encrypted version
// with a key. It judges nothing, and only names what is missing (Missing):
// plain verify fails on a data object missing (#2133), and a refusal of a
// newer version is a warning (#1581), so stopping there passed a dataset
// that had lost an older version's data (#2404 review round 8, R1). It
// makes the HEADs the walk makes, through ownOf, which samples a version's
// data past its first object found outside KMS (keySampled).
//
// Review round 9, N1: a sealed version's walk goes on past data under
// another KMS key than key that refuseSealedData lets pass (sealedGoesOn),
// and so does sampleRest, without the note refuseSealedData makes.
//
// #2527 review, F3: it returns the HEAD that failed where it stopped at one,
// nil otherwise. It returned nothing, so verify said only the refusal above
// it, though the data below went unseen: the walk's lookup, before #2404,
// was "not checked".
func (g *ManifestStorageGuard) sampleRest(ctx context.Context, from int, key string) error {
	for j := from; j < len(g.chain.versions); j++ {
		pm := g.manifestOf(ctx, g.chain.versions[j].id)
		if key != "" && pm.encrypted && pm.src.KeyID != "" {
			return nil
		}
		switch o := g.ownOf(ctx, j); {
		case o.err != nil && !errors.Is(o.err, ErrDataStoredOver):
			return o.err
		case o.found && o.enc.KMS():
			if key == "" || encryption.SameKey(o.enc.KMSKeyID, key) || !g.sealedGoesOn(ctx, key, pm, o) {
				return nil
			}
		}
	}
	return nil
}

// sealedGoesOn reports whether a walk of a version sealed under key goes on
// past data o of the version whose manifest is pm, stored under another KMS
// key, as refuseSealedData lets it, for no note: the data and that manifest
// were stored before v0.44.0, or both keys are trusted, a change of key
// trusted (refuseKey).
//
// The #2641 review, round 7, 1: it records no trust used (TrustUsed). Only
// sampleRest asks it, which judges nothing and only names what is missing,
// so going on past data both keys of which are trusted lets no refusal
// through. Recorded, it reported a flag used on a run the flag let nothing
// through, and balance then stored what it wrote as the manifest read was,
// and refused a run whose bucket stores objects under another key. Where a
// walk judges such data, refuseKey records it.
func (g *ManifestStorageGuard) sealedGoesOn(ctx context.Context, key string, pm *storedManifest, o *ownData) bool {
	if g.trustedKey(key) != "" && g.trustedKey(o.enc.KMSKeyID) != "" {
		return true
	}
	return g.before(o.stored) && g.storedBefore(ctx, pm)
}

// judgeVersion judges chain version i against the data it decides: the first
// data under a KMS key found among its own, then each older version's. Data
// not under a KMS key, or not seen, doesn't end the search: a version that
// names one such object of its own can't choose what is read of the versions
// below it unjudged.
//
// #2194: a version that names no data, as a deletion-only sync writes one,
// and records a KMS key for its data is judged as stored, as judgeClaim
// judges a version whose data a writer can't see: its manifest stored under
// a KMS key isn't refused. Judged against an older version's data, one
// written after a key rotation (`sync --kms-key-id K2` on a dataset under
// K1, which refuseWeakerEncryption allows) was refused, and with it the
// dataset, by every reader and every later sync. Its manifest is stored
// under K2, the key it records, and it has no data under K2 to be judged
// against. The key stored isn't compared with the key recorded: an alias, as
// --kms-key-id takes one, names no ARN a HEAD reports, and the writer of a
// manifest writes what it records. A planted manifest that names no data
// still needs a KMS key to be stored under, as one that names a data object
// of its own under that key, which judge accepts, already does (#1615): one
// under the bucket's SSE-S3 default, or that records no key, is judged as
// before.
//
// #2232: neither its own data nor how its manifest is stored vouches for a
// version that builds on one whose manifest is encrypted, so one these
// accept is judged against the encrypted version's data too (overVerdict).
func (g *ManifestStorageGuard) judgeVersion(ctx context.Context, i int) walk {
	var w walk
	v := g.chain.versions[i]
	sm := g.manifestOf(ctx, v.id)
	if sm.encrypted {
		return g.judgeSealed(ctx, i) // #2300
	}
	if len(v.own) == 0 && v.foreign == "" && v.claim != "" {
		g.stat(ctx, sm)
		if sm.err == nil && sm.found && sm.enc.KMS() {
			return g.overVerdict(ctx, sm, w)
		}
	}
	for j := i; j < len(g.chain.versions); j++ {
		o := g.ownOf(ctx, j)
		switch {
		case o.err != nil:
			return g.failedAt(ctx, i, j, o.err, "")
		case o.found && o.enc.KMS():
			w = walk{verdict: g.verdict(ctx, sm, o.key, o.enc, o.stored)}
			if j == i && w.verdict == nil && sm.err == nil && sm.found && sm.enc.KMS() && sm.enc.KMSKeyID == o.enc.KMSKeyID {
				return g.overVerdict(ctx, sm, w)
			}
			return g.keyOverWalk(ctx, i, w)
		case o.found:
			// #2404 review item 4: outside KMS, it shows no key, unless
			// how its manifest is stored refuses the version.
			if _, _, verdict := g.claimVerdict(ctx, j); verdict != nil {
				return walk{verdict: verdict}.cut(j, "")
			}
			w.found = true
		case o.key != "":
			w.unseen = append(w.unseen, j)
		}
	}
	return g.keyOverWalk(ctx, i, w) // no data at or below it is under a KMS key
}

// keyOverWalk is judgeVersion's walk w of chain version i, when it isn't
// overVerdict's, judged by keyOverVerdict too when it refused nothing (#2421
// review): a plaintext version whose own data is missing, or that names none
// or none under its manifest's key, judged against an older version's data,
// still builds on the encrypted version below it. A walk that left data
// unseen is left to be judged as that data is read, or by the key the
// manifest records (judgeClaim, whose claimOver judges it by keyOver).
func (g *ManifestStorageGuard) keyOverWalk(ctx context.Context, i int, w walk) walk {
	if w.verdict != nil || w.lookup != nil || len(w.unseen) > 0 {
		return w
	}
	if err := g.keyOverVerdict(ctx, i); err != nil {
		return walk{verdict: err}
	}
	return w
}

// overVerdict judges a chain version whose plaintext manifest sm judgeVersion
// accepts on how it is stored (under the KMS key of its own data, or for a
// version that names no data, under a KMS key) against the data of the
// version it builds on when that version's manifest is encrypted, and of each
// older one: the first found under a KMS key (#2232). When none is seen, it
// judges it by the key the encrypted version records (claimOver). It returns
// w, judgeVersion's walk, when the version builds on no such version.
//
// Its own data and how its manifest is stored show only that its writer could
// use some KMS key, and anyone who may write to the bucket may store objects
// under the AWS managed aws/s3 key through S3. So a HEAD planted over an
// encrypted version with one data object of its own under aws/s3, or none,
// and tombstones over the real files, was trusted by every reader. No
// CargoShip writer stores a plaintext version over an encrypted one: sync
// refuses to since v0.46.0 (#990), upload --incremental and resume since
// v0.52.0 (#1652). One stored under the encrypted version's data key was
// written by someone who may use the dataset's key, and is accepted; one under
// another key written before v0.52.0, as an incremental upload without
// --encrypt-manifest after a key change stored one, is noted.
func (g *ManifestStorageGuard) overVerdict(ctx context.Context, sm *storedManifest, w walk) walk {
	over := g.encryptedParentOf(ctx, sm.uploadID)
	if over == "" {
		return w
	}
	if sm.overDone {
		return walk{verdict: sm.over}
	}
	for j := g.chain.index[over]; j < len(g.chain.versions); j++ {
		o := g.ownOf(ctx, j)
		switch {
		case o.err != nil:
			return g.failedAt(ctx, g.chain.index[sm.uploadID], j, o.err, "")
		case o.found && o.enc.KMS():
			sm.over, sm.overDone = g.judge(sm, o.key, o.enc, over), true
			return walk{verdict: sm.over}
		}
	}
	// None of the data below it was seen under a KMS key: it is gone, or S3
	// won't show it. The key the encrypted version records judges it.
	return walk{verdict: g.claimOver(ctx, sm)}
}

// ownOf returns what HEADs of chain version i's own data objects found, once
// per version. It looks for each object the chain samples in turn, until one
// is found; one that isn't there is passed over. One whose HEAD S3 refuses
// ends the search: the object may be missing (S3 refuses a HEAD of a missing
// object without s3:ListBucket), but a writer S3 refuses one HEAD of a
// version's data, as a write-only fleet writer, it refuses them all (#1629),
// and sync's check of the chain makes them on every cycle.
//
// #2397: one stored over since its version's manifest was written, outside
// KMS, is passed over too (storedOver). Found outside KMS, it showed no key,
// so the walk went on below it: someone who may write to the bucket could
// store junk over an older version's first object to erase the evidence of
// its key, and plant a version over it. When every object found was stored
// over, and a KMS key is the version's (keyInPlay), nothing shows how its
// data is stored: ownData.err wraps ErrDataStoredOver. Otherwise the first of
// them is taken as found, as before: a dataset outside KMS copied to another
// bucket (aws s3 sync copies a version's manifest before its data) has
// nothing of a key to erase.
//
// #2404 review 2: an object found outside KMS that wasn't stored over ended
// the search too, so whoever stored junk over a version's first object and
// then its manifest again, after the junk, erased the evidence of its key:
// the version's other objects, under its key, were never looked at. So when
// a KMS key may be in play (keySampled), the search goes on through the
// other samples for one under KMS, and takes the first found outside KMS
// only when none is. A chain outside KMS takes no more requests.
//
// #2404 review 3: it took the first found outside KMS also when others were
// found stored over, so junk over the rest of a version whose first object
// is genuinely outside KMS (#1527: a resume before v0.51.0 that added
// --kms-key-id stored what it uploaded first so) hid its key. When some were
// stored over and a key is the version's, it is now stored over, as when
// every one found was. And a HEAD of a further sample that failed left the
// first as found, so junk over one object and an object S3 won't HEAD at
// the next, as one under SSE-C, which anyone who may write to the bucket can
// store, did the same. That failure now ends the search, as a first
// sample's does.
//
// #2562: and one under a KMS key, stored over since its version's manifest,
// which records no key, was written, under another key than that manifest is
// stored under (storedOver). Found under a KMS key, it showed its key, which the
// walk of a version sealed over it judged it by: someone who may write to
// the bucket stored junk under their key Ka over an older version's first
// object, and a version they sealed under Ka over it matched that junk, so a
// read with --trust-plaintext-manifest alone, which got past the older
// version's own check, trusted Ka. It is passed over now, as one outside KMS
// is, and when every object found was stored over and one is under a KMS
// key, that key is in play: nothing shows how the version's data is stored.
//
// #2598 review round 2, R2-B1: below a version sealed over plaintext ones,
// an object outside KMS it passes over, stored over or not, before it finds
// one under KMS, is judged by otherKeysOf, which asks outsideRecorded of it
// before storedOver. When it finds none under KMS, one stored over leaves
// the version unchecked already (keyInPlay holds for a manifest that records
// a key), and the first found outside KMS is judged as found.
func (g *ManifestStorageGuard) ownOf(ctx context.Context, i int) *ownData {
	if o, ok := g.own[i]; ok {
		return o
	}
	o := &ownData{}
	g.own[i] = o
	var over []string    // the objects found stored over
	var first ownData    // what was found of the first of them
	overKMS := false     // #2562: one of them is under a KMS key
	var outside *ownData // the first found outside KMS and not stored over, when the search goes on
	sampled := g.keySampled(i)
	defer func() {
		switch {
		case o.found:
		case outside != nil && len(over) > 0 && (overKMS || g.keyInPlay(ctx, i)):
			// #2404 review 3, item 1: none found is under KMS, and some
			// were stored over, which shows nothing of the key, though
			// another, outside KMS, predates the manifest.
			o.err = g.storedOverError(ctx, i, over, first.enc)
		case outside != nil && o.err == nil && o.denied == nil:
			o.key, o.found, o.stored, o.enc = outside.key, true, outside.stored, outside.enc
		case o.err != nil || o.denied != nil || len(over) == 0:
		case overKMS || g.keyInPlay(ctx, i):
			o.err = g.storedOverError(ctx, i, over, first.enc)
		default:
			o.key, o.found, o.stored, o.enc = first.key, true, first.stored, first.enc
		}
	}()
	for _, key := range g.chain.versions[i].own {
		if o.key == "" {
			o.key = key
		}
		at, out, err := g.headData(ctx, key)
		switch {
		case err == nil:
			enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
			stored := aws.ToTime(out.LastModified)
			switch isOver, serr := g.storedOver(ctx, i, at, stored, enc); {
			case serr != nil:
				// #2585 review, N2: the HEAD of its manifest that judges
				// it failed. That shows nothing of whether it was stored
				// over: it is the version's failure, as a HEAD of its data
				// that failed is.
				o.err = serr
				return o
			case isOver:
				if len(over) == 0 {
					first = ownData{key: at, stored: stored, enc: enc}
				}
				over, overKMS = append(over, at), overKMS || enc.KMS()
				continue
			}
			if !enc.KMS() && sampled {
				if outside == nil {
					outside = &ownData{key: at, stored: stored, enc: enc}
				}
				continue
			}
			o.key, o.found, o.stored, o.enc = at, true, stored, enc
			return o
		case isNotFound(err):
			o.missing = append(o.missing, key)
		case isAccessDenied(err):
			o.denied = err
			return o
		default:
			o.err = err
			return o
		}
	}
	return o
}

// otherKeysOf returns, of chain version k's sampled data objects (own), one
// for each KMS key other than o's that one is under: o is the object ownOf
// found under a KMS key, which a walk below a version sealed over plaintext
// ones judges the version by (#2586). ownOf stops at o, so someone who may
// write to the bucket and use their key Ka stored junk under Ka over a
// version's first sampled object, and its manifest again under Ka after the
// junk: the junk matched a version they sealed under Ka over it, the
// version's own check passed its manifest stored under the key of that data,
// and a read took no flag, though the version's other samples are under the
// dataset's key. The data of one version under two keys is a change of key,
// which #2515 judges below a sealed version: each other key is judged as the
// key of data below is (sealedWalk, keysBelowPlaintext).
//
// It HEADs the version's other samples, which ownOf didn't when o was its
// first found, up to ownSamples-1 of them, once each (headData): the first
// ownSamples objects its manifest names (readVersion.own). One missing, or
// whose HEAD S3 refused (403, as it answers for a missing object without
// s3:ListBucket), shows no other key; #1634 tolerates a version's lost
// objects. So does one outside KMS, unless the version's manifest records a
// key and S3 dates it since v0.52.0 (outsideRecorded, #2582 review round 2,
// B2; #2598 review, M1): no CargoShip writer since stores that, so it was
// stored again, and shows nothing of the version's key, which err says. That
// holds whether or not S3 dates it after the manifest (#2598 review round 2,
// R2-B1): asked only of one not stored over, a planter who stored the
// manifest again first, and the junk after it, passed. ownOf passes over one
// found before o, stored over or outside KMS, so this judges each of those
// too. One under a KMS key stored over since its version's manifest
// (storedOver), which only a manifest that records no key takes it to be,
// shows no other key. Two under SSE-KMS with no key ID, as an S3-compatible
// store may report, are one key (#2598 review, n1). One whose HEAD fails
// otherwise is err: nothing shows which key that object is under, and junk
// over one sample with an object S3 won't HEAD at the next, as one under
// SSE-C, would hide it (#2404 review 3), so the version's key isn't shown.
//
// What is left: the version's manifest stored again, one of its samples
// under the planter's key, and each other one under that key, deleted, or
// refused with a 403; or, under a manifest that records no key, stored again
// under any key or outside KMS; or, for a compacted version judged by its
// pruned ancestors' objects, which outsideRecorded doesn't judge (#2598
// review round 3, R3-B1), outside KMS. That is as much as storing over each
// sample, and only the bucket's controls close it (#2569).
func (g *ManifestStorageGuard) otherKeysOf(ctx context.Context, k int, o *ownData) ([]ownData, error) {
	var others []ownData
	for _, key := range g.chain.versions[k].own {
		at, out, err := g.headData(ctx, key)
		switch {
		case err == nil:
		case isNotFound(err) || isAccessDenied(err):
			continue
		default:
			return others, err
		}
		if at == o.key {
			continue
		}
		enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
		stored := aws.ToTime(out.LastModified)
		if !enc.KMS() {
			// #2598 review round 2, R2-B1: whether or not it was stored over
			// since its manifest. Asked after storedOver, a planter who
			// stored the manifest again first, and the junk after it, passed.
			if why := g.outsideRecorded(ctx, k, &ownData{key: at, found: true, stored: stored, enc: enc}); why != nil {
				return others, why
			}
			continue
		}
		if SameStoredKey(enc.KMSKeyID, o.enc.KMSKeyID) ||
			slices.ContainsFunc(others, func(x ownData) bool { return SameStoredKey(x.enc.KMSKeyID, enc.KMSKeyID) }) {
			continue
		}
		switch over, err := g.storedOver(ctx, k, at, stored, enc); {
		case err != nil:
			return others, err
		case over:
			continue
		}
		others = append(others, ownData{key: at, found: true, stored: stored, enc: enc})
	}
	return others, nil
}

// keySampled reports whether ownOf looks on past plaintext chain version
// i's data found outside KMS for data under a KMS key (#2404 review 2): when
// the version's manifest records a KMS key for its data (data_kms_key_id),
// or a version of the chain has an encrypted manifest. Neither takes a
// request. An encrypted version's data found outside KMS is refused as it is
// (sealedVerdict), so the search ends there, as before.
func (g *ManifestStorageGuard) keySampled(i int) bool {
	switch v := g.chain.versions[i]; {
	case v.src.Encrypted:
		return false
	case v.claim != "":
		return true
	}
	return slices.ContainsFunc(g.chain.versions, func(r readVersion) bool { return r.src.Encrypted })
}

// prefixRootDataUntil is when CargoShip stopped storing data at the prefix
// root, where releases up to v0.30.0 stored a direct upload's objects, each
// over any object another upload stored at that key before (#591): the
// release of v0.31.0.
var prefixRootDataUntil = time.Date(2026, 9, 15, 2, 0, 0, 0, time.UTC)

// storedOver reports whether chain version i's data object key, stored as
// enc on date stored, was stored over since the version's manifest was
// written (#2397): S3 dates it after the manifest. Genuine data is stored
// before its manifest; a compacted version's rewritten manifest is newer
// still. Only a plaintext version's data is judged so: an encrypted version's
// data outside KMS is refused as it is (sealedVerdict). Nor is an object at
// the prefix root stored before v0.31.0, when an upload of another chain
// could store one over it. When the manifest's date isn't known, the object
// isn't taken to be stored over.
//
// #2562: one under a KMS key is judged so too, when the version's manifest
// records no key, unless that manifest is stored under the object's key. That
// shows the key is the dataset's: a copy of a dataset under its key (aws s3
// sync with --sse-kms-key-id, or in place as recovery stores a #946 upload's
// objects again) stores its manifests under that key as well as its data,
// and S3 stores none under a key the caller may not use. Only then does it
// take a request: a HEAD of the manifest, once. err is that HEAD's failure
// (#2585 review, N2), which shows nothing stored over.
//
// #2585 review, B1: a manifest that records a key is judged by that key
// instead (#2575), so data under another key is a change of key, which needs
// both keys trusted, as data stored again in place under a new key does
// (recovery.md). Taking it as stored over left a version sealed over it
// unchecked whatever is trusted; and an alias, recorded, never matched the
// key ARN of data stored again under the key it names.
func (g *ManifestStorageGuard) storedOver(ctx context.Context, i int, key string, stored time.Time,
	enc ObjectEncryption) (bool, error) {
	return g.storedOverAs(ctx, i, key, stored, enc, g.chain.versions[i].claim != "")
}

// storedOverAs is storedOver, for a version whose manifest records a key
// (claimed) or none: data under a KMS key below one that records a key isn't
// stored over (#2585 review, B1), as the key it records judges it. A walk
// below a sealed version asks it of one whose manifest records an alias it
// couldn't resolve as of one that records none (aliasUnshown).
func (g *ManifestStorageGuard) storedOverAs(ctx context.Context, i int, key string, stored time.Time,
	enc ObjectEncryption, claimed bool) (bool, error) {
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	if sm.encrypted {
		return false, nil
	}
	if _, under := uploadOf(g.prefix, g.resolvedOf(key)); !under && stored.Before(prefixRootDataUntil) {
		return false, nil
	}
	if enc.KMS() && claimed {
		return false, nil
	}
	written, ok := g.manifestWritten(ctx, sm)
	if !ok || !stored.After(written) {
		return false, nil
	}
	if !enc.KMS() {
		return true, nil
	}
	g.stat(ctx, sm)
	if sm.err != nil {
		return false, sm.err
	}
	return !sm.found || !sm.enc.KMS() || !encryption.SameKey(sm.enc.KMSKeyID, enc.KMSKeyID), nil
}

// aliasUnshown is why data o of chain version k, under a KMS key, shows no
// key below a version sealed over plaintext ones (#2585 review round 2,
// R2-B1, as the project owner decided on #2562): k's manifest records alias,
// which this guard couldn't resolve (no KMS client, kms:DescribeKey denied,
// the alias not found), and S3 dates o after that manifest, which isn't
// stored under o's key. The key the alias names isn't shown, so #2575 can't
// judge the version by it, and its own check of a manifest written before
// v0.44.0 only notes it: junk stored under a key over such a version, below a
// version sealed under that key, read with no flag. nil when o isn't so;
// failed is a HEAD of the manifest that failed, which shows nothing either
// way.
//
// It shares #2562's condition for data below a manifest that records no key
// (storedOverAs), not its verdict (#2585 review round 3, R3-n3): #2562 takes
// that data as stored over, which leaves a version sealed over it unchecked
// whatever is trusted, while this refuses the seal key, which
// --trust-manifest-key naming it gets past, as the owner decided. Don't align
// the two. Nor does a match further below pass it (sealedWalk, R3-B1).
func (g *ManifestStorageGuard) aliasUnshown(ctx context.Context, k int, alias string, o *ownData) (why, failed error) {
	over, err := g.storedOverAs(ctx, k, o.key, o.stored, o.enc, false)
	if err != nil || !over {
		return nil, err
	}
	sm := g.manifestOf(ctx, g.chain.versions[k].id)
	written, _ := g.manifestWritten(ctx, sm)
	who := "reader"
	if g.writing {
		who = "writer"
	}
	return fmt.Errorf("upload %s's manifest %s records its data under %s, an alias this %s couldn't resolve "+
		"(kms:DescribeKey: %v), and its data object s3://%s/%s is stored %s, which S3 dates after that manifest, stored "+
		"%s, on %s. Genuine data is stored before its manifest, and anyone who may write to the bucket can store an "+
		"object under a key they may use, so that data shows nothing of the key the alias names; give this %s "+
		"kms:DescribeKey on the alias to judge the version by that key", sm.uploadID, sm.location, alias, who,
		g.aliases[alias].why, g.bucket, o.key, o.enc, sm.enc, written.UTC().Format(time.RFC3339), who), nil
}

// manifestWritten returns when S3 stored plaintext manifest sm: as the read
// dated it, or by a HEAD of it (stat). ok is false when that isn't known.
func (g *ManifestStorageGuard) manifestWritten(ctx context.Context, sm *storedManifest) (time.Time, bool) {
	if !sm.src.Stored.IsZero() {
		return sm.src.Stored, true
	}
	g.stat(ctx, sm)
	return sm.written, sm.err == nil && sm.found && !sm.written.IsZero()
}

// keyInPlay reports whether a KMS key is chain version i's, which data
// stored over may erase the evidence of (#2397): its manifest records one
// (data_kms_key_id), or is stored under one, as a bucket whose default
// encryption is SSE-KMS stores it.
func (g *ManifestStorageGuard) keyInPlay(ctx context.Context, i int) bool {
	if g.chain.versions[i].claim != "" {
		return true
	}
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	g.stat(ctx, sm)
	return sm.err == nil && sm.found && sm.enc.KMS()
}

// storedOverError is the failure to judge chain version i by its data when
// each of its data objects found, over, was stored over (storedOver), the
// first of them stored as enc.
func (g *ManifestStorageGuard) storedOverError(ctx context.Context, i int, over []string, enc ObjectEncryption) error {
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	written, _ := g.manifestWritten(ctx, sm)
	more := ""
	if len(over) > 1 {
		more = fmt.Sprintf(" (and %d more of its data objects)", len(over)-1)
	}
	if enc.KMS() {
		// #2562: under another key than its manifest, which records none,
		// is stored under, it shows nothing of the key the upload's data was
		// stored under either: anyone who may write to the bucket can store
		// an object under a key they may use.
		return fmt.Errorf("%w: upload %s's data object s3://%s/%s%s is stored %s, and S3 dates it after its "+
			"manifest %s, stored %s, which records no key and isn't stored under that one. Genuine data is stored before "+
			"its manifest, so this shows nothing of how the upload's data was stored. If you copied the dataset, or "+
			"stored its objects again, store them all, its manifests too, under its KMS key (with --sse aws:kms "+
			"--sse-kms-key-id KEY) for it to be judged by them", ErrDataStoredOver, sm.uploadID, g.bucket, over[0], more,
			enc, sm.location, written.UTC().Format(time.RFC3339))
	}
	// #2404 review item 5: a dataset under a KMS key copied to a bucket whose
	// default encryption is SSE-S3 (aws s3 sync, S3 Batch Operations,
	// DataSync), or stored again in place without --sse aws:kms, is refused
	// so too: nothing tells it from data stored over. The message says so,
	// and how to store it so it reads.
	return fmt.Errorf("%w: upload %s's data object s3://%s/%s%s is stored outside KMS, and S3 dates it after its "+
		"manifest %s, stored %s. Genuine data is stored before its manifest, so this shows nothing of how the "+
		"upload's data was stored. If you copied the dataset, or stored its objects again, outside KMS, store them "+
		"under its KMS key (with --sse aws:kms --sse-kms-key-id KEY) for it to be judged by them", ErrDataStoredOver,
		sm.uploadID, g.bucket, over[0], more, sm.location, written.UTC().Format(time.RFC3339))
}

// headResult is what headData found for a data object key.
type headResult struct {
	at  string
	out *s3.HeadObjectOutput
	err error
}

// headData HEADs data object key and, when it isn't there or S3 refuses the
// HEAD, the object at each of the other keys a read looks for it at, in turn
// (alternatesOf: #1105, #1637). at is the key the object was found at. The
// error names the key; when the object is at none of them, it is the first
// HEAD of an alternate that failed otherwise, else a refusal when any HEAD was
// refused, and NotFound when the object is at none of the keys. It HEADs each
// key once a guard, and answers again from what it found (#2396 item 2).
func (g *ManifestStorageGuard) headData(ctx context.Context, key string) (at string, out *s3.HeadObjectOutput, err error) {
	if r, ok := g.heads[key]; ok {
		return r.at, r.out, r.err
	}
	at, out, err = g.headDataOnce(ctx, key)
	if g.heads != nil {
		g.heads[key] = headResult{at: at, out: out, err: err}
	}
	return at, out, err
}

// headDataOnce is headData's HEADs of key and its alternates.
func (g *ManifestStorageGuard) headDataOnce(ctx context.Context, key string) (at string, out *s3.HeadObjectOutput, err error) {
	head := func(k string) (*s3.HeadObjectOutput, error) {
		out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(g.bucket), Key: aws.String(k)})
		if err != nil {
			return nil, fmt.Errorf("HEAD s3://%s/%s: %w", g.bucket, k, err)
		}
		return out, nil
	}
	if out, err = head(key); err == nil {
		return key, out, nil
	}
	if !isNotFound(err) && !isAccessDenied(err) {
		return "", nil, err
	}
	var denied, failed error
	if isAccessDenied(err) {
		denied = err
	}
	for _, alt := range g.alternatesOf(key) {
		aout, aerr := head(alt)
		switch {
		case aerr == nil:
			return alt, aout, nil
		case isNotFound(aerr):
		case isAccessDenied(aerr):
			if denied == nil {
				denied = aerr
			}
		case failed == nil:
			failed = aerr
		}
	}
	switch {
	case failed != nil:
		return "", nil, failed
	case denied != nil:
		return "", nil, denied
	}
	return "", nil, err
}

// alternatesOf returns the other keys data object key may be stored at, in
// the order a read tries them (ObjectKeys.Alternates): its pre-#1012 twin
// (#1105), then, for an object the chain names, the key the resolution before
// #1637 named for it (#1665).
func (g *ManifestStorageGuard) alternatesOf(key string) []string {
	if g.chain != nil {
		if alts, ok := g.chain.alts[key]; ok {
			return alts
		}
	}
	if legacy, ok := LegacySlashedKey(g.prefix, key); ok {
		return []string{legacy}
	}
	return nil
}

// resolvedOf returns the key of the data object the chain names whose
// PriorObjectKey is key, where a read may find it (#1665), and key when it is
// no such key: the object at a prior key is that object, and in that
// object's version's root, which the prior key may not be.
func (g *ManifestStorageGuard) resolvedOf(key string) string {
	if g.chain != nil {
		if r, ok := g.chain.resolved[key]; ok {
			return r
		}
	}
	return key
}

// namersOf returns the versions that name data object key under another
// version's root. Without a chain that is the upload read, which is all the
// guard knows named it.
func (g *ManifestStorageGuard) namersOf(key string) []string {
	if g.chain == nil {
		return []string{g.uploadID}
	}
	key = g.resolvedOf(key)
	if rest, ok := strings.CutPrefix(key, legacyUploadsPrefix(g.prefix)); ok {
		key = UploadsPrefix(g.prefix) + rest // the legacy twin of a key the chain names (#1105)
	}
	return g.chain.foreign[key]
}

// verdict returns sm's refusal for data object key stored as enc, on date
// stored, once per version and encryption. An encrypted manifest is judged by
// the key it is sealed under (sealedVerdict, #2300), which alone needs the
// date.
func (g *ManifestStorageGuard) verdict(ctx context.Context, sm *storedManifest, key string, enc ObjectEncryption, stored time.Time) error {
	if sm.encrypted {
		return g.sealedVerdict(ctx, sm, key, enc, stored)
	}
	if v, ok := sm.verdicts[enc]; ok {
		return v
	}
	g.stat(ctx, sm)
	v := g.judge(sm, key, enc, "")
	sm.verdicts[enc] = v
	return v
}

// stat reads how the manifest object the read used is stored, once.
func (g *ManifestStorageGuard) stat(ctx context.Context, sm *storedManifest) {
	if !sm.pending {
		return
	}
	sm.pending = false
	out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(sm.src.Bucket), Key: aws.String(sm.src.Key)})
	if err != nil {
		sm.err = fmt.Errorf("HEAD %s: %w", sm.location, err)
		return
	}
	sm.enc = ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	sm.written = aws.ToTime(out.LastModified)
}

// judge returns the refusal of sm for data object key stored as enc, or nil.
// over is the version sm's builds on when that version's manifest is
// encrypted (encryptedParentOf, #2232).
func (g *ManifestStorageGuard) judge(sm *storedManifest, key string, enc ObjectEncryption, over string) error {
	refusal := &UnauthenticatedManifestError{UploadID: sm.uploadID, Location: sm.location, Manifest: sm.enc,
		Data: enc, DataKey: key, DataUploadID: g.versionOf(key), Err: sm.err, Over: over}
	refusal.storeAgain, refusal.Unseen = g.ownUnseen(sm.uploadID, refusal.DataUploadID)
	switch {
	case sm.err != nil:
		return g.headFailed(sm, refusal)
	case !sm.found:
		refusal.Err = errors.New("no manifest object for it was found")
	case sm.enc.KMS() && sm.enc.KMSKeyID == enc.KMSKeyID:
		if over != "" {
			v, _ := g.keyOver(sm, over) // #2421 review
			return v
		}
		return nil
	case over != "" && sm.enc.KMS() && sm.written.Before(plaintextOverEncryptedSince):
		if v, changed := g.keyOver(sm, over); changed {
			return v // #2421 review: a change of key, not a note
		}
		g.notes = append(g.notes, writtenOverEncrypted(refusal.stored(), over, sm.written))
		return nil
	case sm.written.Before(g.since):
		g.notes = append(g.notes, fmt.Sprintf("upload %s's data is stored %s, and its plaintext manifest %s is stored %s. "+
			"It was written on %s, before v0.44.0, when CargoShip stored the manifest of a --kms-key-id upload that way, "+
			"so nothing shows whether it replaced an encrypted manifest", sm.uploadID, enc, sm.location, sm.enc,
			sm.written.UTC().Format(time.DateOnly)))
		return nil
	}
	if over == "" {
		// #2562: what it refused of data stored as enc, also when Trust
		// notes it instead, for the walk of a version sealed over it
		// (sealedWalk).
		if sm.refusals == nil {
			sm.refusals = map[ObjectEncryption]*UnauthenticatedManifestError{}
		}
		sm.refusals[enc] = refusal
	}
	return g.refuse(refusal)
}

// ownUnseen is, when chain version id is judged by data of upload of, why
// none of id's own data under a KMS key was seen (unseenOf, #2570), and the
// way out when it is missing (storeAgain, #2591 review, n2); why is nil when
// of is id, when id's own data was seen or never looked for, or when a HEAD
// of it failed otherwise, which is judged as such.
func (g *ManifestStorageGuard) ownUnseen(id, of string) (storeAgain string, why error) {
	if g.chain == nil || of == id {
		return "", nil
	}
	i, ok := g.chain.index[id]
	if !ok {
		return "", nil
	}
	o := g.own[i]
	if o == nil || o.found || o.key == "" || o.err != nil {
		return "", nil
	}
	way := fullVersionWays
	if g.trustIn != "" {
		way = fleetFullVersionWay
	}
	return fmt.Sprintf("store them again, %s, or write a full version, which builds on none %s",
		underRecorded(g.chain.versions[i].claim), way), g.unseenOf(o)
}

// headFailed is the verdict on sm, whose manifest object's HEAD failed
// (sm.err), once, however many of its objects the read judges (judge), and
// from however many walks (judgeClaim): the version's (#2404 review round 5,
// nit 3; round 6, I1). A failure S3 or the network may not repeat leaves it
// unchecked, as one of a HEAD of its data does (judgeChain); any other is
// refusal, refused as any refusal of the version is (refuse).
func (g *ManifestStorageGuard) headFailed(sm *storedManifest, refusal *UnauthenticatedManifestError) error {
	if !sm.failedDone {
		sm.failedDone = true
		switch {
		case g.writing && g.trust && !sm.encrypted:
			// #2404 review round 7, nit 1: a writer, which reads no data,
			// notes it in the words it gives it in (forWriter).
			g.trustedPlaintext = true
			g.trustedPlaintextOf(sm.uploadID)
			g.notes = append(g.notes, fmt.Sprintf("trusted on request: %v: upload %s: %v", ErrManifestUnchecked,
				sm.uploadID, sm.err))
		case passingFailure(sm.err):
			sm.failed = g.uncheckedOf(sm, sm.err)
		default:
			sm.failed = g.refuse(refusal)
		}
	}
	return sm.failed
}

// refuse records refusal, or with Trust, notes it, and returns what it
// recorded.
func (g *ManifestStorageGuard) refuse(refusal *UnauthenticatedManifestError) error {
	if g.trust {
		refusal.trusted = true // #2591 review, n3
		g.trustedPlaintext = true
		g.trustedPlaintextOf(refusal.UploadID)
		g.notes = append(g.notes, "trusted on request: "+refusal.Error())
		return nil
	}
	g.refused = append(g.refused, refusal)
	return refusal
}

// unchecked records that chain version id wasn't judged, for lookup, a HEAD
// of the data it decides that failed as S3 or the network may not fail again
// (passingFailure), and returns it. The flag that gets past a refusal of its
// manifest gets past it too, with a note, as it got past the refusal it was:
// --trust-manifest-key naming the key an encrypted one is sealed under,
// --trust-plaintext-manifest for a plaintext one.
func (g *ManifestStorageGuard) unchecked(ctx context.Context, id string, lookup error) error {
	return g.uncheckedOf(g.manifestOf(ctx, id), lookup)
}

// uncheckedOf is unchecked for sm, the version's manifest: lookup is a HEAD
// of the data it decides, or of the manifest object itself (judge), that
// failed so.
func (g *ManifestStorageGuard) uncheckedOf(sm *storedManifest, lookup error) error {
	id := sm.uploadID
	e := &ManifestUncheckedError{UploadID: id, Location: sm.location, Err: lookup}
	trusted := g.trust && !sm.encrypted
	if sm.encrypted {
		trusted = slices.ContainsFunc(g.trustKeys, func(k string) bool { return encryption.SameKey(k, sm.src.KeyID) })
	}
	if trusted {
		g.trustedPlaintext = g.trustedPlaintext || !sm.encrypted
		g.trustedKeys = g.trustedKeys || sm.encrypted
		if !sm.encrypted {
			g.trustedPlaintextOf(id)
		}
		g.notes = append(g.notes, fmt.Sprintf("trusted on request: upload %s's manifest %s couldn't be checked against "+
			"how the data it reads is stored: %v", id, sm.location, lookup))
		return nil
	}
	g.refused = append(g.refused, e)
	return e
}

// refuseKey records refusal, of an encrypted manifest (#2300), or notes it
// when the key it is sealed under is one TrustKeys names, and returns what it
// recorded. Trust (--trust-plaintext-manifest) doesn't touch it. A refusal of
// a change of key (keyChange) is noted only when TrustKeys names both keys
// (#2415): a read charged the change to the newer version's key alone, so
// trusting the operator's own key accepted a version under it built on one
// sealed, or whose data is stored, under any other key.
func (g *ManifestStorageGuard) refuseKey(refusal *ManifestKeyError) error {
	if refusal.TrustIn == "" {
		refusal.TrustIn = g.trustIn // #2430 review 2, R1
	}
	k := g.trustedKey(refusal.Key)
	switch {
	case k == "":
	case !refusal.keyChange():
		what := refusal.Err
		if what == nil {
			what = errors.New(refusal.judged())
		}
		g.trustedKeys = true
		g.notes = append(g.notes, fmt.Sprintf("trusted on request (%s): upload %s's encrypted manifest %s is sealed "+
			"under KMS key %s: %v", g.trustedBy(k), refusal.UploadID, refusal.Location, refusal.Key, what))
		return nil
	default:
		if w := g.trustedKey(refusal.Want); w != "" {
			g.trustedKeys = true
			g.notes = append(g.notes, fmt.Sprintf("trusted on request (%s): upload %s's encrypted manifest %s is sealed "+
				"under KMS key %s, and %s", g.trustedBy(w+" and "+k), refusal.UploadID, refusal.Location, refusal.Key,
				refusal.judged()))
			return nil
		}
	}
	g.refused = append(g.refused, refusal)
	return refusal
}

// trustedBy says what trusted k, keys of TrustKeys, for a note:
// --trust-manifest-key, or the list TrustListedIn names (#2430 review N1;
// review 2, R1, for a read's refusal too).
func (g *ManifestStorageGuard) trustedBy(k string) string {
	if g.trustIn != "" {
		return g.trustIn + " lists " + k
	}
	return "--trust-manifest-key " + k
}

// trustedKey returns the key TrustKeys names that is key; "" when none is.
func (g *ManifestStorageGuard) trustedKey(key string) string {
	if key == "" {
		return ""
	}
	if i := slices.IndexFunc(g.trustKeys, func(k string) bool { return encryption.SameKey(k, key) }); i >= 0 {
		return g.trustKeys[i]
	}
	return ""
}

// judgeSealed judges chain version i, whose manifest is encrypted, by the KMS
// key its envelope is sealed under (#2300), once: see ManifestStorageGuard.
// The walk it returns is judgeVersion's: its refusal, a HEAD that failed, or
// when no key at or below the version it builds on was found, the versions
// whose data wasn't seen, against which it is judged as their data is read.
// A version whose key the read didn't learn is refused (sealedLink); one
// located but not read isn't judged, as it decides nothing read.
func (g *ManifestStorageGuard) judgeSealed(ctx context.Context, i int) walk {
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	if sm.sealed == nil {
		w := g.sealedWalk(ctx, i, sm)
		sm.sealed = &w
	}
	return *sm.sealed
}

// sealedWalk is judgeSealed's judgement, of version i, whose manifest is sm.
// A HEAD of the data it is judged against that fails is a refusal, as it is
// of a plaintext version (judgeChain): nothing else shows the key is the
// dataset's.
func (g *ManifestStorageGuard) sealedWalk(ctx context.Context, i int, sm *storedManifest) walk {
	key := sm.src.KeyID
	if key == "" {
		return walk{verdict: g.sealedLinkVerdict(ctx, i)} // #2300 review
	}
	// The version it builds on, when its manifest is encrypted, shows the
	// dataset's key, for no request. One sealed under it was written by
	// someone who may use the dataset's key, whatever its data; each object
	// read through it is still judged (sealedVerdict).
	v := g.chain.versions[i]
	j, inChain := g.chain.index[v.parent]
	inChain = inChain && v.parent != ""
	if inChain {
		if pm := g.manifestOf(ctx, v.parent); pm.encrypted && pm.src.KeyID != "" {
			return walk{verdict: g.sealedLinkVerdict(ctx, i)}
		}
	}
	// Otherwise its own data, which its writer stored under the key it
	// sealed it with: under another, or outside KMS (#2300 review), it is
	// refused, unless it was stored before v0.44.0 (refuseSealedData).
	var w walk
	var own error // #2541: a HEAD of its own data that failed
	switch o := g.ownOf(ctx, i); {
	case o.err != nil && !inChain:
		return g.failedWalk(ctx, i, o.err)
	case o.err != nil:
		own = o.err
	case o.found:
		if verdict := g.sealedVerdict(ctx, sm, o.key, o.enc, o.stored); verdict != nil {
			return walk{verdict: verdict}
		}
		w.found = true // #2300 review: as judgeVersion has it, for CheckHead
	case o.key != "":
		w.unseen = append(w.unseen, i)
	}
	if !inChain {
		return w
	}
	// And the key of each data under a KMS key at or below the plaintext
	// version it builds on, down to the first encrypted version there, and
	// that one's key. Data outside KMS there shows no key: a dataset written
	// without one may be encrypted from a version on. Nor does data under
	// another key whose version was stored before v0.44.0, which may be under
	// the bucket's default key (#946): that is noted, and the walk goes on
	// below it.
	//
	// #2515: each key, not the first. A plaintext version, and the data it
	// names under a key, is what anyone who may write to the bucket and use
	// that key stores: one under the key they seal under, over the dataset's
	// versions under its own key, made a version sealed under their key pass
	// every read, a change of key that only their own objects showed. Data
	// under the seal key no longer ends the walk; a key below it that isn't
	// the seal key is refused unless both keys are trusted, as any change of
	// key is (#2415). A dataset's own move to a new key through a plaintext
	// sync is refused so too, as its move straight to a version sealed under
	// the new key is.
	//
	// #2541: and past what shows no key for a failure. A HEAD that failed
	// ended the walk with a refusal of this version's key alone, which
	// --trust-manifest-key naming it got past, and with it each key below: a
	// change of key trusted with one key. Anyone who may write to the bucket
	// can make such a HEAD fail for good, by storing an object over the data
	// with SSE-C, which S3 answers a HEAD without the customer key with 400, or
	// store the data over (#2397). So the walk goes on, and judges the keys
	// below. The key of a version's data below that a HEAD couldn't show, or
	// that was stored over, isn't shown, and no flag can name a key that
	// isn't: that is left unchecked, whatever is trusted (hidden), beside a
	// refusal the walk reaches. Its own data's HEAD that failed, and a HEAD of
	// a manifest below whose data is outside KMS, show no key below: a refusal
	// the walk reaches stands for them, and otherwise they are this version's,
	// as before.
	//
	// #2569: and so is a version below none of whose data is seen, missing or
	// a HEAD of it S3 refused. It shows no key either (#1634), so with every
	// version below unseen the walk passed on the seal key alone, and anyone
	// who may delete objects in the bucket made a version sealed under their
	// key, over the dataset's own, read for its own data, the plant's payload.
	// #2559 left such a version's data to be judged as it was read, which
	// judged only that data. It is left unchecked now, whatever is trusted
	// (hidden), as for a HEAD that failed: a genuine dataset that lost a
	// version's sampled objects reads through a version sealed over it once
	// they are stored again, or from a full version. A version's own data
	// unseen is its own, judged as it is read (walk.unseen), as before.
	refusal := ManifestKeyError{UploadID: sm.uploadID, Location: sm.location, Key: key, Parent: v.parent}
	var unshown *UnauthenticatedManifestError // a manifest below refused, and trusted, for its data outside KMS
	var aliasHidden error                     // #2585 review round 2, R2-B1: data under the seal key that shows none (aliasUnshown)
	keyUnshown := false                       // #2562: a manifest below refused, and trusted, for its data under the seal key
	matched := false                          // data under the seal key was found
	var hiddenAt string                       // #2541: the first version below whose data's key wasn't shown
	var hiddenErr, unclaimed error            // why; a manifest HEAD below that failed (claimVerdict)
	hiddenUnseen := false                     // #2569: hiddenAt's data wasn't seen
	hiddenDenied := false                     // S3 refused the HEAD of it (#2573 review round 2, N5)
	var failedBelow error                     // a HEAD below hiddenAt that failed too (walk.below)
	var rotation string                       // a deletion-only version below whose manifest a HEAD couldn't check (rotatedTo)
	var rotationErr error                     // that HEAD's failure
	// hideBelow records that err left the key of version below's data
	// unshown: the first such is hiddenAt, and a failure below it that a
	// retry may get past is failedBelow.
	hideBelow := func(below string, err error) {
		switch {
		case hiddenAt == "":
			hiddenAt, hiddenErr = below, err
		case failedBelow == nil && !errors.Is(err, ErrDataStoredOver):
			failedBelow = err
		}
	}
	// ended is the walk, however it ends: refused for verdict, or passed
	// as res. #2559 review, R1: its own data it didn't see is left to be
	// judged as that data is read (walk.unseen), on every way it passes, a
	// HEAD that failed that is this version's failure, which a trust flag may
	// get past, too.
	ended := func(verdict error, res walk) walk {
		var hidden error
		if hiddenAt != "" {
			hidden = g.uncheckedBelow(sm, hiddenAt, hiddenErr, hiddenUnseen, hiddenDenied)
		}
		switch {
		case verdict != nil:
			return walk{verdict: verdict, hidden: hidden, below: failedBelow}
		case hidden != nil:
			return walk{verdict: hidden, below: failedBelow}
		case own != nil:
			res = g.failedWalk(ctx, i, own)
		case unclaimed != nil:
			res = g.failedWalk(ctx, i, unclaimed)
		}
		res.unseen = w.unseen
		return res
	}
	for k := j; k < len(g.chain.versions); k++ {
		below := g.chain.versions[k].id
		pm := g.manifestOf(ctx, below)
		if pm.encrypted && pm.src.KeyID != "" {
			if encryption.SameKey(pm.src.KeyID, key) {
				return ended(nil, walk{found: true})
			}
			refusal.Want, refusal.Below, refusal.Sealed = pm.src.KeyID, below, true
			return ended(g.refuseKey(&refusal), walk{found: true})
		}
		switch rotated, err := g.rotatedTo(ctx, k, key); {
		case err != nil && rotation == "":
			// #2507 review round 2, M1: it shows nothing either way, so
			// the walk goes on. Ending the walk here made it a refusal for
			// the HEAD alone, which trusting the key this version is
			// sealed under got past, and --trust-plaintext-manifest past
			// the version's own check: a key change that needs both keys
			// trusted was trusted with one.
			rotation, rotationErr = below, err
		case rotated:
			// #2501, and #2515: as data under the seal key, and on below
			// it. Ending the walk here made a deletion-only version planted
			// under the planter's key, over the dataset's versions under its
			// own, pass every read of a version sealed under that key.
			matched = true
			continue
		}
		switch o := g.ownOf(ctx, k); {
		case o.err != nil:
			hideBelow(below, o.err)
		case o.found && o.enc.KMS():
			// #2586: and each other key its samples are under, a change of
			// key, as data under another key below is. One under the seal
			// key shows no other: o is judged against it.
			others, err := g.otherKeysOf(ctx, k, o)
			if err != nil {
				hideBelow(below, err)
			}
			for _, x := range others {
				if encryption.SameKey(x.enc.KMSKeyID, key) {
					continue
				}
				r := refusal
				r.Want, r.Below, r.DataKey, r.Beside, r.BesideKey = x.enc.KMSKeyID, below, x.key, o.key, o.enc.KMSKeyID
				r.BesideRecorded, r.BesideRecordedAs, _ = g.recordedKey(ctx, k) // #2598 review, M2
				if verdict := g.refuseSealedData(ctx, pm, &r, x.stored); verdict != nil {
					return ended(verdict, walk{})
				}
			}
			if encryption.SameKey(o.enc.KMSKeyID, key) {
				recorded, alias, differs, err := g.recordedKeyDiffers(ctx, k, pm, o)
				switch {
				case err != nil:
					// #2582 review round 3, N2: the alias its manifest
					// records wasn't resolved, for a failure other than a
					// denial or the alias not found (round 4, R3-N1), so
					// the key it names isn't shown.
					hideBelow(below, err)
					w.found = true
					continue
				case differs:
					// #2575: and the key its manifest records, which isn't.
					r := refusal
					r.Want, r.Below, r.DataKey, r.Found, r.RecordedAs = recorded, below, o.key, o.enc.KMSKeyID, alias
					if verdict := g.refuseKey(&r); verdict != nil {
						return ended(verdict, walk{})
					}
				}
				// #2562: unless the version's own check refuses its
				// manifest for how that data is stored. Trusted on
				// request, that data still shows nothing of the version's
				// key, as data outside KMS doesn't: someone who stored
				// junk under their key over it, and its manifest again
				// outside KMS after the junk, made a version they sealed
				// under that key pass a read with
				// --trust-plaintext-manifest alone.
				if verdict := g.verdict(ctx, pm, o.key, o.enc, o.stored); verdict != nil {
					return ended(verdict, walk{}).cut(k, key)
				}
				if refused := pm.refusals[o.enc]; refused != nil {
					if unshown == nil {
						unshown = refused
					}
					// #2585 review round 3, M3: a match below doesn't pass it
					// (keyUnshown), as it passes one for data outside KMS
					// (#2404 review 2, #2515). Someone who stored junk under
					// the seal key over it, and its manifest again outside KMS
					// after the junk, made a version they sealed under that
					// key, over a dataset whose older versions are under it,
					// read with --trust-plaintext-manifest alone (H2).
					keyUnshown = true
					if recorded == "" && alias != "" {
						// M1: and the alias reason, when it holds too.
						switch why, failed := g.aliasUnshown(ctx, k, alias, o); {
						case failed != nil:
							hideBelow(below, failed)
						case why != nil && aliasHidden == nil:
							aliasHidden = why
						}
					}
					w.found = true
					continue
				}
				if recorded == "" && alias != "" {
					// #2585 review round 2, R2-B1: an alias this reader
					// couldn't resolve, over data dated after its manifest,
					// shows no key, as data below a manifest that records
					// none doesn't: the seal key is named, or the alias
					// resolved.
					why, failed := g.aliasUnshown(ctx, k, alias, o)
					switch {
					case failed != nil:
						hideBelow(below, failed)
						w.found = true
						continue
					case why != nil:
						if aliasHidden == nil {
							aliasHidden = why
						}
						w.found = true
						continue
					}
				}
				matched = true // #2515: and on below it
				continue
			}
			r := refusal
			r.Want, r.Below, r.DataKey = o.enc.KMSKeyID, below, o.key
			if verdict := g.refuseSealedData(ctx, pm, &r, o.stored); verdict != nil {
				return ended(verdict, walk{})
			}
			switch recorded, alias, differs, err := g.recordedKeyDiffers(ctx, k, pm, o); {
			case err != nil:
				hideBelow(below, err) // #2582 review round 3, N2
			case differs:
				// #2575: trusted, or its age excused, and the key its
				// manifest records, which isn't its data's either.
				r := refusal
				r.Want, r.Below, r.DataKey, r.Found, r.RecordedAs = recorded, below, o.key, o.enc.KMSKeyID, alias
				if verdict := g.refuseKey(&r); verdict != nil {
					return ended(verdict, walk{})
				}
			}
			w.found = true
		case o.found:
			if why := g.outsideRecorded(ctx, k, o); why != nil {
				// #2582 review round 2, B2: outside KMS while its manifest
				// records a key, it was stored again, and shows nothing of
				// the version's key, which no flag can name.
				if hiddenAt == "" {
					hiddenAt, hiddenErr = below, why
				}
				w.found = true
				continue
			}
			// #2404 review item 4: outside KMS, it shows no key, unless how
			// its manifest is stored refuses it.
			refused, lookup, verdict := g.claimVerdict(ctx, k)
			switch {
			case verdict != nil:
				return ended(verdict, walk{}).cut(k, key)
			case lookup != nil:
				// #2404 review round 6, I1: trusted on request, its
				// manifest still shows nothing of this version's key, as
				// when a HEAD of its data fails.
				if unclaimed == nil {
					unclaimed = lookup
				}
			}
			if unshown == nil {
				unshown = refused
			}
			w.found = true
		case o.key != "" && hiddenAt == "":
			// #2569: above a match or below it, whatever is trusted.
			hiddenAt, hiddenErr, hiddenUnseen, hiddenDenied = below, g.unseenOf(o), true, o.denied != nil
		}
	}
	if matched && aliasHidden == nil && !keyUnshown {
		// Data under the seal key was found, which CheckHead doesn't
		// report as missing. #2585 review round 3, R3-B1 (M1): not past data
		// under it that shows none, which a version further below under the
		// seal key passed with no flag (H1), as it passed data a version's own
		// check refused, trusted on request (M3, H2). A refusal for data
		// outside KMS below is passed, as before (#2404 review 2, #2515).
		return ended(nil, walk{found: true})
	}
	// Nothing at or below the version it builds on shows a key. #2404 review
	// 2: when that is because a manifest there was refused for its data
	// outside KMS, and trusted on request, this version's key is refused for
	// it: --trust-plaintext-manifest trusts no key, and accepted a version
	// planted over junk and a manifest stored again. #2562: so it is for one
	// refused for its data under this version's key.
	if unshown != nil || aliasHidden != nil {
		r := refusal
		// #2585 review round 3, M1: the alias's reason first, which names
		// its other way past, kms:DescribeKey on the alias.
		r.Err = aliasHidden
		if aliasHidden == nil {
			r.Err = unshown
		}
		// #2507 review round 2, M1: a retry that shows that version stored
		// under this version's key passes it. A key that is shown below is
		// judged whatever that version shows (#2515), so no other refusal
		// names it. #2585 review round 4: nor one a match doesn't pass (M1,
		// M3), which that retry wouldn't pass either.
		if aliasHidden == nil && !keyUnshown {
			r.Rotation, r.RotationErr = rotation, rotationErr
		}
		r.ShownBelow = matched // R4-n3
		if verdict := g.refuseKey(&r); verdict != nil {
			return ended(verdict, walk{})
		}
	}
	return ended(nil, w)
}

// recordedKeyDiffers reports whether the KMS key chain version k's
// plaintext manifest pm records its data under isn't the key S3 reports its
// data object o stored under (#2575). Below a version sealed over plaintext
// ones the walk judged each version by the key its data is under (#2515), and
// never by the key its manifest records, so someone who may store objects
// stored the data a version's HEAD finds again under their key, and its
// manifest, as it was, under that key too, and a version they sealed under
// it over the dataset's read with no flag (#2573 review, probe E2): the data
// matched the seal key, and the version's own check passed its manifest
// stored under the key of its data. The two keys disagree, which is the
// evidence, and is judged as the change of key it shows, from the key the
// manifest records to the key its data is under. A manifest that records no
// key, or an alias, which names no one key (#2421 review 4), shows nothing
// to compare, as before, and neither does data stored, with its version's
// manifest, before v0.44.0, when CargoShip stored a --kms-key-id upload's
// data under the bucket's default key (#946).
//
// A manifest stored again that records the key its data is stored under, or
// no key, shows nothing either (probes E3 and J3) when every sampled object of
// the version was stored again under that key too: a plaintext manifest has no
// integrity of its own, so only the bucket's controls close that. One object
// stored again, while the version's other samples are under the dataset's
// key, is a change of key below a sealed version (otherKeysOf, #2586).
//
// #2582 review round 2, B1: a manifest that records an alias, as the docs
// give --kms-key-id, is judged by the key the alias names now
// (recordedKey), so an alias re-pointed since the version was stored is a
// change of key too, as a rotation is. recorded is the key it is judged by,
// and alias the alias, when the manifest records one. err is a resolution of
// the alias that failed for a reason other than a denial or the alias not
// found (round 3, N2; round 4, R3-N1): the version is then left unchecked, not
// judged as before.
func (g *ManifestStorageGuard) recordedKeyDiffers(ctx context.Context, k int, pm *storedManifest,
	o *ownData) (recorded, alias string, differs bool, err error) {
	recorded, alias, err = g.recordedKey(ctx, k)
	if err != nil || recorded == "" || encryption.SameKey(recorded, o.enc.KMSKeyID) {
		return recorded, alias, false, err
	}
	return recorded, alias, !g.before(o.stored) || !g.storedBefore(ctx, pm), nil
}

// recordedKey returns the KMS key chain version k's manifest records its
// data under, as one key: the key ARN or key ID it records, or, for an alias,
// alias, the key KMS reports the alias names now (resolveAlias). It is ""
// when the manifest records none, or an alias that couldn't be resolved; err
// is set, an AliasUnresolvedError, when that was for a failure other than a
// denial or the alias not found (round 4, R3-N1).
//
// #2582 review round 3, N1: a writer's own key as it is given, an alias
// included, is returned as it is, which the writer judges as its own
// (WriterKeys): the writer resolved it itself, with the request it seals
// under it with, and a write-only writer may make no kms:DescribeKey, as the
// policy `ghostship init --mint` mints allows none. Such a writer was refused
// each cycle that sealed over its own plaintext versions recording the alias.
func (g *ManifestStorageGuard) recordedKey(ctx context.Context, k int) (key, alias string, err error) {
	v := g.chain.versions[k]
	switch {
	case encryption.NamesOneKey(v.claim) || g.writerKey(v.claim):
		return v.claim, "", nil
	case !isKMSAlias(v.claim):
		return "", "", nil
	}
	key, err = g.resolveAlias(ctx, v.id, v.claim)
	return key, v.claim, err
}

// aliasResolution is what resolveAlias found of an alias: the key it names
// now, or err, an AliasUnresolvedError; neither for one the reader or
// writer may not resolve, which was noted, why (#2585 review round 2,
// R2-B1).
type aliasResolution struct {
	arn      string
	err, why error
}

// ErrAliasUnresolved marks a KMS alias a version's manifest records its data
// under that kms:DescribeKey couldn't resolve, for a failure other than its
// being denied or the alias not found (#2582 review round 3, N2; round 4,
// R3-N1), an AliasUnresolvedError. The versions sealed over it are left
// unchecked until it is resolved, as for a HEAD of their data that failed
// (#2541).
var ErrAliasUnresolved = errors.New("the KMS alias its manifest records couldn't be resolved")

// AliasUnresolvedError is kms:DescribeKey's failure, Err, to resolve Alias,
// the KMS alias upload UploadID's manifest records its data under, for any
// reason but a denial or the alias not found, which are noted (#2582 review
// round 4, R3-N1: fail closed). It is an ErrAliasUnresolved. Passing says
// the failure is one KMS or the network may not repeat (a throttle, a 5xx,
// no answer), which running the command again may get past. Any other one
// (an expired token, a TLS failure, an answer that names no key, a cancelled
// request) fails the same way until what it names is fixed.
type AliasUnresolvedError struct {
	UploadID, Alias string
	Err             error
	Passing         bool
}

// Error names the alias, the version that records it, and the failure.
func (e *AliasUnresolvedError) Error() string {
	return fmt.Sprintf("%v: upload %s's manifest records its data under %s, and kms:DescribeKey of it failed: %v",
		ErrAliasUnresolved, e.UploadID, e.Alias, e.Err)
}

// Unwrap returns ErrAliasUnresolved and the failure.
func (e *AliasUnresolvedError) Unwrap() []error { return []error{ErrAliasUnresolved, e.Err} }

// aliasRepeats reports whether err holds an AliasUnresolvedError whose
// failure a retry gets again (Passing false).
func aliasRepeats(err error) bool {
	var a *AliasUnresolvedError
	return errors.As(err, &a) && !a.Passing
}

// isKMSAlias reports whether id is a KMS alias, by name or by ARN.
func isKMSAlias(id string) bool {
	return strings.HasPrefix(id, "alias/") || strings.HasPrefix(id, "arn:") && strings.Contains(id, ":alias/")
}

// resolveAlias returns the key ARN alias names now, as kms:DescribeKey
// reports it, once per alias (#2582 review round 2, B1), for the version id
// whose manifest records it; "" when it can't be resolved, which is noted
// once: the version is then judged as before, by its data's key alone, which
// doesn't show data stored again under another key with its manifest. That is
// for a reader that may not resolve it: kms:DescribeKey denied, the alias not
// found, or no KMS client. Round 3, N2: a failure KMS or the network may not
// repeat (kmsPassingFailure) is err instead, an AliasUnresolvedError, which
// leaves the version unchecked: noting it let a read that KMS throttled pass
// what the alias would have shown. Round 4, R3-N1: so is any other failure,
// and an answer that names no key: only those three are noted.
func (g *ManifestStorageGuard) resolveAlias(ctx context.Context, id, alias string) (string, error) {
	if r, ok := g.aliases[alias]; ok {
		return r.arn, r.err
	}
	var r aliasResolution
	err := errors.New("no KMS client")
	if g.keys != nil {
		out, derr := g.keys.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(alias)})
		switch {
		case derr != nil && (isKMSAccessDenied(derr) || isKMSNotFound(derr)):
			err = derr
		case derr != nil:
			r.err = &AliasUnresolvedError{UploadID: id, Alias: alias, Err: derr, Passing: kmsPassingFailure(derr)}
			err = nil
		case out == nil || out.KeyMetadata == nil || !encryption.NamesOneKey(aws.ToString(out.KeyMetadata.Arn)):
			r.err = &AliasUnresolvedError{UploadID: id, Alias: alias, Err: errors.New("its answer named no key ARN")}
			err = nil
		default:
			r.arn, err = aws.ToString(out.KeyMetadata.Arn), nil
		}
	}
	if g.aliases == nil {
		g.aliases = map[string]aliasResolution{}
	}
	r.why = err
	g.aliases[alias] = r
	if err != nil {
		who := "reader"
		if g.writing {
			who = "writer"
		}
		g.notes = append(g.notes, fmt.Sprintf("upload %s's manifest records its data under %s, an alias this %s couldn't "+
			"resolve to the key it names (kms:DescribeKey: %v). So the key a version that records it has its data under "+
			"isn't compared with the key the alias names, and that version's data stored again under another key, with "+
			"its manifest, isn't detected below a version sealed over it. Give this %s kms:DescribeKey on the alias to "+
			"check it", id, alias, who, err, who))
	}
	return r.arn, r.err
}

// underRecorded says which key to store a version's data again under, in a
// way out no flag gets past (#2582 review round 2, n2): claim, the KMS key
// its manifest records, when it records one, which a read then judges it by
// (#2575); the dataset's otherwise, and its manifests with it (#2585 review
// round 2): below a manifest that records no key, data S3 dates after it
// under a key it isn't stored under is stored over (#2562), so data stored
// again alone below one outside KMS is refused in turn.
func underRecorded(claim string) string {
	if claim == "" {
		return "under the dataset's KMS key, and its manifests too unless they are stored under it already"
	}
	return "under " + claim + ", the KMS key its manifest records"
}

// storeAgainWay is the way out of a writer's refusal of upload id's data,
// which no flag gets past: store it again under the key its manifest
// records, claim (underRecorded), or write a full version. trustIn is
// TrustListedIn's.
func storeAgainWay(id, claim, trustIn string) string {
	way, key := fullVersionWays, "KEY"
	if trustIn != "" {
		way = fleetFullVersionWay
	}
	if claim != "" {
		key = shellarg.Quote(claim)
	}
	return fmt.Sprintf("Store upload %s's data again %s (aws s3 cp with --sse aws:kms --sse-kms-key-id %s), or write a "+
		"full version, which builds on none %s", id, underRecorded(claim), key, way)
}

// recordedName names key, the KMS key a version's manifest records its data
// under, which it records as alias when that isn't "" (recordedKey).
func recordedName(key, alias string) string {
	if alias == "" {
		return key
	}
	return alias + ", which names " + key + " now"
}

// keyedResumesSince is when CargoShip stopped storing a version's data
// outside KMS while its manifest records a KMS key for it: the release of
// v0.52.0, the instant plaintextOverEncryptedSince is. Since v0.51.0 upload
// --resume refuses to add --kms-key-id to an upload started without it
// (#1527); before it, such a resume stored what it uploaded first outside
// KMS. And until v0.52.0 create upload --resume, run without the upload's
// --kms-key-id, stored the rest of its chunks with SSE-S3 while the final
// manifest records the key (#1624). Releases before v0.43.0 stored a
// --kms-key-id upload's data under the bucket's default encryption (#946).
//
// #2598 review round 2, R2-B2: it was v0.51.0's release, which left a
// genuine v0.51.x upload that #1624 stored so unchecked below a version
// sealed over it, whatever is trusted.
var keyedResumesSince = time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)

// ErrDataOutsideRecordedKey marks a plaintext version's own data stored
// outside KMS, since v0.52.0, while its manifest records a KMS key for its data
// (#2582 review round 2, B2): no CargoShip writer since stores that, so it
// was stored again, and shows nothing of the key the version's data was
// stored under.
var ErrDataOutsideRecordedKey = errors.New("its data is stored outside KMS while its manifest records a KMS key for it")

// outsideRecorded is, for chain version k's data o, found outside KMS, why
// it shows nothing of the version's key when its manifest records one KMS
// key for its data (recordedKey) and S3 dates o since v0.52.0
// (keyedResumesSince; #2582 review round 2, B2); nil otherwise. Someone who may write to the bucket, and use
// no KMS key, stored the version's data and its manifest, unedited, again
// with SSE-S3, so the data predates the manifest (#2397), and sealed a
// version under their key over it: a read trusting their key and
// --trust-plaintext-manifest read it, though the key the manifest records
// disagrees with how its data is stored, as #2575 judges data under another
// key. No key trusted names data outside KMS, the account's aws/s3 key no
// more than any other, so nothing gets past it.
//
// #2598 review round 3, R3-B1: it judges a version's own data. A version
// that names none of its own, as dataset prune compacts a deletion-only
// sync's, is judged by its pruned ancestors' objects (readVersion.pruned),
// and those may be outside KMS genuinely: written by versions before the
// dataset moved to a key, whose manifests are gone, while the compacted one
// records the newest version's key (MergeChain). They show no key, as data
// outside KMS under a manifest that records no key doesn't: a dataset that
// moved from no key to one, compacted, was left unchecked whatever was
// trusted, and called tampered with.
func (g *ManifestStorageGuard) outsideRecorded(ctx context.Context, k int, o *ownData) error {
	if !o.found || o.enc.KMS() || o.stored.IsZero() || o.stored.Before(keyedResumesSince) || g.prunedSample(k, o.key) {
		return nil
	}
	// #2582 review round 3, R2-B1: what the manifest records shows it, alias
	// or key, whichever key the alias names, so an alias this reader can't
	// resolve is named as recorded: gating on the resolved key let the read
	// of a role without kms:DescribeKey, as the docs' restore-only one is,
	// pass the plant.
	recorded, alias, _ := g.recordedKey(ctx, k)
	if recorded == "" {
		if recorded, alias = g.chain.versions[k].claim, ""; recorded == "" {
			return nil
		}
	}
	return fmt.Errorf("%w: upload %s's data object s3://%s/%s is stored %s, on %s, %s%s. No CargoShip writer since "+
		"v0.52.0 stores a version's own data outside KMS while its manifest records a key (before it, a resume that "+
		"added --kms-key-id did, #1527, and a create upload --resume without the upload's --kms-key-id, #1624), so it "+
		"was stored again since, or by such a release run since then, and shows nothing of the key the version's data "+
		"was stored under. Trusting a key, the account's aws/s3 key or any other, doesn't vouch for data outside KMS",
		ErrDataOutsideRecordedKey, g.chain.versions[k].id, g.bucket, o.key, o.enc, o.stored.UTC().Format(time.RFC3339),
		recordedKeyWhy, recordedName(recorded, alias))
}

// prunedSample reports whether data object key, a sample of chain version
// k, is one of its pruned ancestors' objects (#2495): k is judged by them
// (readVersion.pruned), and key is under another upload's root than k's.
// #2598 review round 4, n1: judged per object, so B2 (outsideRecorded) still
// judges a version's own data should a version's samples ever mix the two.
func (g *ManifestStorageGuard) prunedSample(k int, key string) bool {
	v := g.chain.versions[k]
	if !v.pruned {
		return false
	}
	id, under := uploadOf(g.chain.prefix, g.resolvedOf(key))
	return under && id != v.id
}

// uncheckedBelow records that sealed version sm's walk below (sealedWalk)
// couldn't show the key of the data of version below, for err, a HEAD that
// failed or data stored over (#2541), or, unseen, why none of it was seen
// (unseenOf, #2569), and returns it. No trust flag gets past it: none can
// name the key that wasn't shown, and the walk judges each key below (#2515).
func (g *ManifestStorageGuard) uncheckedBelow(sm *storedManifest, below string, err error, unseen, denied bool) error {
	e := &ManifestUncheckedError{UploadID: sm.uploadID, Location: sm.location, Err: err, Below: below, Unseen: unseen,
		Denied: denied}
	if i, ok := g.chain.index[below]; ok {
		e.Recorded = g.chain.versions[i].claim // #2582 review round 2, n2
	}
	g.refused = append(g.refused, e)
	return e
}

// unseenOf is why the data of a version, which its HEADs found as o, wasn't
// seen (#2569): S3 refused the HEAD of the object looked for, which it does a
// missing one for a caller without s3:ListBucket, or none of them is there.
// It wraps neither S3's refusal nor ErrDataObjectMissing: it is the reason in
// a refusal of the guard's, which a command doesn't take for S3 denying
// access, nor for no data found (CheckHead).
func (g *ManifestStorageGuard) unseenOf(o *ownData) error {
	if o.denied != nil {
		// #2573 review round 3: a role with s3:ListBucket on the prefix, and
		// no s3:GetObject on the data, gets 403 for each object there.
		why := o.denied.Error() + "; S3 answers 403 for an object the caller may not read (no s3:GetObject on it), " +
			"and for a missing one to a caller without s3:ListBucket"
		if len(o.missing) > 0 {
			// Review round 4, nit b: an object shown missing before it is
			// why, for a writer, which refuses it (keysBelowPlaintext).
			return fmt.Errorf("s3://%s/%s isn't there, nor at any other key a read looks for it at, and S3 refused the "+
				"HEAD of the next (%s)", g.bucket, o.missing[0], why)
		}
		return errors.New(why)
	}
	return fmt.Errorf("none of its data objects looked for is there, the first s3://%s/%s: S3 has no object there, "+
		"nor at any other key a read looks for it at", g.bucket, o.key)
}

// recordedKeyName names claim, the KMS key a version's manifest records its
// data under, in a writer's note (#2573 review round 3, B1).
func recordedKeyName(claim string) string {
	if claim == "" {
		return "it records none"
	}
	return claim
}

// rotatedTo reports whether chain version k, a plaintext version that names
// no data and records a KMS key for its data, as a deletion-only sync writes
// one, has its manifest stored under key, with no encrypted version at or
// below it (#2501). #2194 judges such a version by how its manifest is
// stored, as it has no data to be judged by: a sync under a new key that
// only deleted files records the rotation so, and reads in a plaintext line.
// An encrypted version's walk below (sealedWalk) passed over it. Its
// manifest under the key a version over it is sealed under is that walk's
// evidence, as its data would be: anyone who may store it under that key may
// store data there too. And as data under that key, it doesn't end the walk
// (#2515): the key of each data below it is judged, so a dataset rotated so
// from a key its data below is under reads with both keys trusted, as any
// key change does, or from a full version. A writer's walk
// (keysBelowPlaintext) judges those keys without it. Under another key, or
// outside KMS, it shows nothing of that key. A version over an encrypted one
// is judged by that one's key (#2232), and so is the walk. It takes a HEAD of
// the manifest, once; err is that HEAD's failure (#2507 review, N2), which
// shows nothing either way, as a failed HEAD of data doesn't.
func (g *ManifestStorageGuard) rotatedTo(ctx context.Context, k int, key string) (bool, error) {
	v := g.chain.versions[k]
	if len(v.own) > 0 || v.foreign != "" || v.claim == "" || v.src.Encrypted {
		return false, nil
	}
	for _, below := range g.chain.versions[k+1:] {
		if below.src.Encrypted {
			return false, nil
		}
	}
	sm := g.manifestOf(ctx, v.id)
	if sm.encrypted {
		return false, nil
	}
	g.stat(ctx, sm)
	if sm.err != nil {
		return false, sm.err
	}
	return sm.found && sm.enc.KMS() && encryption.SameKey(sm.enc.KMSKeyID, key), nil
}

// sealedLinkVerdict is the refusal of chain version i, whose manifest is
// encrypted, against the version it builds on when that one's manifest is
// encrypted too, or for its key not being known (ReadChain.sealedLink), once;
// nil when it is sealed under the same key, or either isn't encrypted. It
// takes no request.
func (g *ManifestStorageGuard) sealedLinkVerdict(ctx context.Context, i int) error {
	refusal := g.chain.sealedLink(i)
	if refusal == nil {
		return nil
	}
	sm := g.manifestOf(ctx, g.chain.versions[i].id)
	if !sm.linkDone {
		sm.linkDone = true
		refusal.Location = sm.location
		sm.link = g.refuseKey(refusal)
	}
	return sm.link
}

// sealedVerdict is verdict for sm, an encrypted manifest (#2300): data
// object key, stored as enc on date stored, is read through it, so it must be
// stored under the key sm is sealed under, not under another, nor outside KMS
// (#2300 review). A refusal for an object that, with its version's manifest,
// was stored before v0.44.0 is a note (refuseSealedData), unless sm names it
// under another version's root (#2300 review 2): no genuine encrypted version
// does, as prune, which alone writes one that names other versions' objects,
// refuses a dataset with an encrypted manifest. The object's version is
// ownerOf's: an older version's object at the prefix root is its. But one at
// the prefix root that sm names is dated by sm (#2300 review 3): before #591
// each version of a chain that uploaded a file again stored it over that
// object. One whose key the read didn't learn was refused as the chain was
// judged, before any of its data was read (sealedLinkVerdict), and returns
// that refusal; one located but not read decides nothing read, and returns
// nil.
func (g *ManifestStorageGuard) sealedVerdict(ctx context.Context, sm *storedManifest, key string, enc ObjectEncryption,
	stored time.Time) error {
	if sm.src.KeyID == "" {
		return sm.link
	}
	if enc.KMS() && encryption.SameKey(enc.KMSKeyID, sm.src.KeyID) {
		return nil
	}
	// A version already refused is refused once: its data is read through
	// that refusal.
	if sm.link != nil {
		return sm.link
	}
	if sm.sealed != nil && sm.sealed.verdict != nil {
		return sm.sealed.verdict
	}
	owner, named := g.ownerOf(key), false
	if owner != sm.uploadID && slices.Contains(g.namersOf(key), sm.uploadID) {
		if _, rooted := uploadOf(g.prefix, g.resolvedOf(key)); rooted {
			named = true
		} else {
			// #2300 review 3: before #591 a direct upload stored a file
			// it uploaded again over the object at PREFIX/relpath, so
			// any version that names one there may have written it.
			owner = sm.uploadID
		}
	}
	// #2559 review, R2: data left to be judged as it is read (deferredOf)
	// that isn't this version's own is judged as the walk judges each key
	// below (#2515): under another KMS key it is a change of key, which needs
	// both keys trusted. Trusting the key this version is sealed under alone
	// got past it, and the refusal said to. #2573 review round 2, R1: since
	// #2569 a version below whose data the walk didn't see leaves this one
	// unchecked instead, but data this version names as its own is left to
	// it when none of its samples was seen (walk.unseen), and that may be
	// another upload's: the pruned versions' objects a version names (#2495).
	// #2579: and so is data it names under another upload's root with its
	// samples seen, which isn't its own either (#2507 review, I1).
	parent := g.sealedParentOf(sm, owner, key, enc, named)
	read := sealedRead{enc: enc, owner: owner, old: g.before(stored), named: named, below: parent != ""}
	if v, ok := sm.reads[read]; ok {
		return v
	}
	refusal := &ManifestKeyError{UploadID: sm.uploadID, Location: sm.location, Key: sm.src.KeyID, Want: enc.KMSKeyID,
		DataKey: key, DataUploadID: owner}
	if parent != "" {
		refusal.Parent, refusal.Below = parent, owner
		_, inChain := g.chain.index[owner]
		refusal.Unchained = !inChain // #2589 review, n4
	}
	if !enc.KMS() {
		refusal.Want, refusal.Data = "", &enc
	}
	var v error
	if named {
		v = g.refuseKey(refusal)
	} else {
		v = g.refuseSealedData(ctx, g.manifestOf(ctx, owner), refusal, stored)
	}
	if sm.reads == nil {
		sm.reads = map[sealedRead]error{}
	}
	sm.reads[read] = v
	return v
}

// sealedRead is what sealedVerdict's verdict on a data object turns on: how
// it is stored, the version whose data it is (ownerOf), whether it was stored
// before v0.44.0, as refuseSealedData judges it, whether the manifest judged
// names it as another version's, and whether it is data left to be judged as
// it is read that isn't the version's own (sealedParentOf).
type sealedRead struct {
	enc   ObjectEncryption
	owner string
	old   bool
	named bool
	below bool
}

// sealedParentOf returns the version sealed manifest sm builds on when data
// object key, stored as enc under a KMS key, is the data of owner, not sm's
// own, and sm names it under owner's root (named, #2579) or its walk didn't
// see it and left it to be judged as it is read (judgeChain, deferredOf):
// sealedVerdict judges it as the walk judges data below (#2559 review, R2).
// Since #2569 a version below whose data the walk didn't see leaves sm
// unchecked instead, so that is data sm names as its own that is another
// upload's, such as the pruned versions' objects a version names (#2495,
// #2573 review round 2, R1). Whether sm's samples were seen or not, such data
// isn't sm's own (#2507 review, I1), and under another key it is a change of
// key (#2579). "" otherwise: sm's own data, data outside KMS, or a version
// that builds on none.
func (g *ManifestStorageGuard) sealedParentOf(sm *storedManifest, owner, key string, enc ObjectEncryption,
	named bool) string {
	if !enc.KMS() || owner == sm.uploadID || g.chain == nil ||
		!named && !slices.Contains(g.deferredOf(key), sm.uploadID) {
		return ""
	}
	if i, ok := g.chain.index[sm.uploadID]; ok {
		return g.chain.versions[i].parent
	}
	return ""
}

// refuseSealedData is refuseKey for refusal, of an encrypted manifest judged
// against how a data object is stored (#2300): one S3 dated stored, of the
// version whose manifest is owner, which wrote it. When both were stored
// before v0.44.0 (g.since, a release after the fix) it is a note instead:
// releases before v0.43.0 stored the data of some --kms-key-id uploads
// (direct ones, those with --transporter none, and resumed ones) under the
// bucket's default encryption (#946), so how such an upload's data is stored
// shows nothing of its key. That is the data's age, and its version's, not
// the refused manifest's (#2300 review): a sync with --encrypt-manifest today
// over a version written then is refused by nothing but that version's data.
// And the object's own: a release stores an upload's data before its
// manifest, and anyone who may write to the bucket can store an object under
// an old version's root today. S3 dates an object as it stores it, so most
// objects stored since aren't that old, and nothing that can't be dated is.
// The limit (#2300 review 2): S3 dates an object a multipart upload stores
// by when the upload was started, so someone who started one at an old
// version's key before the cut-off, or completes one left unfinished then,
// can store an object dated that early. Its content is then not that
// version's, which verify --deep finds by the file's checksum.
func (g *ManifestStorageGuard) refuseSealedData(ctx context.Context, owner *storedManifest, refusal *ManifestKeyError,
	stored time.Time) error {
	if !g.before(stored) {
		return g.refuseKey(refusal)
	}
	if !g.storedBefore(ctx, owner) {
		if g.compactedSince(owner) {
			refusal.Compacted, refusal.CompactedOn, refusal.DataOn = owner.uploadID, owner.written, stored
		}
		return g.refuseKey(refusal)
	}
	g.noteOldData(refusal, owner)
	return nil
}

// compactedSince reports whether owner, the manifest of the version whose
// data stored before v0.44.0 refuseSealedData refuses, is a plaintext one S3
// dated since and that names data outside its own upload's root, as one
// dataset prune's compaction stores again does (#2396 item 1). Nothing else
// shows a version was compacted: a field its manifest recorded, anyone who may
// write to the bucket could write. What it names is manifest content too, but
// it only adds a hedged cause to a refusal, and never excuses one. Prune
// rewrites a kept version whose parent it prunes even when it names only its
// own data (compactions), so such a version isn't taken to be compacted.
func (g *ManifestStorageGuard) compactedSince(owner *storedManifest) bool {
	if owner == nil || owner.encrypted || !owner.found || owner.err != nil || owner.written.IsZero() ||
		g.before(owner.written) || g.chain == nil {
		return false
	}
	i, ok := g.chain.index[owner.uploadID]
	return ok && g.chain.versions[i].foreign != ""
}

// oldDataNamed is how many more versions the note of old data names by
// upload (noteOldData); the rest it counts.
const oldDataNamed = 5

// oldDataGroup is the note of an encrypted manifest's refusals for the data of
// versions stored, with their manifests, before v0.44.0 (noteOldData): at is
// the note's place in the guard's notes, first the text of the first such
// refusal and owner its version, and more the versions of the others.
type oldDataGroup struct {
	at           int
	first, owner string
	more         []string
}

// noteOldData notes refusal, of an encrypted manifest for data that, with
// owner, its version's manifest, was stored before v0.44.0
// (refuseSealedData). The refusals of one manifest for data under one key
// are one note (#2396 item 2): an encrypted version over fifty such versions
// got fifty near-identical notes on every read. The note names the first
// version's data, and the others by count, and by upload up to oldDataNamed.
func (g *ManifestStorageGuard) noteOldData(refusal *ManifestKeyError, owner *storedManifest) {
	stored := refusal.Want
	if refusal.Data != nil {
		stored = refusal.Data.String()
	}
	group := refusal.UploadID + "\x00" + refusal.Key + "\x00" + stored
	if n, ok := g.oldData[group]; ok {
		if owner.uploadID != n.owner && !slices.Contains(n.more, owner.uploadID) {
			n.more = append(n.more, owner.uploadID)
			g.notes[n.at] = n.String()
		}
		return
	}
	n := &oldDataGroup{at: len(g.notes), owner: owner.uploadID, first: fmt.Sprintf("upload %s's encrypted manifest %s is sealed under KMS key "+
		"%s, and %s. That data and upload %s's manifest were stored before v0.44.0 (the manifest on %s); releases "+
		"before v0.43.0 stored a --kms-key-id upload's data under the bucket's default encryption, so that data's key "+
		"doesn't show whether the manifest is the dataset's",
		refusal.UploadID, refusal.Location, refusal.Key, refusal.judged(), owner.uploadID,
		owner.written.UTC().Format(time.DateOnly))}
	if g.oldData == nil {
		g.oldData = map[string]*oldDataGroup{}
	}
	g.oldData[group] = n
	g.notes = append(g.notes, n.String())
}

// String is the note: the first refusal's, and the count and uploads of the
// others.
func (n *oldDataGroup) String() string {
	if len(n.more) == 0 {
		return n.first
	}
	if len(n.more) == 1 {
		return fmt.Sprintf("%s. The same is true of the data of 1 more version, stored the same way before v0.44.0, "+
			"with its manifest: upload %s", n.first, n.more[0])
	}
	named := n.more[:min(len(n.more), oldDataNamed)]
	list := strings.Join(named[:len(named)-1], ", ") + " and " + named[len(named)-1]
	if len(n.more) > len(named) {
		list = strings.Join(named, ", ") + fmt.Sprintf(" and %d more", len(n.more)-len(named))
	}
	return fmt.Sprintf("%s. The same is true of the data of %d more versions, stored the same way before v0.44.0, "+
		"with their manifests: uploads %s", n.first, len(n.more), list)
}

// before reports whether an object S3 dated stored was stored before v0.44.0
// (g.since); false for one it didn't date.
func (g *ManifestStorageGuard) before(stored time.Time) bool {
	return !stored.IsZero() && stored.Before(g.since)
}

// storedBefore reports whether sm, a version's manifest, was stored before
// v0.44.0 (g.since), as S3 dates it; false when that can't be read. An
// encrypted one is dated with a HEAD of it once, as is a plaintext one
// (stat).
func (g *ManifestStorageGuard) storedBefore(ctx context.Context, sm *storedManifest) bool {
	switch {
	case sm == nil || !sm.found:
		return false
	case !sm.encrypted:
		g.stat(ctx, sm)
	case !sm.dated:
		sm.dated = true
		if sm.written.IsZero() && sm.src.Key != "" {
			out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(sm.src.Bucket), Key: aws.String(sm.src.Key)})
			if err == nil {
				sm.written = aws.ToTime(out.LastModified)
			}
		}
	}
	return sm.err == nil && g.before(sm.written)
}

// ownerOf returns the version whose data object key is (#2300 review 2): the
// upload whose root holds it, or for one under no upload's root, the newest
// version of the chain that names it, as releases up to v0.30.0 stored a
// direct upload's objects at the prefix root (#591); the upload read when
// none does. versionOf is the same, but takes every object under no upload's
// root to be the upload read's.
func (g *ManifestStorageGuard) ownerOf(key string) string {
	if g.chain != nil {
		if id, ok := g.chain.rootless[g.resolvedOf(key)]; ok {
			return id
		}
	}
	return g.versionOf(key)
}

// deciderOf returns the manifest of the version that decides how data object
// key is judged, as check judges it: the version whose root holds it, else
// the upload read (versionOf). But an encrypted upload read is judged by the
// data it names, so an object an older version names at the prefix root is
// that version's (ownerOf, #2300 review 2): a sync with --encrypt-manifest
// over an upload a release up to v0.30.0 wrote was refused for that
// upload's data.
func (g *ManifestStorageGuard) deciderOf(ctx context.Context, key string) *storedManifest {
	sm := g.manifestOf(ctx, g.versionOf(key))
	if id := g.ownerOf(key); sm.encrypted && id != sm.uploadID {
		return g.manifestOf(ctx, id)
	}
	return sm
}

// versionOf returns the upload data object key is stored under, or the upload
// read when it is under none. An object at the PriorObjectKey of one the
// chain names is stored under that one's upload (resolvedOf).
func (g *ManifestStorageGuard) versionOf(key string) string {
	if id, ok := uploadOf(g.prefix, g.resolvedOf(key)); ok {
		return id
	}
	return g.uploadID
}

// manifestOf finds upload id's manifest object: the one the read used, when
// the chain says which; otherwise the way a read finds it, an encrypted one
// first, then a plaintext one, at the current location before the legacy one
// (see DownloadFromS3WithSource).
func (g *ManifestStorageGuard) manifestOf(ctx context.Context, id string) *storedManifest {
	if sm, ok := g.versions[id]; ok {
		return sm
	}
	sm := &storedManifest{uploadID: id, verdicts: map[ObjectEncryption]error{}}
	g.versions[id] = sm
	for _, names := range [][]string{
		{EncryptedManifestFileNameGZ, EncryptedManifestFileName},
		{ManifestFileNameGZ, ManifestFileName},
	} {
		for _, base := range UploadsPrefixes(g.prefix) {
			for _, name := range names {
				key := base + id + "/" + name
				out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(g.bucket), Key: aws.String(key)})
				if isNotFound(err) {
					continue
				}
				sm.location = "s3://" + g.bucket + "/" + key
				if err != nil {
					sm.err = fmt.Errorf("HEAD %s: %w", sm.location, err)
					return sm
				}
				sm.found = true
				sm.encrypted = names[0] == EncryptedManifestFileNameGZ
				sm.enc = ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
				sm.written = aws.ToTime(out.LastModified)
				return sm
			}
		}
	}
	return sm
}

// DownloadPlaintextWithSource is DownloadFromS3, also reporting the manifest
// object it read: the plaintext read sync makes of a dataset whose manifests
// aren't encrypted, so it can judge them (#1629).
func DownloadPlaintextWithSource(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (*Manifest, ManifestSource, error) {
	return DownloadPlaintextWithOptions(ctx, s3Client, bucket, prefix, uploadID, DownloadOptions{})
}

// DownloadPlaintextWithOptions is DownloadPlaintextWithSource with opts, as
// DownloadFromS3WithOptions takes them (#1796): opts.ETag sets
// ManifestSource.ETag to the ETag of the object read. opts.AllowRelocated
// isn't taken: a manifest that records another upload ID is refused, as
// DownloadPlaintextWithSource refuses it.
func DownloadPlaintextWithOptions(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string,
	opts DownloadOptions) (*Manifest, ManifestSource, error) {
	m, key, etag, stored, err := downloadPlaintextManifestETag(ctx, s3Client, bucket, prefix, uploadID)
	if err != nil {
		return nil, ManifestSource{}, err
	}
	if err := checkUploadID(m, uploadID, "s3://"+bucket+"/"+key); err != nil {
		return nil, ManifestSource{}, err
	}
	src := ManifestSource{Bucket: bucket, Key: key, Stored: stored}
	if opts.ETag {
		src.ETag = etag
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, src, nil
}

// LocateManifest returns upload uploadID's final manifest object of the form
// given, encrypted or plaintext, as a read of that form finds it: the
// compressed name before the other, at the current location before the
// legacy one. It HEADs each name until one is there, so a manifest a lister
// already read can be judged without reading it again (#1629).
func LocateManifest(ctx context.Context, c S3ObjectReader, bucket, prefix, uploadID string, encrypted bool) (ManifestSource, error) {
	names := []string{ManifestFileNameGZ, ManifestFileName}
	if encrypted {
		names = []string{EncryptedManifestFileNameGZ, EncryptedManifestFileName}
	}
	for _, base := range UploadsPrefixes(prefix) {
		for _, name := range names {
			key := base + uploadID + "/" + name
			out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			switch {
			case isNotFound(err):
				continue
			case err != nil:
				return ManifestSource{}, fmt.Errorf("HEAD s3://%s/%s: %w", bucket, key, err)
			}
			return ManifestSource{Bucket: bucket, Key: key, Encrypted: encrypted, Stored: aws.ToTime(out.LastModified)}, nil
		}
	}
	return ManifestSource{}, fmt.Errorf("upload %s has no manifest under s3://%s/%s", uploadID, bucket, prefix)
}

// CheckWrittenManifest checks that version written is still stored in the
// form it was written in (#1629): written is the manifest as its writer wrote
// it, which a fleet writer's manifest cache holds, and stored the keys listed
// under its root. An encrypted manifest must still be there, since a
// plaintext one in its place may have replaced it; and a plaintext one of
// data stored under a KMS key must be stored under a KMS key too, as
// CargoShip has stored one since v0.44.0. A HEAD that S3 denies leaves that
// unchecked and returns nil: the writer may read neither. A refusal wraps
// ErrManifestDowngrade; any other failure to HEAD, ErrManifestUnchecked.
func CheckWrittenManifest(ctx context.Context, c S3ObjectReader, bucket string, written *Manifest, stored []string) error {
	e := written.Encryption
	if e == nil {
		return nil
	}
	var encrypted, plaintext string
	for _, k := range stored {
		switch k[strings.LastIndex(k, "/")+1:] {
		case EncryptedManifestFileNameGZ, EncryptedManifestFileName:
			encrypted = k
		case ManifestFileNameGZ, ManifestFileName:
			plaintext = k
		}
	}
	switch {
	case plaintext == "":
		return nil
	case e.ManifestEncrypted && encrypted == "":
		return fmt.Errorf("%w: upload %s was written with an encrypted manifest, but s3://%s holds only a plaintext one, "+
			"s3://%s/%s. Nothing authenticates a plaintext manifest, so it may have replaced the encrypted one, written "+
			"by someone who can't use the key: it is not trusted", ErrManifestDowngrade, written.UploadID, bucket, bucket, plaintext)
	case e.ManifestEncrypted || e.DataKMSKeyID == "":
		return nil
	}
	out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(plaintext)})
	switch {
	case isAccessDenied(err):
		return nil
	case err != nil:
		return fmt.Errorf("%w: upload %s: HEAD s3://%s/%s: %w", ErrManifestUnchecked, written.UploadID, bucket, plaintext, err)
	}
	enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	if enc.KMS() || aws.ToTime(out.LastModified).Before(kmsManifestsSince) {
		return nil
	}
	return &UnauthenticatedManifestError{UploadID: written.UploadID, Location: "s3://" + bucket + "/" + plaintext,
		Manifest: enc, Data: ObjectEncryption{Algorithm: string(types.ServerSideEncryptionAwsKms), KMSKeyID: e.DataKMSKeyID},
		Claimed: true}
}
