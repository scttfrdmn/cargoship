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
// does without a KMS key (fleet.WriterIAMPolicy), and what a role that may
// read the bucket's default encryption reads it with (bucketDefaultKey). A
// minted role may not read that.
type prefixObjects interface {
	storedKeyAPI
}

// strongerVersion is a version stored under a writer's prefix with stronger
// encryption than its cycle's config names, as the writer's listing of the
// prefix and a HEAD of the version's manifest object show it (#3001).
type strongerVersion struct {
	uploadID string
	location string // its manifest object, s3://bucket/key
	sealed   bool   // that manifest is the encrypted one
	kmsKey   string // the KMS key S3 reports that object stored under; "" when S3 showed none
	refused  bool   // S3 or KMS refused the writer that manifest
	unheaded int    // the newer manifests whose HEAD S3 refused the writer
	// For a config that names no key, of a plaintext manifest under kmsKey:
	// the bucket's default encryption, which the cycle's data would go
	// under, or why the writer couldn't read it.
	bucketDefault string
	defaultErr    error
}

// shown is what the writer was shown of v.
func (v *strongerVersion) shown() string {
	var s string
	switch {
	case v.sealed:
		s = fmt.Sprintf("its listing shows that upload %s stored an encrypted manifest, %s", v.uploadID, v.location)
		if v.kmsKey != "" {
			s += fmt.Sprintf(", which S3 reports stored under KMS key %s", v.kmsKey)
		}
	case v.refused:
		s = fmt.Sprintf("S3 refused this writer the manifest of upload %s, %s, and reports it stored under KMS key %s, "+
			"which is no AWS managed key: every principal in the account may use that key through S3, so S3 would have "+
			"read the manifest for this writer", v.uploadID, v.location, v.kmsKey)
	default:
		s = fmt.Sprintf("S3 reports the plaintext manifest of upload %s, %s, stored under KMS key %s, which is no AWS "+
			"managed key", v.uploadID, v.location, v.kmsKey)
	}
	if v.unheaded > 0 {
		return s + fmt.Sprintf(". That is the newest version its listing shows whose manifest this writer may HEAD: S3 "+
			"refused it the HEAD of %d newer %s, so it can't tell how %s stored", v.unheaded,
			plural(v.unheaded, "manifest", "manifests"), plural(v.unheaded, "that one is", "those are"))
	}
	return s + ". That is the newest version its listing shows"
}

// bucketDefaultShown is what the writer was shown of the bucket's default
// encryption, which v's cycle, whose config names no key, stores its data
// under: "" when it didn't look.
func (v *strongerVersion) bucketDefaultShown() string {
	switch {
	case v.defaultErr != nil:
		return fmt.Sprintf(", and this writer couldn't tell which key that is: it couldn't %v", v.defaultErr)
	case v.bucketDefault != "":
		return ", which S3 reports as " + v.bucketDefault
	}
	return ""
}

// prefixManifest is a final manifest object listed under a writer's prefix.
type prefixManifest struct {
	uploadID, key string
	sealed        bool
	stored        time.Time
}

// listPrefixManifests lists the final manifest objects of the uploads under
// prefix, in every layout a reader accepts, newest first. S3 times an object
// to the second, so of two stored in the same one, an encrypted manifest is
// taken as the newer: the check it is for doesn't pass on a guess.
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
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].stored.Equal(out[j].stored) {
			return out[i].stored.After(out[j].stored)
		}
		return out[i].sealed && !out[j].sealed
	})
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

// strongerStored judges a cycle whose config, with key its KMS key, names no
// key, the AWS managed key, or no encrypt_manifest, against the newest
// version listed under prefix, and returns that version when it is stored
// with stronger encryption (#3001):
//   - one with an encrypted manifest: only a customer managed key seals one;
//   - for a config with no customer managed key, one whose plaintext manifest
//     S3 reports under a KMS key other than the AWS managed key, unless the
//     config names no key and the bucket's default encryption, which the
//     cycle's data would go under, is under a customer managed key too.
//
// A newer version already stored with the config's weaker encryption, as a
// cycle with drop_encryption stores it, is no weaker than what is stored
// now, and nil is returned. So it is when the prefix shows nothing, as when S3
// refuses the writer the listing: such a writer can't see how its versions
// are stored. A manifest whose HEAD S3 refuses, as it refuses a role minted
// before v0.51.0, is passed, and counted in unheaded, for the cycle's
// heartbeat. refused are the uploads whose manifests S3 or KMS refused the
// writer, for what the refusal says. Any other failure is returned: the
// cycle can't tell, so it is refused.
func strongerStored(ctx context.Context, c prefixObjects, bucket, prefix string, refused []string,
	key string) (v *strongerVersion, unheaded int, err error) {
	listed, err := listPrefixManifests(ctx, c, bucket, prefix)
	if isAccessDenied(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	head := func(key string) (*s3.HeadObjectOutput, error) {
		return c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	}
	customer := key != "" && !encryption.IsAWSManagedS3Key(key)
	for _, m := range listed {
		loc := "s3://" + bucket + "/" + m.key
		if m.sealed {
			v := &strongerVersion{uploadID: m.uploadID, location: loc, sealed: true, unheaded: unheaded}
			if out, err := head(m.key); err == nil {
				v.kmsKey = headKMSKey(out)
			}
			return v, unheaded, nil
		}
		if customer {
			return nil, unheaded, nil // a plaintext manifest, and the config's key is a customer managed key
		}
		out, err := head(m.key)
		switch {
		case isAccessDenied(err):
			unheaded++
			continue
		case manifest.IsNotFound(err):
			continue // deleted since the listing
		case err != nil:
			return nil, unheaded, fmt.Errorf("HEAD %s: %w", loc, err)
		}
		k := headKMSKey(out)
		if k == "" || encryption.IsAWSManagedS3Key(k) {
			return nil, unheaded, nil
		}
		v := &strongerVersion{uploadID: m.uploadID, location: loc, kmsKey: k, refused: slices.Contains(refused, m.uploadID),
			unheaded: unheaded}
		if key == "" {
			d, desc, err := bucketDefaultKey(ctx, c, bucket)
			switch {
			case err != nil:
				v.defaultErr = err
			case d != "" && !encryption.IsAWSManagedS3Key(d):
				return nil, unheaded, nil // the cycle's data goes under a customer managed key too
			default:
				v.bucketDefault = desc
			}
		}
		return v, unheaded, nil
	}
	return nil, unheaded, nil
}

// unheadedWarning is the heartbeat warning of a cycle that starts a new
// dataset with n manifests under its prefix whose HEAD S3 refused its
// writer, so it couldn't check how they are stored (#3001). "" for none.
func unheadedWarning(p syncRunParams, n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("S3 refused this writer the HEAD of %d of the manifests stored under its prefix, s3://%s/%s, "+
		"the newest it looked at, so this cycle, which starts a new dataset, couldn't tell whether they are stored "+
		"with stronger encryption than its config names, and went ahead (#3001, #3062). A role minted since v0.51.0 "+
		"may HEAD them, and one minted before may not. One that a HEAD as a principal that may shows under a customer "+
		"managed key, when this cycle's version isn't under one, is a version this cycle stored weaker encryption "+
		"beside", n, p.bucket, p.prefix)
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
// its manifest objects, so before it weakens anything the cycle looks at the
// newest version stored there, and refuses when that is stored with stronger
// encryption (strongerStored). It can't
// tell which watch path's dataset that version is without reading its
// manifest, so it doesn't guess: the cycle is refused, and drop_encryption is
// the way past, as there. It returns the heartbeat warning of a cycle that
// goes past it with drop_encryption, or that couldn't HEAD manifests it
// looked at (unheadedWarning).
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
	if key != "" && !encryption.IsAWSManagedS3Key(key) && p.enc.encryptManifest {
		return "", nil // a key of its own, which seals: another one is a rotation
	}
	v, unheaded, err := strongerStored(ctx, c, p.bucket, p.prefix, prev.refused, key)
	switch {
	case err != nil && p.dropEncryption:
		return "", nil
	case err != nil:
		return "", fmt.Errorf("refusing to start a new dataset of the watch path under s3://%s/%s: this writer can't "+
			"read its manifests, and %s, so it checks how the versions stored under its prefix are encrypted before "+
			"it stores one with weaker encryption than theirs, and it couldn't (#3001): %w. The next cycle checks "+
			"again", p.bucket, p.prefix, prev.newDataset, err)
	case v == nil:
		return unheadedWarning(p, unheaded), nil
	case p.dropEncryption:
		return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a "+
			"full version, with weaker encryption than upload %s, stored under the prefix with %s. The versions stored "+
			"there stay as they are, and the new dataset doesn't build on them (#3001)", v.uploadID, v.strength()), nil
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
		would = append(would, "store its data under the bucket's default encryption"+v.bucketDefaultShown())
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
	var readDefault string
	if v.defaultErr != nil {
		readDefault = " When the bucket's default encryption is under a customer managed key, a writer whose role may " +
			"read it (s3:GetEncryptionConfiguration on the bucket) isn't refused for this."
	}
	return fmt.Errorf("%w: this writer can't read its manifests under s3://%s/%s, and %s, so this cycle would start "+
		"a new dataset of the watch path, and it can't tell which of the versions stored under its prefix are the "+
		"watch path's. %s. This cycle would %s. Set %s in the signed config again (%s in flag mode)%s, to keep "+
		"the encryption.%s An agent whose state directory was lost has no saved config baseline to check a pulled config "+
		"against, so a config that weakens the encryption, such as an older signed one served again, is run as it "+
		"is: if it wasn't meant to, publish the current one. To weaken it on purpose, set drop_encryption: true on "+
		"this watch path and re-sign the config (--drop-encryption in flag mode): the cycle starts the new dataset "+
		"under the config's encryption, and the versions stored under the prefix stay as they are (#3001)",
		ErrUsage, p.bucket, p.prefix, prev.newDataset, capitalize(v.shown()), strings.Join(would, ", and "),
		strings.Join(settings, " and "), strings.Join(flags, " and "), with, readDefault)
}

// capitalize is s with its first letter upper case.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
