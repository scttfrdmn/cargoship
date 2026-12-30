package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// droppedEncryptionWarning is the heartbeat warning of a cycle that started a
// new dataset because drop_encryption is set (#1641), in place of the one
// prev names.
func droppedEncryptionWarning(prev previousManifestResolution) string {
	m := prev.manifest
	if m == nil {
		m = prev.identity
	}
	return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a full "+
		"version, with weaker encryption than upload %s, the newest version of %s. That dataset stays as it is, and "+
		"the new one doesn't build on it", m.UploadID, datasetOf(m))
}

// datasetOf names m's dataset.
func datasetOf(m *manifest.Manifest) string {
	if m.DatasetID != "" {
		return "dataset " + m.DatasetID
	}
	return "its dataset"
}

// refusedUploads are the uploads whose manifests err, a read of the
// manifests under a prefix, says couldn't be read
// (manifest.UnreadableManifestsError). nil for any other error.
func refusedUploads(err error) []string {
	var u *manifest.UnreadableManifestsError
	if !errors.As(err, &u) {
		return nil
	}
	ids := make([]string, 0, len(u.Manifests))
	for _, m := range u.Manifests {
		ids = append(ids, m.UploadID)
	}
	return ids
}

// prefixObjects is what a fleet writer's role may do with its own prefix
// besides write to it: list it, and HEAD its manifest objects, which a HEAD
// does without a KMS key (fleet.WriterIAMPolicy).
type prefixObjects interface {
	s3ListObjectsAPI
	objectHeader
}

// strongerVersion is a version stored under a writer's prefix with stronger
// encryption than its cycle's config names, as the writer's listing of the
// prefix and a HEAD of the version's manifest object show it (#3001).
type strongerVersion struct {
	uploadID string
	location string // its manifest object, s3://bucket/key
	sealed   bool   // that manifest is the encrypted one
	kmsKey   string // the KMS key S3 reports that object stored under; "" when S3 showed none
}

// shown is what the writer was shown of v.
func (v *strongerVersion) shown() string {
	if v.sealed {
		s := fmt.Sprintf("its listing shows that upload %s stored an encrypted manifest, %s", v.uploadID, v.location)
		if v.kmsKey != "" {
			s += fmt.Sprintf(", which S3 reports stored under KMS key %s", v.kmsKey)
		}
		return s
	}
	return fmt.Sprintf("S3 refused this writer the manifest of upload %s, %s, and reports it stored under KMS key %s, "+
		"which is no AWS managed key: every principal in the account may use that key through S3, so S3 would have "+
		"read the manifest for this writer", v.uploadID, v.location, v.kmsKey)
}

// prefixManifest is a final manifest object listed under a writer's prefix.
type prefixManifest struct {
	uploadID, key string
	sealed        bool
	stored        time.Time
}

// listPrefixManifests lists the final manifest objects of the uploads under
// prefix, in every layout a reader accepts, newest first.
func listPrefixManifests(ctx context.Context, c s3ListObjectsAPI, bucket, prefix string) ([]prefixManifest, error) {
	var out []prefixManifest
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, o := range page.Contents {
				id, name, ok := manifest.UploadIDFromKey(lp, aws.ToString(o.Key))
				if !ok || !isFinalManifestName(name) {
					continue
				}
				sealed := name == manifest.EncryptedManifestFileNameGZ || name == manifest.EncryptedManifestFileName
				out = append(out, prefixManifest{uploadID: id, key: aws.ToString(o.Key), sealed: sealed,
					stored: aws.ToTime(o.LastModified)})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].stored.After(out[j].stored) })
	return out, nil
}

// headKMSKey is the KMS key S3 reports out's object stored under, "" for one
// not under SSE-KMS.
func headKMSKey(out *s3.HeadObjectOutput) string {
	if !strings.HasPrefix(string(out.ServerSideEncryption), string(types.ServerSideEncryptionAwsKms)) {
		return ""
	}
	return aws.ToString(out.SSEKMSKeyId)
}

// strongerStored is the newest version listed under prefix that is stored
// with stronger encryption than a cycle's, whose config names no key or the
// AWS managed key (weakKey), or no encrypt_manifest (#3001):
//   - one with an encrypted manifest: only a customer managed key seals one;
//   - with weakKey, one of refused, the uploads whose manifests S3 or KMS
//     refused the writer, whose plaintext manifest S3 reports under a KMS key
//     other than the AWS managed key.
//
// nil when the prefix shows none, as when S3 refuses the writer the listing,
// or the HEAD of a manifest it can't read, as it refuses a role minted before
// v0.51.0: such a writer can't see how its versions are stored. Any other
// failure is returned: the cycle can't tell, so it is refused.
func strongerStored(ctx context.Context, c prefixObjects, bucket, prefix string, refused []string,
	weakKey bool) (*strongerVersion, error) {
	listed, err := listPrefixManifests(ctx, c, bucket, prefix)
	if isAccessDenied(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	head := func(key string) (*s3.HeadObjectOutput, error) {
		return c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	}
	if i := slices.IndexFunc(listed, func(m prefixManifest) bool { return m.sealed }); i >= 0 {
		v := &strongerVersion{uploadID: listed[i].uploadID, location: "s3://" + bucket + "/" + listed[i].key, sealed: true}
		if out, err := head(listed[i].key); err == nil {
			v.kmsKey = headKMSKey(out)
		}
		return v, nil
	}
	if !weakKey {
		return nil, nil
	}
	for _, m := range listed {
		if !slices.Contains(refused, m.uploadID) {
			continue
		}
		out, err := head(m.key)
		switch {
		case isAccessDenied(err):
			return nil, nil
		case manifest.IsNotFound(err):
			continue // deleted since the listing
		case err != nil:
			return nil, fmt.Errorf("HEAD s3://%s/%s: %w", bucket, m.key, err)
		}
		if k := headKMSKey(out); k != "" && !encryption.IsAWSManagedS3Key(k) {
			return &strongerVersion{uploadID: m.uploadID, location: "s3://" + bucket + "/" + m.key, kmsKey: k}, nil
		}
	}
	return nil, nil
}

// refuseNewDatasetDowngrade is refuseFleetEncryptionDowngrade for a cycle
// that starts a new dataset because its writer can't read its manifests and
// has no record of the watch path's dataset (#1939), and so no version to
// judge (#3001). An agent whose state directory was lost has lost its config
// baseline as well, so a pulled config that weakens the encryption, as an
// older signed one served again does, isn't refused when it is pulled. The
// cycle stored the next version of a dataset kept under a customer managed
// key, with encrypted manifests, under the AWS managed key, or the bucket's
// default, with a plaintext manifest. The writer may list its prefix and HEAD
// its manifest objects, so before it weakens anything the cycle looks there
// for a version stored with stronger encryption (strongerStored). It can't
// tell which watch path's dataset that version is without reading its
// manifest, so it doesn't guess: the cycle is refused, and drop_encryption is
// the way past, as there. It returns the heartbeat warning of a cycle that
// goes past it with drop_encryption.
func refuseNewDatasetDowngrade(ctx context.Context, p syncRunParams, prev previousManifestResolution) (string, error) {
	if p.s3Client == nil {
		return "", nil
	}
	return refuseNewDatasetDowngradeOn(ctx, p.s3Client, p, prev)
}

// refuseNewDatasetDowngradeOn is refuseNewDatasetDowngrade with c for p's
// S3 client.
func refuseNewDatasetDowngradeOn(ctx context.Context, c prefixObjects, p syncRunParams,
	prev previousManifestResolution) (string, error) {
	if prev.newDataset == "" || prev.manifest != nil || prev.identity != nil {
		return "", nil
	}
	key := strings.TrimSpace(p.enc.kmsKeyID)
	weakKey := key == "" || encryption.IsAWSManagedS3Key(key)
	if !weakKey && p.enc.encryptManifest {
		return "", nil // a key of its own, which seals: another one is a rotation
	}
	v, err := strongerStored(ctx, c, p.bucket, p.prefix, prev.refused, weakKey)
	switch {
	case p.dropEncryption && v != nil:
		return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a "+
			"full version, with weaker encryption than upload %s, stored under the prefix with %s. The versions stored "+
			"there stay as they are, and the new dataset doesn't build on them (#3001)", v.uploadID, v.strength()), nil
	case p.dropEncryption:
		return "", nil
	case err != nil:
		return "", fmt.Errorf("refusing to start a new dataset of the watch path under s3://%s/%s: this writer can't "+
			"read its manifests, and %s, so it checks how the versions stored under its prefix are encrypted before "+
			"it stores one with weaker encryption than theirs, and it couldn't (#3001): %w. The next cycle checks "+
			"again", p.bucket, p.prefix, prev.newDataset, err)
	case v == nil:
		return "", nil
	}
	return "", newDatasetDowngradeError(p, prev, v, key)
}

// strength is the encryption v is stored with, for a warning.
func (v *strongerVersion) strength() string {
	if v.sealed {
		return "an encrypted manifest"
	}
	return "its manifest under KMS key " + v.kmsKey
}

// newDatasetDowngradeError is refuseNewDatasetDowngrade's refusal of a cycle
// whose config, with key its KMS key, weakens the encryption v is stored
// with.
func newDatasetDowngradeError(p syncRunParams, prev previousManifestResolution, v *strongerVersion, key string) error {
	var would, settings, flags []string
	if v.sealed && !p.enc.encryptManifest {
		would = append(would, "write a plaintext manifest, which lists the file names in the clear")
		settings, flags = append(settings, "encrypt_manifest: true"), append(flags, "--encrypt-manifest")
	}
	switch {
	case key == "":
		would = append(would, "store its data under the bucket's default encryption")
	case encryption.IsAWSManagedS3Key(key):
		would = append(would, fmt.Sprintf("store its data under %s, the AWS managed key, which every principal in the "+
			"account may use through S3, so s3:GetObject alone would read it", key))
	}
	var with string
	if key == "" || encryption.IsAWSManagedS3Key(key) {
		settings, flags = append(settings, "s3_config.kms_key_id"), append(flags, "--kms-key-id")
		with = ", with the customer managed key the versions stored before are under"
		if v.kmsKey != "" {
			with += " (S3 reports " + v.kmsKey + ")"
		}
	}
	return fmt.Errorf("%w: this writer can't read its manifests under s3://%s/%s, and %s, so this cycle would start "+
		"a new dataset of the watch path, and it can't tell which of the versions stored under its prefix are the "+
		"watch path's. %s, and this cycle would %s. Set %s in the signed config again (%s in flag mode)%s, to keep "+
		"the encryption. An agent whose state directory was lost has no saved config baseline to check a pulled config "+
		"against, so a config that weakens the encryption, such as an older signed one served again, is run as it "+
		"is: if it wasn't meant to, publish the current one. To weaken it on purpose, set drop_encryption: true on "+
		"this watch path and re-sign the config (--drop-encryption in flag mode): the cycle starts the new dataset "+
		"under the config's encryption, and the versions stored under the prefix stay as they are (#3001)",
		ErrUsage, p.bucket, p.prefix, prev.newDataset, capitalize(v.shown()), strings.Join(would, ", and "),
		strings.Join(settings, " and "), strings.Join(flags, " and "), with)
}

// capitalize is s with its first letter upper case.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
